'use strict';
'require view';
'require uci';
'require rpc';
'require mu300.refresh as R';
'require mu300.common as M';
'require mu300.sim-radio as SimRadio';
'require mu300.sim-pin as SimPin';

/* OpenWrt-KSU 状态看板 -- LuCI 落地页（menu.d 挂在 admin/home）。
 *
 * 布局：顶部驻网卡片 + 全宽分区（链路与流量 / 无线·局域网·设备·SIM / 快捷控制 / 邻区）。
 * 状态走 mu300status.status，网速独立走 mu300rates.rates；隐藏页面停止轮询。
 * 严格遵循 3GPP 制式铁律：5G-A 仅限纯 SA 多载波或 SA NR_ADVANCED；绝不把纯 LTE 标为 5G。 */

function roamingLabel(cell, absent) {
	if (absent) return '否';
	var states = [cell && cell.reg5g, cell && cell.reg].filter(function(r) {
		return r && r.stat != null;
	}).map(function(r) { return Number(r.stat); });
	if (states.some(function(n) { return n === 5 || n === 10; })) return '是';
	if (states.some(function(n) { return n === 1 || n === 9; })) return '否';
	return '--';
}

var DEFAULT_POLL_S = 2;
var RATE_WIN = 40;
var ACCEL_POLL_MS = 10000;
var callAccelGet = rpc.declare({ object: 'unisoc-network-performance', method: 'get_accel', nobatch: true, expect: {} });
var callNetperfGet = rpc.declare({ object: 'unisoc-network-performance', method: 'get', nobatch: true, expect: {} });

function pollSeconds(value) { return R.seconds(value); }

function modulation(mcs, rat, uplink) {
	if (mcs == null || isNaN(Number(mcs))) return '--';
	mcs = Number(mcs);
	if (rat === 'lte' && uplink) {
		if (mcs >= 0 && mcs <= 10) return 'QPSK';
		if (mcs <= 20) return '16QAM';
		if (mcs <= 28) return '64QAM';
	} else {
		if (mcs >= 0 && mcs <= 9) return 'QPSK';
		if (mcs <= 16) return '16QAM';
		if (mcs <= 28) return '64QAM';
	}
	return '--';
}

function radioMetricRows(label, rat, cell) {
	var dlMcs = cell && cell.dl_mcs != null ? cell.dl_mcs : null;
	var ulMcs = cell && cell.ul_mcs != null ? cell.ul_mcs : null;
	var dlBler = cell && cell.dl_bler != null ? cell.dl_bler : null;
	var ulBler = cell && cell.ul_bler != null ? cell.ul_bler : null;
	if (dlMcs == null && ulMcs == null && dlBler == null && ulBler == null) return '';
	var prefix = label ? label + ' ' : '';
	var pair = function(a, b, suffix) {
		return (a != null ? a + suffix : '--') + ' / ' + (b != null ? b + suffix : '--');
	};
	return '<div class="mud-r"><span class="mud-k">' + prefix + '调制方式 下/上</span>' +
		'<span class="mud-v" title="按当前 MCS 估算">' + modulation(dlMcs, rat, false) + ' / ' + modulation(ulMcs, rat, true) + '</span></div>' +
		'<div class="mud-r"><span class="mud-k">' + prefix + 'MCS 下/上</span><span class="mud-v">' + pair(dlMcs, ulMcs, '') + '</span></div>' +
		'<div class="mud-r"><span class="mud-k">' + prefix + 'BLER 下/上</span><span class="mud-v">' + pair(dlBler, ulBler, '%') + '</span></div>';
}

function formatWifiEnc(enc) {
	if (!enc) return '--';
	var map = {
		'sae-mixed': 'WPA2/WPA3 混合',
		'sae': 'WPA3-SAE',
		'psk2': 'WPA2-PSK',
		'psk2+ccmp': 'WPA2-PSK',
		'psk-mixed': 'WPA/WPA2',
		'none': '开放（无密码）',
		'open': '开放（无密码）'
	};
	return map[String(enc).toLowerCase()] || String(enc);
}

function formatOpLabel(op, arg) {
	if (op === 'data') return arg === 'down' ? '断开数据连接' : '建立数据连接';
	if (op === 'radio') return arg === 'off' ? '关闭蜂窝射频' : '打开蜂窝射频';
	if (op === 'wifi') return arg === 'off' ? '关闭 Wi-Fi 热点' : '打开 Wi-Fi 热点';
	if (op === 'modem-reset') return '重启调制解调器';
	return String(op || '操作');
}

function formatLockCellConfirm(key) {
	var parts = String(key || '').split(':');
	var rat = parts[0] === 'nr' ? '5G NR' : (parts[0] === 'lte' ? '4G LTE' : String(parts[0] || '').toUpperCase());
	var fp = (parts[1] || '').split(',');
	var freq = fp[0] || '--';
	var pci = fp[1] && fp[1] !== 'any' ? ('PCI ' + fp[1]) : '仅锁频点';
	return rat + ' · 频点 ' + freq + ' · ' + pci;
}

return view.extend({
	load: function() { return Promise.resolve(); },

	render: function() {
		M.injectCss();
		M.watchSms();
		var root = document.createElement('div');
		this._root = root;
		this._bootEl = root;
		root.className = 'mud mud-booting';
		root.innerHTML = this.html();
		M.localize(root);
		this.wire(root);
		M.simSelector(root, 'hero');
		var self = this;
		var intervalMs = DEFAULT_POLL_S * 1000;
		L.resolveDefault(uci.load('unisoc_modem')).then(function() {
			intervalMs = pollSeconds(uci.get('unisoc_modem', 'main', 'home_refresh_interval')) * 1000;
		});
		this._disposed = false;
		var active = function() { return !self._disposed && root.isConnected; };
		this._pinNotice = SimPin.notice({
			active: active,
			selected: M.selectedSlot,
			navigate: function() { window.location.href = L.url('admin/modem/sim'); }
		});
		var homeStatus = function() {
			return Promise.all([M.callStatus(), M.callSimGet().catch(function() { return null; })])
				.then(function(rows) { return rows[0]; });
		};
		this._stopStatus = R.poll(homeStatus, function(st) { self.update(st || {}); },
			function() { return intervalMs; }, null, null, active);
		this._stopRates = R.poll(M.callRates, function(sample) { self.updateRates(sample); },
			function() { return 1000; }, function() { self.updateRates(null); },
			function() { self.lastNet = null; }, active);

		this._accelState = null;
		this._netperfState = null;
		var accelSeenConnected = false;
		var refreshAccel = function() {
			if (self._disposed) {
				if (self._accelTimer) { clearInterval(self._accelTimer); self._accelTimer = null; }
				return;
			}
			if (root.isConnected) accelSeenConnected = true;
			else if (accelSeenConnected) {
				if (self._accelTimer) { clearInterval(self._accelTimer); self._accelTimer = null; }
				return;
			}
			if (typeof document !== 'undefined' && document.hidden) return;
			Promise.all([
				callAccelGet().catch(function() { return null; }),
				callNetperfGet().catch(function() { return null; })
			]).then(function(pair) {
				if (self._disposed) return;
				self._accelState = pair[0] && pair[0].ok ? pair[0] : null;
				self._netperfState = pair[1] && pair[1].ok ? pair[1] : null;
				self.paintAccelStrip();
			}).catch(function() {});
		};
		this._accelInitTimer = setTimeout(refreshAccel, 0);
		this._accelTimer = setInterval(refreshAccel, ACCEL_POLL_MS);

		return root;
	},

	unload: function() {
		if (this._pinNotice) this._pinNotice.dispose();
		this._disposed = true;
		if (this._accelInitTimer) { clearTimeout(this._accelInitTimer); this._accelInitTimer = null; }
		if (this._accelTimer) { clearInterval(this._accelTimer); this._accelTimer = null; }
		if (this._lockToast) this._lockToast.close();
		if (this._stopStatus) this._stopStatus();
		if (this._stopRates) this._stopRates();
	},

	paintAccelStrip: function() {
		var strip = M.v('accel-strip');
		if (!strip) return;
		var a = this._accelState;
		var n = this._netperfState;
		if (!a && !n) {
			strip.hidden = true;
			strip.innerHTML = '';
			return;
		}
		var chips = [];
		if (n && n.current) {
			chips.push('<span class="mud-tag">TCP: ' + M.esc(String(n.current).toUpperCase()) + '</span>');
		}
		if (a) {
			var irqTxt = a.irq_rps_status === 'partial' ? '部分生效' : (a.irq_rps ? '已开启' : '关');
			chips.push('<span class="mud-tag">RPS/RFS: ' + M.esc(irqTxt) + '</span>');
			var mhTxt = a.mihomo_bigcore ? (a.mihomo_running ? '运行中' : '待机') : '关';
			chips.push('<span class="mud-tag">代理大核: ' + M.esc(mhTxt) + '</span>');
			if (a.flow_offload_supported === false) {
				chips.push('<span class="mud-tag">转发: 硬件 IPA</span>');
			} else {
				var offloadTxt = a.flow_paused_for_mihomo ? '避让暂停' : (a.flow_active ? '运行中' : (a.flow_offload ? '已开' : '关'));
				chips.push('<span class="mud-tag">卸载: ' + M.esc(offloadTxt) + '</span>');
			}
		}
		var devUrl = typeof L !== 'undefined' && typeof L.url === 'function' ? L.url('admin', 'modem', 'device') : '#';
		chips.push('<a class="mud-tag" href="' + M.esc(devUrl) + '" style="text-decoration:none">' + M.esc(M.translate('配置')) + ' →</a>');
		strip.innerHTML = chips.join(' ');
		strip.hidden = false;
	},

	updateRates: function(sample) {
		var devTag = M.v('rate-dev');
		if (!sample || !sample.available) {
			this.lastNet = null;
			this.lastRateDev = null;
			this.dlHist = [];
			this.ulHist = [];
			M.set('dl', '--'); M.set('ul', '--');
			var sdl = M.v('spark-dl'), sul = M.v('spark-ul');
			if (sdl) sdl.innerHTML = '';
			if (sul) sul.innerHTML = '';
			if (devTag) { devTag.textContent = ''; devTag.hidden = true; }
			return;
		}
		if (devTag) {
			if (sample.device) {
				devTag.textContent = sample.device;
				devTag.hidden = false;
			} else {
				devTag.textContent = '';
				devTag.hidden = true;
			}
		}
		var devChanged = this.lastRateDev && sample.device && sample.device !== this.lastRateDev;
		if (devChanged) {
			this.dlHist = []; this.ulHist = [];
			this.lastNet = null;
			M.v('spark-dl').innerHTML = ''; M.v('spark-ul').innerHTML = '';
		}
		if (sample.device) this.lastRateDev = sample.device;
		var delta = R.rateDelta(this.lastNet, sample);
		this.lastNet = sample;
		M.set('rx', M.fmtBytes(sample.rx)); M.set('tx', M.fmtBytes(sample.tx));
		if (delta) {
			M.set('dl', M.fmtRate(delta.dl)); M.set('ul', M.fmtRate(delta.ul));
			this.dlHist.push(delta.dl); this.ulHist.push(delta.ul);
			if (this.dlHist.length > RATE_WIN) { this.dlHist.shift(); this.ulHist.shift(); }
		} else if (!this.dlHist.length) {
			M.set('dl', '--'); M.set('ul', '--');
		}
		if (this.dlHist.length) {
			var peak = Math.max(1, Math.max.apply(null, this.dlHist.concat(this.ulHist)));
			M.spark(M.v('spark-dl'), this.dlHist, 0, peak, RATE_WIN);
			M.spark(M.v('spark-ul'), this.ulHist, 0, peak, RATE_WIN);
		}
	},

	html: function() {
		return `
<style>
@media(max-width:680px){
  .mud-hero-l{flex:1 1 100%}
  .mud-hero-r{flex:1 1 100%;width:100%;flex-direction:row;flex-wrap:wrap;align-items:baseline;justify-content:space-between;text-align:left;padding-top:10px;margin-top:2px;border-top:1px dashed color-mix(in oklab,var(--hairline,var(--border,#ddd)) 45%,transparent)}
  .mud-hero-r .mud-chips{justify-content:flex-start}
  .mud-kpis{grid-template-columns:repeat(2,minmax(0,1fr))}
  .mud-kpis>:last-child:nth-child(odd){grid-column:1/-1}
}
</style>
<div class="mud-card mud-hero">
  <div class="mud-hero-l">
    <div class="mud-hero-meta" style="font-size:.78rem;color:var(--text-muted,var(--text-light,#777))">
      <span class="mud-dot" id="mud-dot"></span><b id="mud-host" style="color:var(--text,#222)">--</b>
      <span id="mud-uptime"></span></div>
    <div class="mud-rat" id="mud-rat">--<span class="mud-tag mud-5ga-badge" id="mud-5ga-badge" hidden style="margin-left:8px;vertical-align:middle;font-size:.72rem;font-weight:700;background:rgba(47,191,113,0.16);color:#2FBF71;border:1px solid rgba(47,191,113,0.45)"></span><span class="mud-bars" id="mud-bars"><i style="height:25%"></i><i style="height:45%"></i><i style="height:65%"></i><i style="height:85%"></i><i style="height:100%"></i></span></div>
    <div class="mud-op" id="mud-op">--</div>
    <div class="mud-cellline" id="mud-cellline"></div>
    <div class="mud-accel-strip" id="mud-accel-strip" hidden style="margin-top:8px;display:flex;flex-wrap:wrap;gap:6px;align-items:center"></div>
  </div>
  <div class="mud-hero-r">
    <div class="mud-rsrp" id="mud-rsrp">--</div>
    <div class="mud-chips" id="mud-metric-chips"></div>
  </div>
</div>

<div class="mud-card mud-body">

<div class="mud-sec">
  <h3 class="mud-home-heading"><span class="mud-heading-label">链路与流量</span><span class="mud-tag" id="mud-rate-dev" hidden style="font-weight:500;letter-spacing:0"></span></h3>
  <div class="mud-charts">
    <div class="mud-chart" style="color:var(--brand,var(--primary,#2f7bf6))">
      <div class="t"><b id="mud-dl">--</b><span>下行速率</span></div>
      <div class="c" id="mud-spark-dl"></div>
    </div>
    <div class="mud-chart" style="color:var(--success,#2FBF71)">
      <div class="t"><b id="mud-ul">--</b><span>上行速率</span></div>
      <div class="c" id="mud-spark-ul"></div>
    </div>
  </div>
  <div class="mud-kpis">
    <div class="mud-kpi"><b id="mud-rx">--</b><span>累计接收</span></div>
    <div class="mud-kpi"><b id="mud-tx">--</b><span>累计发送</span></div>
    <a class="mud-kpi mud-kpi-link" data-mud-page="traffic"><b id="mud-tr-day">--</b><span>今日流量</span></a>
    <a class="mud-kpi mud-kpi-link" data-mud-page="traffic"><b id="mud-tr-month">--</b><span>当月流量</span></a>
    <a class="mud-kpi mud-kpi-link" data-mud-page="traffic"><b id="mud-tr-left">--</b><span id="mud-tr-plan">套餐剩余</span></a>
  </div>
  <div class="mud-cols">
    <div>
      <div class="mud-rows">
        <div class="mud-r"><span class="mud-k">IPv4 / IPv6</span><span class="mud-v" id="mud-ip">--</span></div>
        <div class="mud-r"><span class="mud-k">APN</span><span class="mud-v" id="mud-apn">--</span></div>
        <div class="mud-r"><span class="mud-k">数据漫游</span><span class="mud-v" id="mud-roaming">--</span></div>
        <div class="mud-r"><span class="mud-k">会话时长</span><span class="mud-v" id="mud-sess">--</span></div>
        <div class="mud-r"><span class="mud-k">注册状态</span><span class="mud-v" id="mud-reg">--</span></div>
        <div class="mud-r"><span class="mud-k">DNS</span><span class="mud-v" id="mud-dns">--</span></div>
      </div>
    </div>
    <div>
      <div class="mud-rows" id="mud-lteanchor"></div>
      <div class="mud-rows" id="mud-radio-metrics"></div>
      <div class="mud-rows">
        <div class="mud-r"><span class="mud-k">频宽</span><span class="mud-v" id="mud-bw">--</span></div>
        <div class="mud-r" id="mud-row-qci" hidden><span class="mud-k">QCI</span><span class="mud-v" id="mud-qci">--</span></div>
        <div class="mud-r" id="mud-row-ambr" hidden><span class="mud-k">AMBR 下/上</span><span class="mud-v" id="mud-ambr">--</span></div>
      </div>
    </div>
  </div>
</div>


<div class="mud-sec">
  <h3>无线 · 局域网 · 设备 · SIM</h3>
  <div class="mud-temp" id="mud-temps"></div>
  <div class="mud-kpis" style="margin-top:8px">
    <a class="mud-kpi mud-kpi-link" data-mud-page="cpu"><b id="mud-cpu">--</b><span>CPU 占用</span><div class="mud-meter"><i id="mud-cpu-bar" style="background:var(--brand,var(--primary,#3b82f6))"></i></div></a>
    <a class="mud-kpi mud-kpi-link" data-mud-page="cpu"><b id="mud-ram">--</b><span>内存 · <span class="mud-sub" id="mud-ram-sub">--</span></span><div class="mud-meter"><i id="mud-ram-bar" style="background:var(--info,#0ea5e9)"></i></div></a>
    <div class="mud-kpi"><b id="mud-disk">--</b><span>存储</span><div class="mud-meter"><i id="mud-disk-bar" style="background:var(--warning,#f59e0b)"></i></div></div>
    <a class="mud-kpi" id="mud-power-card" data-mud-page="battery" aria-disabled="true" tabindex="-1"><b id="mud-batt">--</b><span id="mud-batt-l" title="功率和电流均为电池净值，不是 USB 输入值；充放电方向按电池电流判断。">电源</span><div class="mud-meter" id="mud-batt-meter" hidden aria-hidden="true"><i id="mud-batt-bar" style="width:0%;background:var(--success,#16a34a)"></i></div></a>
  </div>
  <div id="mud-freqs" class="mud-freqs"></div>
  <div class="mud-cols">
    <div>
      <div class="mud-rows">
        <div class="mud-r"><span class="mud-k">SSID</span><span class="mud-v" id="mud-ssid">--</span></div>
        <div class="mud-r"><span class="mud-k">信道</span><span class="mud-v" id="mud-chan">--</span></div>
        <div class="mud-r"><span class="mud-k">加密</span><span class="mud-v" id="mud-wenc">--</span></div>
        <div class="mud-r"><span class="mud-k">隐藏 SSID</span><span class="mud-v" id="mud-whid">--</span></div>
        <div class="mud-r"><span class="mud-k">国家</span><span class="mud-v" id="mud-wcountry">--</span></div>
        <div class="mud-r"><span class="mud-k">AP 状态</span><span class="mud-v" id="mud-whostapd">--</span></div>
        <div class="mud-r"><span class="mud-k">USB 网络</span><span class="mud-v" id="mud-wusb">--</span></div>
        <div class="mud-r"><span class="mud-k">连接跟踪</span><span class="mud-v" id="mud-conntrack">--</span></div>
        <div class="mud-r"><span class="mud-k">LAN 地址</span><span class="mud-v" id="mud-lanip">--</span></div>
        <div class="mud-r"><span class="mud-k">系统</span><span class="mud-v" id="mud-fwos">--</span></div>
      </div>
    </div>
    <div>
      <div class="mud-rows">
        <div class="mud-r"><span class="mud-k">设备型号</span><span class="mud-v" id="mud-model">--</span></div>
        <div class="mud-r"><span class="mud-k">调制解调器</span><span class="mud-v" id="mud-modem">--</span></div>
        <div class="mud-r"><span class="mud-k">运营商</span><span class="mud-v" id="mud-carr">--</span></div>
        <div class="mud-r"><span class="mud-k">PLMN</span><span class="mud-v" id="mud-plmn">--</span></div>
        <div class="mud-r"><span class="mud-k mud-imei-label"><span id="mud-imei-slot1">IMEI1</span><span class="mud-imei-active" id="mud-imei-active1" hidden></span></span><span class="mud-v" id="mud-imei1">--</span></div>
        <div class="mud-r"><span class="mud-k mud-imei-label"><span id="mud-imei-slot2">IMEI2</span><span class="mud-imei-active" id="mud-imei-active2" hidden></span></span><span class="mud-v" id="mud-imei2">--</span></div>
        <div class="mud-r"><span class="mud-k">IMSI</span><span class="mud-v" id="mud-imsi">--</span></div>
        <div class="mud-r"><span class="mud-k">ICCID</span><span class="mud-v" id="mud-iccid">--</span></div>
        <div class="mud-r"><span class="mud-k">本机号码</span><span class="mud-v" id="mud-msisdn">--</span></div>
        <div class="mud-r"><span class="mud-k">模组</span><span class="mud-v" id="mud-fwmodel">--</span></div>
        <div class="mud-r"><span class="mud-k">固件</span><span class="mud-v" id="mud-fw">--</span></div>
      </div>
      <div class="mud-chiprow"><span class="mud-chip" id="mud-reveal">显示卡号信息</span></div>
    </div>
  </div>
  <div class="mud-cols mud-client-cols">
    <div>
      <div class="mud-r"><span class="mud-k">无线客户端</span><span class="mud-v" id="mud-wcl">--</span></div>
      <div id="mud-clist" style="margin-top:8px"></div>
    </div>
    <div>
      <div class="mud-r"><span class="mud-k">DHCP 租约</span><span class="mud-v" id="mud-wleases">--</span></div>
      <div id="mud-leases" style="margin-top:8px"></div>
    </div>
  </div>
</div>


<div class="mud-sec">
  <h3>快捷控制</h3>
  <div class="mud-ctl" style="grid-template-columns:repeat(auto-fit,minmax(150px,1fr))">
    <button class="mud-btn" id="mud-btn-data">数据连接</button>
    <button class="mud-btn" id="mud-btn-radio">蜂窝射频</button>
    <button class="mud-btn" id="mud-btn-wifi">Wi-Fi 热点</button>
    <button class="mud-btn warn" id="mud-btn-modem">重启调制解调器</button>
  </div>
</div>
<div class="mud-sec">
  <h3 class="mud-home-heading"><span class="mud-heading-label">邻区</span><span class="mud-progress mud-home-progress" id="mud-slow-progress" role="status"></span></h3>
  <div class="mud-scroll">
  <table class="mud-table"><thead><tr><th>制式/频段</th><th>PCI</th><th>频点</th><th>RSRP</th><th>RSRQ</th><th>SINR</th><th></th></tr></thead>
  <tbody id="mud-neigh"><tr><td colspan="7" style="color:var(--text-muted,var(--text-light,#777))">--</td></tr></tbody></table>
  </div>
</div>

</div><!-- /mud-body -->`;
	},

	wireCardLinks: function(root) {
		var self = this;
		root.querySelectorAll('a[data-mud-page]').forEach(function(card) {
			var page = card.getAttribute('data-mud-page');
			var url = L.url('admin', 'modem', page);
			if (page === 'battery') {
				self._powerCard = card;
				self._powerCardUrl = url;
			} else {
				card.href = url;
				card.title = M.translate(page === 'traffic' ? '流量管理' : 'CPU 设置');
			}
		});
	},

	wire: function(root) {
		this.wireCardLinks(root);
		var self = this;
		this.identShown = false;
		this.dlHist = []; this.ulHist = [];
		this.lastNet = null; this.lastCpu = null; this.lastFullTs = 0;
		this.lockedCell = '';
		var q = function(id) { return root.querySelector('#mud-' + id); };

		var act = function(op, arg, note, btn) {
			if (op === 'wifi') { if (self._wifiBusy) return; self._wifiBusy = true; btn.disabled = true; }
			var opLabel = formatOpLabel(op, arg);
			M.busy(btn, true);
			M.toast(note || ('正在执行：' + opLabel + ' …'), { type: 'busy' });
			return L.resolveDefault(((op === 'os' || op === 'reboot' || op === 'poweroff') ? M.callBootAct(op, arg) : M.callAct(op, arg))).then(function(r) {
				if (op === 'radio' && r && r.ok && r.id)
					return SimRadio.wait(r, function() { return !self._disposed && root.isConnected; }).then(function(done) {
						return done && Object.assign({}, done, { op: opLabel });
					}, function(error) { return { ok: 0, error: error.message }; });
				return r;
			}).then(function(r) {
				r = r || {};
				M.busy(btn, false);
				if (self._disposed || !root.isConnected) return;
				if (op === 'wifi' && r.ok == null) {
					M.toast('热点连接可能已中断，请重新连接后确认状态', { type: 'info' }); return;
				}
				if (op === 'wifi' && !r.ok && r.error && String(r.error).indexOf('无线热点') >= 0) {
					M.toast(r.error, { type: 'error' });
					if (typeof location !== 'undefined' && typeof L.url === 'function') {
						setTimeout(function() { location.href = L.url('admin', 'network', 'bixi_wifi'); }, 1100);
					}
					return;
				}
				var msg = r.ok
					? (r.pending ? '热点配置已保存，正在应用' : ((r.started ? '已后台执行：' : '已完成：') + opLabel))
					: ('失败：' + (r.error || '未知错误'));
				M.toast(msg, { type: r.ok ? 'success' : 'error' });
			}, function() { M.busy(btn, false); M.toast('调用失败', { type: 'error' }); }).finally(function() {
				if (op === 'wifi') { self._wifiBusy = false; btn.disabled = false; }
			});
		};

		var confirmAction = function(btn, title, body, options, op, arg, note) {
			if (self._disposed || self._quickPending || btn.disabled) return;
			self._quickPending = true;
			return M.confirmBox(title, body, options).then(function(go) {
				if (!go || self._disposed || !root.isConnected) return;
				return act(op, arg, note, btn);
			}).finally(function() { self._quickPending = false; });
		};
		q('btn-data').onclick = function() {
			var up = self.lastInfo && self.lastInfo.wan && self.lastInfo.wan.up;
			return confirmAction(this, up ? '断开数据连接' : '建立数据连接',
				up ? '将关闭系统蜂窝移动数据，依赖此连接的设备将无法上网。' : '将开启系统蜂窝移动数据，可能产生流量费用。',
				{ danger: !!up }, 'data', up ? 'down' : 'up', up ? '正在断开数据连接…' : '正在开启移动数据…');
		};
		q('btn-radio').onclick = function() {
			var on = self.lastCell && self.lastCell.cfun === 1;
			return confirmAction(this, on ? '关闭蜂窝射频' : '打开蜂窝射频',
				on ? '将在 Android 系统中停用当前所选 SIM 卡（无法通话、收发短信或上网），重启后仍按系统设置生效。' : '将在 Android 系统中启用当前所选 SIM 卡并恢复蜂窝射频。',
				{ danger: !!on }, 'radio', on ? 'off' : 'on', on ? '正在关闭该卡射频…' : '正在开启该卡射频…');
		};
		q('btn-wifi').onclick = function() {
			var wifi = self.lastInfo && self.lastInfo.wifi;
			if (!wifi || wifi.available === 0 || wifi.pending || self._wifiBusy) return;
			var on = self.lastInfo && self.lastInfo.wifi && self.lastInfo.wifi.up;
			return confirmAction(this, on ? '关闭 Wi-Fi 热点' : '打开 Wi-Fi 热点',
				on ? '热点客户端会断开；若正通过此热点管理设备，需要重新连接后才能继续访问。' : '将使用已保存的系统热点配置开启 Wi-Fi 热点。',
				{ danger: !!on }, 'wifi', on ? 'off' : 'on', on ? '正在关闭 Wi-Fi 热点…' : '正在开启 Wi-Fi 热点…');
		};
		q('btn-modem').onclick = function() {
			return confirmAction(this, '重启调制解调器', '将向高通基带发送重置请求并重新注册蜂窝网络，Wi-Fi 热点不受影响，蜂窝可能短暂断连（约 10–30 秒）。',
				{ danger: true }, 'modem-reset', null, '正在重启调制解调器…');
		};
		q('reveal').onclick = function() {
			self.identShown = !self.identShown;
			M.v('reveal').textContent = M.translate(self.identShown ? '隐藏卡号信息' : '显示卡号信息');
			self.paintIdent(self.lastCell);
		};

		/* 邻区行内锁定（事件委托，使用 closest 避免点到子元素失效） */
		q('neigh').addEventListener('click', function(ev) {
			var btn = ev.target && ev.target.closest ? ev.target.closest('[data-lock]') : ev.target;
			if (!btn || !btn.getAttribute || !btn.getAttribute('data-lock')) return;
			var key = btn.getAttribute('data-lock');
			M.confirmBox('锁定小区？', '目标：' + formatLockCellConfirm(key) + '\n将通过高通 QMI NAS 锁定该小区，蜂窝可能短暂重选。', { danger: false, okText: '锁定' })
				.then(function(go) {
					if (!go || self._disposed || self._locking) return;
					self._locking = true;
					M.busy(btn, true);
					self._lockToast = M.toast('正在确认设置结果…', { type: 'busy' });
					M.callLockSet('cell', key).then(function(r) {
						return M.waitLockJob(r, function() { return !self._disposed; });
					}).then(function() {
						if (!self._disposed) M.toast('已应用并核对模组状态', { type: 'success' });
					}).catch(function(error) {
						if (!self._disposed) M.toast('锁定失败：' + (error.message || error), { type: 'error' });
					}).finally(function() {
						self._locking = false; M.busy(btn, false);
						if (self._lockToast) self._lockToast.close();
						self.refreshLock();
					});
				});
		});
		this.refreshLock();
	},

	refreshLock: function() {
		if (this._disposed) return;
		var self = this;
		L.resolveDefault(M.callLockGet()).then(function(l) {
			if (self._disposed) return;
			self.lockedCell = (l || {}).cells || [];
			self.repaintNeigh();
		});
	},

	paintIdent: function(cell) {
		var id = cell && cell.ident;
		var mask = function(s) {
			if (!s) return '--';
			s = String(s);
			if (this.identShown) return s;
			if (s.length <= 4) return '****';
			if (s.length <= 7) return s.substring(0, 2) + '****' + s.substring(s.length - 1);
			return s.substring(0, 4) + '****' + s.substring(s.length - 3);
		}.bind(this);
		var modem = (this.lastInfo && this.lastInfo.modem) || {};
		var imeis = modem.imeis || [];
		[0, 1].forEach(function(slot) {
			M.set('imei-slot' + (slot + 1), 'IMEI' + (slot + 1) + ' (' + M.slotName(slot) + ')');
			var value = imeis[slot] || (cell && Number(cell.card != null ? cell.card : M.selectedSlot()) === slot && id && id.imei);
			M.set('imei' + (slot + 1), mask(value));
			var badge = M.v('imei-active' + (slot + 1));
			if (badge) {
				badge.hidden = modem.data_sim == null || Number(modem.data_sim) !== slot;
				badge.textContent = '\u2713 ' + M.translate('使用中');
			}
		});
		M.set('imsi', mask(id && id.imsi));
		M.set('iccid', mask(id && id.iccid));
		M.set('msisdn', mask(id && id.msisdn));
		M.set('fwmodel', id ? (id.model || '--') : '--');
		M.set('fw', id ? (id.fw || '--') : '--');
	},

	repaintNeigh: function() {
		var el = M.v('neigh');
		if (el && this.lastCell) el.innerHTML = M.neighborRows(this.lastCell, this.lockedCell);
	},

	update: function(st) {
		var i = st.info || {};
		this.lastInfo = i;
		if (i.ts && this._bootEl) {
			this._bootEl.classList.remove('mud-booting');
			this._bootEl = null;
		}
		this._slowCell = M.mergeCell(this._slowCell, st.cell);
		var pending = !st.cell || !st.cell.ts || !!st.cell.partial;
		var progress = M.v('slow-progress');
		if (progress) {
			progress.classList.toggle('is-loading', pending && !(st.cell && st.cell.error));
			progress.textContent = M.translate(st.cell && st.cell.error ? '读取失败，稍后重试' : pending ? '正在更新…' : '');
		}
		var c = this._slowCell;
		var s = st.sig || null;
		if (s && !s.error && (!c || !c.ts || (s.ts || 0) >= c.ts)) {
			if (c && c.card != null && s.card != null && c.card !== s.card) c = null;
			if (c && !c.error && s.partial) {
				c = Object.assign({}, c, {
					ts: s.ts, card: s.card, cfun: s.cfun, reg: s.reg, reg5g: s.reg5g
				});
			} else c = c ? Object.assign({}, c, {
				ts: s.ts, card: s.card, cfun: s.cfun, reg: s.reg, reg5g: s.reg5g,
				operator: s.operator || c.operator,
				sig_src: s.sig_src, sig: s.sig, lte: s.lte, nr: s.nr,
				nr5g: (s.nr5g !== undefined ? s.nr5g : c.nr5g)
			}) : Object.assign({}, s);
			delete c.error;
		}
		var viewedSlot = Number(c && c.card != null ? c.card : M.selectedSlot());
		var sim = i.modem && i.modem.sims && i.modem.sims[viewedSlot];
		if (this._pinNotice) {
			var pinSlot = String(M.selectedSlot());
			var pinSim = i.modem && i.modem.sims && i.modem.sims[Number(pinSlot)];
			this._pinNotice.observe(pinSlot, pinSim && Number(pinSim.slot) === Number(pinSlot) ? pinSim.state : 'unknown');
		}
		var absent = !!(sim && sim.state === 'absent' && Number(sim.slot) === viewedSlot);
		if (absent) {
			var equipment = c && c.ident;
			c = {
				card: sim.slot, cfun: c && c.cfun,
				ident: equipment ? {
					imei: equipment.imei, mfg: equipment.mfg, model: equipment.model, fw: equipment.fw
				} : null
			};
		}
		this.lastCell = c;
		var fullTs = [c && c.card, st.cell && st.cell.ts, st.cell && st.cell.partial || 0,
			st.cell && st.cell.neigh_pending || 0, c && c.error || '', absent ? 'absent' : ''].join(':');
		var slowChanged = fullTs !== this.lastFullTs;
		this.lastFullTs = fullTs;

		M.set('host', i.host);
		M.set('uptime', i.uptime ? '已运行 ' + M.fmtUptime(i.uptime) : '');
		M.v('dot').className = 'mud-dot' + (i.modem && i.modem.alive ? ' on' : '');

		var sig = c && !c.error ? (c.sig || {}) : {};
		var rsrp = sig.rsrp, rsrq = sig.rsrq, sinr = sig.sinr;
		if (sinr == null && c && c.lte && !c.nr && c.lte.sinr != null) sinr = c.lte.sinr;
		var label = M.qLabel(rsrp, rsrq, sinr), score = M.qScore({ rsrp: rsrp, rsrq: rsrq, sinr: sinr });
		var col = M.qCol(label);

		var rat = absent ? '未插卡' : '--';
		var nr5g = (!absent && c && !c.error && c.nr5g && typeof c.nr5g === 'object') ? c.nr5g : {};
		var lteCarriers = (!absent && c && !c.error && c.lte && Array.isArray(c.lte.carriers))
			? c.lte.carriers.filter(function(item) { return item && (item.band || item.earfcn != null); }) : [];
		var is5ga = false;
		var hasNr = false;
		var hasLte = false;
		if (!absent && c && !c.error) {
			/* 严格 3GPP 制式判定：绝不以孤立 RSRP 伪造 5G；5G-A 仅限纯 SA；纯 LTE 绝不标 5G */
			hasNr = !!(c.nr && (c.nr.band || c.nr.arfcn != null));
			hasLte = !!(c.lte && (c.lte.band || c.lte.earfcn != null));
			is5ga = !!(hasNr && !hasLte && (nr5g.is_5ga === true || nr5g.nr_ca === true || Number(nr5g.ca_count) >= 2));
			if (hasNr && hasLte) {
				rat = '5G NSA';
			} else if (hasNr) {
				rat = is5ga ? '5G-A' : '5G SA';
			} else if (hasLte) {
				var act = (c.operator && c.operator.act != null ? c.operator.act : (c.reg && c.reg.act));
				var hasLteCa = lteCarriers.length > 1 || !!(c.lte && c.lte.ca);
				if (act >= 2 && act <= 6) rat = '3G';
				else if (act === 0 || act === 1) rat = '2G';
				else rat = hasLteCa ? '4G+' : '4G';
			} else if (c.cfun === 0) {
				rat = '无线电已关';
			}
		}
		if (c && c.error) { rat = '无应答'; col = M.qCol('较差'); is5ga = false; }
		var ratEl = M.v('rat');
		if (ratEl) {
			if (ratEl.firstChild) ratEl.firstChild.nodeValue = rat;
			ratEl.style.color = col;
		}
		var badge5ga = M.v('5ga-badge');
		if (badge5ga) {
			if (is5ga) {
				var ccNum = Number(nr5g.ca_count);
				badge5ga.textContent = (isFinite(ccNum) && ccNum >= 2) ? ('5G-A · ' + ccNum + 'CC') : '5G-A · SA';
				badge5ga.hidden = false;
			} else {
				badge5ga.hidden = true;
				badge5ga.textContent = '';
			}
		}
		var bars = M.v('bars');
		if (bars) {
			var n = score == null ? 0 : Math.max(1, Math.round(score / 2));
			Array.prototype.forEach.call(bars.children, function(b, idx) { b.className = idx < n ? 'on' : ''; });
		}

		var oper = M.carrierName(c && c.operator);
		if (oper === '--' && c && c.ident && c.ident.imsi) {
			var imsi = c.ident.imsi;
			var plmn5 = imsi.substring(0, 5), plmn6 = imsi.substring(0, 6);
			oper = M.translate(M.PLMN_CN[plmn5] || M.PLMN_CN[plmn6] || plmn5);
		}
		M.set('op', oper + (score != null ? ' · 信号 ' + label + ' ' + score.toFixed(1) + ' 分' : ' · 信号 ' + label));

		var cl = [];
		var nrCarriers = (!absent && c && !c.error && Array.isArray(nr5g.carriers))
			? nr5g.carriers.filter(function(item) { return item && (item.band || item.arfcn != null); }) : [];
		if (nrCarriers.length > 0 && hasNr) {
			nrCarriers.forEach(function(item) {
				var prefix = item.role ? (item.role + ' ') : '';
				var bandTxt = item.band_name ? String(item.band_name) : (item.band ? ('n' + item.band) : 'NR');
				var segs = [prefix + bandTxt];
				if (item.bw_mhz != null) segs.push(item.bw_mhz + ' MHz');
				else if (item.bandwidth) segs.push(String(item.bandwidth));
				if (item.freq_mhz != null && isFinite(Number(item.freq_mhz))) segs.push(Number(item.freq_mhz).toFixed(1) + ' MHz');
				if (item.pci != null) segs.push('PCI ' + item.pci);
				if (item.arfcn != null) segs.push('ARFCN ' + item.arfcn);
				cl.push(segs.join(' · '));
			});
		} else if (hasNr) {
			cl.push((c.nr.band ? ('n' + c.nr.band) : 'NR') +
				(c.nr.bw_mhz ? ' · ' + c.nr.bw_mhz + ' MHz' : '') +
				(c.nr.pci != null ? ' · PCI ' + c.nr.pci : '') +
				(c.nr.arfcn != null ? ' · ARFCN ' + c.nr.arfcn : ''));
		}
		if (lteCarriers.length > 1) {
			lteCarriers.forEach(function(item) {
				var role = item.role || 'LTE';
				var segs = [(hasNr && role === 'PCC' ? '锚点 ' : (role + ' ')) + (item.band ? ('B' + item.band) : 'LTE')];
				if (item.bw_mhz != null) segs.push(item.bw_mhz + ' MHz');
				if (item.pci != null) segs.push('PCI ' + item.pci);
				if (item.earfcn != null) segs.push('EARFCN ' + item.earfcn);
				cl.push(segs.join(' · '));
			});
		} else if (hasLte) {
			cl.push((hasNr ? '锚点 ' : '') + (c.lte.band ? ('B' + c.lte.band) : 'LTE') +
				(c.lte.bw ? ' · ' + c.lte.bw : '') +
				(c.lte.pci != null ? ' · PCI ' + c.lte.pci : '') +
				(c.lte.earfcn != null ? ' · EARFCN ' + c.lte.earfcn : '') +
				(c.lte.sinr != null ? ' · SINR ' + c.lte.sinr.toFixed(1) + ' dB' : ''));
		}
		M.v('cellline').innerHTML = cl.map(M.esc).join('<br>') || '<span style="color:var(--text-muted,var(--text-light,#777))">未驻留小区</span>';
		this.paintAccelStrip();

		M.set('rsrp', '--');
		if (rsrp != null) M.v('rsrp').innerHTML = rsrp.toFixed(1) + '<small> dBm</small>';
		M.v('rsrp').style.color = col;
		var airMax = nr5g.air_max_dl_mbps != null ? Number(nr5g.air_max_dl_mbps) : NaN;
		M.v('metric-chips').innerHTML =
			'<span class="mud-q" style="background:color-mix(in oklab,' + col + ' 16%,transparent);color:' + col + '">' + label + '</span>' +
			(rsrq != null ? '<span class="mud-tag">RSRQ ' + rsrq.toFixed(1) + '</span>' : '') +
			(sinr != null ? '<span class="mud-tag">SINR ' + sinr.toFixed(1) + '</span>' : '') +
			(nr5g.ca_summary ? '<span class="mud-tag">' + M.esc(nr5g.ca_summary) + '</span>' : '') +
			(isFinite(airMax) && airMax > 0 ? '<span class="mud-tag">峰值 ' + M.esc(airMax.toFixed(0)) + ' Mbps</span>' : '');

		/* -- 链路与流量 */
		var nrk = (c && c.nr) || null;
		var radioMetrics = '';
		if (hasNr) radioMetrics += radioMetricRows('5G', 'nr', c.nr);
		if (hasLte) radioMetrics += radioMetricRows('4G', 'lte', c.lte);
		M.v('radio-metrics').innerHTML = radioMetrics;
		var totalBw = nr5g.total_bw_mhz != null && Number(nr5g.total_bw_mhz) > 0
			? Number(nr5g.total_bw_mhz) + ' MHz' + (nr5g.ca_count >= 2 ? (' (' + nr5g.ca_count + 'CC)') : '')
			: (nrk && nrk.bw_mhz ? nrk.bw_mhz + ' MHz' : (c && c.lte && c.lte.bw) || '--');
		M.set('bw', totalBw);
		var qos = c && c.qos;
		var hasQci = !!(qos && qos.qci != null);
		var hasAmbr = !!(qos && qos.dl != null);
		var rowQci = M.v('row-qci'), rowAmbr = M.v('row-ambr');
		if (rowQci) rowQci.hidden = !hasQci;
		if (rowAmbr) rowAmbr.hidden = !hasAmbr;
		M.set('qci', hasQci ? qos.qci : '--');
		M.set('ambr', hasAmbr ? qos.dl + ' / ' + qos.ul + ' Mbps' : '--');

		var w = i.wan || {};
		var traffic = i.traffic && i.traffic.clock_ok && i.ts - i.traffic.updated_at < 30 ? i.traffic : null;
		M.set('tr-day', traffic ? M.fmtTrafficBytes(traffic.today_used) : '--');
		M.set('tr-month', traffic ? M.fmtTrafficBytes(traffic.month_used) : '--');
		M.set('tr-left', traffic ? (traffic.remaining == null ? M.translate('不限量') : M.fmtTrafficBytes(traffic.remaining)) : '--');
		M.set('tr-plan', M.translate('套餐剩余') + (traffic && traffic.plan_name ? ' · ' + traffic.plan_name : ''));
		M.v('ip').innerHTML = M.esc(w.ip4 || '--') + (w.ip6 ? '<br>' + M.esc(w.ip6) : '');
		M.set('dns', w.dns || '--');
		M.set('apn', w.apn || '--');
		M.set('roaming', roamingLabel(c, absent));
		M.set('sess', w.uptime ? M.fmtUptime(w.uptime) : '--');
		var regmap = {
			0: '未注册', 1: '已注册', 2: '搜索中', 3: '注册被拒', 4: '未知',
			5: '已注册（漫游）', 6: '已注册（仅短信）', 7: '仅紧急', 8: '仅紧急',
			9: '已注册（含 CSFB）', 10: '已注册（漫游·仅短信）'
		};
		var reg = absent ? '未插卡' : '--';
		if (c && c.reg) {
			reg = regmap[c.reg.stat] || ('状态 ' + c.reg.stat);
			if (c.reg.tac) reg += ' · TAC ' + c.reg.tac;
			if (c.reg5g && (c.reg5g.stat == 1 || c.reg5g.stat == 5)) reg += ' · 5G ' + regmap[c.reg5g.stat];
		} else if (c && c.error) reg = c.error;
		M.set('reg', reg);

		var anchor = hasLte ? c.lte : null;
		M.v('lteanchor').innerHTML = anchor ?
			'<div class="mud-r"><span class="mud-k">' + (hasNr ? 'LTE 锚点' : 'LTE 链路') + '</span><span class="mud-v">' + (anchor.band ? ('B' + M.esc(anchor.band)) : 'LTE') +
			' · RSRP ' + (anchor.rsrp != null ? anchor.rsrp.toFixed(1) : '--') +
			(anchor.sinr != null ? ' · SINR ' + anchor.sinr.toFixed(1) : '') +
			(anchor.ca ? ' · ' + M.esc(anchor.ca) : '') + '</span></div>' : '';

		/* -- 慢档分区 */
		if (slowChanged) {
			this.repaintNeigh();
			M.set('carr', oper);
			M.set('plmn', (c && c.operator && c.operator.plmn) ||
				(c && c.ident && c.ident.imsi ? c.ident.imsi.substring(0, 5) : '--'));
		}

		this.paintIdent(c);

		/* -- 无线 · 局域网 · 设备 · SIM */
		var wf = i.wifi || {};
		M.set('ssid', wf.ssid || '--');
		M.set('chan', (wf.channel || '--') + (wf.band ? '（' + wf.band + (wf.width ? ' · ' + wf.width : '') + '）' : ''));
		M.set('wenc', formatWifiEnc(wf.enc));
		M.set('whid', wf.hidden == 1 ? '已隐藏' : '否');
		M.set('wcountry', wf.country || '--');
		M.set('whostapd', wf.hostapd ? '运行中' : '未运行');
		M.set('wusb', (i.net && i.net.usb0 && i.net.usb0.up) ? '已连接' : '未连接');
		M.set('conntrack', i.conns != null ? i.conns + ' 条' : '--');
		M.set('lanip', (i.lan && i.lan.ip) || '--');
		M.set('wcl', (wf.clients_n != null ? wf.clients_n : '--') + ' 台');
		M.set('wleases', (i.lan ? i.lan.leases : '--') + ' 条');
		/* AP 视角 tx=下发给客户端(↓)，rx=客户端上传(↑) */
		M.v('clist').innerHTML = (wf.clients || []).map(function(cl) {
			var l = cl.signal != null ? (cl.signal >= -55 ? '优秀' : cl.signal >= -67 ? '良好' : cl.signal >= -80 ? '一般' : '较差') : '未知';
			return '<div class="mud-cli"><div class="t"><b>' + M.esc(cl.host || cl.ip || cl.mac) + '</b>' +
				(cl.signal != null ? '<span style="color:' + M.qCol(l) + ';font-variant-numeric:tabular-nums">' + cl.signal + ' dBm</span>' : '') +
				'</div><div class="s">' + (cl.ip ? M.esc(cl.ip) + ' · ' : '') + M.esc(cl.mac) +
				((cl.tx || cl.rx) ? ' · ↓' + M.esc(cl.tx || '--') + ' ↑' + M.esc(cl.rx || '--') : '') +
				(cl.conn ? ' · ' + M.esc(cl.conn) : '') + '</div></div>';
		}).join('') || '';
		M.v('leases').innerHTML = (i.lan && i.lan.list && i.lan.list.length)
			? i.lan.list.slice(0, 8).map(function(l) {
				return '<div class="mud-cli"><div class="t"><b>' + M.esc(l.host || l.ip || '?') + '</b>' +
					'<span class="mud-sub">' + (l.left >= 3600 ? Math.round(l.left / 3600) + ' 小时' : Math.max(0, Math.round(l.left / 60)) + ' 分') + '</span>' +
					'</div><div class="s">' + (l.ip ? M.esc(l.ip) + ' · ' : '') + M.esc(l.mac) + '</div></div>';
			}).join('')
			: '';

		var t = i.temps || {};
		M.v('temps').innerHTML = [['SoC', t.soc], ['CPU', t.cpu], ['调制解调器', t.modem], ['主板', t.board]]
			.filter(function(x) { return x[1] != null; })
			.map(function(x) {
				var lab = x[1] >= 75 ? '较差' : x[1] >= 60 ? '一般' : '良好';
				return '<span style="color:' + M.qCol(lab) + '">' + x[0] + ' ' + x[1] + '°C</span>';
			}).join('') || '<span style="color:var(--text-muted,var(--text-light,#777))">无温度读数</span>';

		if (i.cpu && this.lastCpu && i.cpu.total != null && this.lastCpu.total != null) {
			var dt2 = i.cpu.total - this.lastCpu.total, di = i.cpu.idle - this.lastCpu.idle;
			var pct = dt2 > 0 ? Math.max(0, Math.min(100, Math.round((dt2 - di) * 100 / dt2))) : null;
			if (pct != null) {
				M.set('cpu', pct + '%');
				M.v('cpu-bar').style.width = pct + '%';
			}
		}
		this.lastCpu = i.cpu || null;
		M.v('freqs').innerHTML = ((i.cpu && i.cpu.freqs) || []).map(function(f, n) {
			if (f.cur == null || f.max == null || !f.max) return '';
			var w = Math.max(2, Math.round(f.cur * 100 / f.max));
			return '<div class="mud-freq"><span class="mud-k">簇' + n + '</span>' +
				'<div class="mud-meter" style="flex:1;margin:4px 8px 0"><i style="width:' + w + '%;background:var(--brand,var(--primary,#3b82f6))"></i></div>' +
				'<span class="mud-v" style="flex:0 0 auto">' + (f.cur / 1000).toFixed(0) + ' <span style="opacity:.55">/ ' + (f.max / 1000).toFixed(0) + ' MHz</span></span></div>';
		}).join('');

		if (i.mem && i.mem.total_kb) {
			var used = i.mem.total_kb - i.mem.avail_kb, pctMem = Math.round(used * 100 / i.mem.total_kb);
			M.set('ram', pctMem + '%'); M.v('ram-bar').style.width = pctMem + '%';
			M.set('ram-sub', '共 ' + M.fmtBytes(i.mem.total_kb * 1024) + ' · 余 ' + M.fmtBytes(i.mem.avail_kb * 1024));
		}
		if (i.storage && i.storage.total_kb) {
			var pct2 = Math.round(i.storage.used_kb * 100 / i.storage.total_kb);
			M.set('disk', pct2 + '%'); M.v('disk-bar').style.width = pct2 + '%';
		}
		var p = i.power || {};
		if (this._powerCard) {
			var hasBattery = (p.present === true || p.present === 1) && p.history_ready !== false;
			this._powerCard.classList.toggle('mud-kpi-link', hasBattery);
			if (hasBattery) {
				this._powerCard.href = this._powerCardUrl;
				this._powerCard.title = M.translate('电池与电量');
				this._powerCard.removeAttribute('aria-disabled');
				this._powerCard.removeAttribute('tabindex');
			} else {
				this._powerCard.removeAttribute('href');
				this._powerCard.removeAttribute('title');
				this._powerCard.setAttribute('aria-disabled', 'true');
				this._powerCard.setAttribute('tabindex', '-1');
			}
		}
		var batteryPct = p.present && typeof p.capacity === 'number' && Number.isFinite(p.capacity)
			? Math.max(0, Math.min(100, p.capacity)) : null;
		M.v('batt-meter').hidden = batteryPct == null;
		M.v('batt-bar').style.width = (batteryPct == null ? 0 : batteryPct) + '%';
		if (p.present && p.capacity != null) {
			M.set('batt', p.capacity + '%');
			M.set('batt-l', M.fmtBatterySummary(p));
		} else {
			M.set('batt', p.usb ? 'USB' : '--');
			M.set('batt-l', '电源' + (Number.isFinite(p.volt) ? ' · ' + p.volt.toFixed(2) + ' V' : ''));
		}
		M.set('model', i.model || '--');
		M.set('fwos', i.fw || '--');
		M.set('modem', (i.modem && i.modem.alive ? '在线' : '无应答') + (i.modem && i.modem.atd ? '' : ' · QMI 桥接未连接'));

		var b;
		b = M.v('btn-data');
		if (b && !b.classList.contains('busy')) {
			b.className = 'mud-btn' + (w.up ? ' on' : '');
			b.textContent = '数据连接';
		}
		b = M.v('btn-radio');
		if (b && !b.classList.contains('busy')) {
			b.className = 'mud-btn' + (c && c.cfun === 1 ? ' on' : '');
			b.textContent = '蜂窝射频';
		}
		b = M.v('btn-wifi');
		if (b) {
			b.classList.toggle('on', !!wf.up);
			if (!this._wifiBusy && !b.classList.contains('busy')) b.textContent = 'Wi-Fi 热点';
			b.disabled = !!this._wifiBusy || wf.available === 0 || !!wf.pending;
			b.title = M.translate(wf.error || (wf.pending ? '热点正在应用配置，请稍后重试' : ''));
		}
		M.localize(this._root);
	}
});
