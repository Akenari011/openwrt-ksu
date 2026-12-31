'use strict';
'require view';
'require rpc';
'require mu300.common as M';

var callGet = rpc.declare({ object: 'bixi-wifi', method: 'get', nobatch: true, expect: { '': {} } });
var callClients = rpc.declare({ object: 'bixi-wifi', method: 'clients', nobatch: true, expect: { '': {} } });
var callSet = rpc.declare({ object: 'bixi-wifi', method: 'set', nobatch: true, params: ['enabled', 'ssid', 'password', 'band', 'standard', 'security', 'hidden', 'country', 'txpower'], expect: { '': {} } });
var callKick = rpc.declare({ object: 'bixi-wifi', method: 'kick', nobatch: true, params: ['mac'], expect: { '': {} } });
var callQr = rpc.declare({ object: 'bixi-wifi', method: 'qr', nobatch: true, expect: { '': {} } });
var callIdleGet = rpc.declare({ object: 'bixi-wifi', method: 'idle_get', nobatch: true, expect: { '': {} } });
var callIdleSet = rpc.declare({ object: 'bixi-wifi', method: 'idle_set', params: ['minutes'], nobatch: true, expect: { '': {} } });
var callFixedIpSet = rpc.declare({ object: 'bixi-wifi', method: 'fixed_ip_set', params: ['fixed_ip'], nobatch: true, expect: { '': {} } });

function fmtBytes(n) {
	if (n == null || isNaN(Number(n)) || Number(n) < 0) return '--';
	var v = Number(n), units = ['B', 'KB', 'MB', 'GB', 'TB'], i = 0;
	while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
	return (i === 0 ? Math.round(v) : v.toFixed(v >= 100 ? 0 : 1)) + ' ' + units[i];
}

function fmtDuration(sec) {
	if (sec == null || isNaN(Number(sec))) return '--';
	var s = Math.max(0, Math.floor(Number(sec)));
	var d = Math.floor(s / 86400); s %= 86400;
	var h = Math.floor(s / 3600); s %= 3600;
	var m = Math.floor(s / 60); s %= 60;
	if (d) return d + ' 天 ' + h + ' 小时';
	if (h) return h + ' 小时 ' + m + ' 分';
	if (m) return m + ' 分 ' + s + ' 秒';
	return s + ' 秒';
}

function signalQuality(dbm) {
	if (dbm == null) return '--';
	if (dbm >= -60) return '极强';
	if (dbm >= -70) return '很好';
	if (dbm >= -80) return '良好';
	if (dbm >= -90) return '偏弱';
	return '很差';
}

function fmtRate(v) {
	if (v == null || isNaN(Number(v))) return '--';
	return (Math.round(Number(v) * 10) / 10) + ' Mbps';
}

function utf8ByteLength(s) {
	if (typeof TextEncoder !== 'undefined') return new TextEncoder().encode(String(s || '')).length;
	return unescape(encodeURIComponent(String(s || ''))).length;
}

function isValidPrivateIPv4(ip) {
	if (!/^\d{1,3}(?:\.\d{1,3}){3}$/.test(ip)) return false;
	var parts = ip.split('.');
	var nums = [];
	for (var i = 0; i < 4; i++) {
		if (parts[i].length > 1 && parts[i].charAt(0) === '0') return false;
		var n = Number(parts[i]);
		if (!isFinite(n) || n < 0 || n > 255) return false;
		nums.push(n);
	}
	if (nums[3] === 0 || nums[3] === 255) return false;
	if (nums[0] === 10) return true;
	if (nums[0] === 172 && nums[1] >= 16 && nums[1] <= 31) return true;
	if (nums[0] === 192 && nums[1] === 168) return true;
	return false;
}

return view.extend({
	load: function() {
		return Promise.all([
			L.resolveDefault(callGet(), {}),
			L.resolveDefault(callClients(), {}),
			L.resolveDefault(callIdleGet(), {})
		]);
	},
	render: function(results) {
		M.injectCss();
		M.localizeMenu();
		var self = this;
		this._disposed = false;
		var initialCfg = (Array.isArray(results) ? results[0] : results) || {};
		var initialClients = (Array.isArray(results) ? results[1] : null) || null;
		var initialIdle = (Array.isArray(results) ? results[2] : null) || {};
		var root = document.createElement('div');
		root.className = 'mud';
		root.innerHTML = `
<style>
.bw-stat-grid{display:grid;grid-template-columns:repeat(4,minmax(0,1fr));gap:12px;margin:14px 0}
.bw-stat{padding:12px 14px;border:1px solid var(--hairline,var(--border,#444));border-radius:var(--radius-base,.6rem);background:var(--surface-sunken,var(--surface,#1d1d22))}
.bw-stat-k{font-size:.76rem;color:var(--text-muted,#999);margin-bottom:5px}
.bw-stat-v{font-size:1rem;font-weight:600;overflow-wrap:anywhere}
.bw-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:0 24px}
.bw-field{display:flex;flex-direction:column;gap:6px;margin:10px 0}
.bw-field label{font-size:.82rem;color:var(--text-muted,var(--text-light,#888))}
.bw-field input,.bw-field select{width:100%;box-sizing:border-box;min-height:38px;border:1px solid var(--hairline,var(--border,#444));border-radius:var(--radius-base,.5rem);padding:6px 10px;background:var(--surface,var(--background,#18181c));color:var(--text,#eee)}
.bw-pw{display:flex;gap:8px;align-items:center}.bw-pw input{flex:1}
.bw-chips{display:flex;gap:6px;flex-wrap:wrap;margin-top:4px}
.bw-chip{font-size:.74rem;padding:3px 9px;border-radius:99px;border:1px solid var(--hairline,var(--border,#444));background:transparent;color:var(--text-muted,#aaa);cursor:pointer}
.bw-chip:hover{border-color:var(--accent,#3b82f6);color:var(--text,#fff)}
.bw-toggle{display:flex;align-items:center;gap:9px;font-size:.88rem;margin:10px 0;cursor:pointer}
.bw-actions{display:flex;gap:10px;flex-wrap:wrap;margin-top:14px;align-items:center}
.bw-badge{display:inline-block;padding:2px 9px;border-radius:99px;font-size:.76rem;font-weight:600}
.bw-badge.on{background:rgba(38,166,91,.16);color:#37c978}
.bw-badge.off{background:rgba(160,160,160,.16);color:#aaa}
.bw-table-wrap{overflow-x:auto;margin-top:12px}
.bw-table{width:100%;border-collapse:collapse;font-size:.84rem;min-width:820px}
.bw-table th,.bw-table td{text-align:left;padding:10px 9px;border-bottom:1px solid var(--hairline,var(--border,#333));vertical-align:middle}
.bw-table th{font-size:.76rem;font-weight:500;color:var(--text-muted,#999);white-space:nowrap}
.bw-mono{font-family:monospace;font-size:.8rem}
.bw-muted{font-size:.76rem;color:var(--text-muted,#999)}
.bw-empty{text-align:center;padding:26px 10px;color:var(--text-muted,#999)}
.bw-modal{position:fixed;inset:0;z-index:20000;background:rgba(0,0,0,.72);display:flex;align-items:center;justify-content:center;padding:20px}
.bw-modal[hidden]{display:none}
.bw-modal-card{max-width:420px;width:100%;padding:22px;border-radius:14px;background:var(--surface,var(--background,#fff));color:var(--text,var(--text-color,#222));box-shadow:0 16px 48px rgba(0,0,0,.35);text-align:center}
.bw-modal-card img{display:block;width:240px;height:240px;max-width:100%;margin:14px auto;image-rendering:pixelated;background:#fff;padding:10px;border-radius:10px}
.bw-qr-text{word-break:break-all;white-space:pre-wrap;font-size:.78rem;padding:10px;background:rgba(127,127,127,.12);border-radius:8px;user-select:all;margin-top:10px}
@media(max-width:900px){.bw-stat-grid{grid-template-columns:repeat(2,minmax(0,1fr))}}
@media(max-width:720px){.bw-grid{grid-template-columns:1fr}}
</style>
<section class="mud-card">
 <div style="display:flex;align-items:center;justify-content:space-between;gap:10px;flex-wrap:wrap">
  <div><h3 style="margin:0">无线热点状态</h3><div class="bw-muted" style="margin-top:4px">Android SoftAP · 与系统个人热点底层配置及状态实时同步</div></div>
  <div style="display:flex;gap:10px;align-items:center"><span id="bw-state-badge" class="bw-badge off">已关闭</span><button class="mud-btn" id="bw-qr" type="button">扫码连 Wi-Fi</button><button class="mud-btn" id="bw-refresh" type="button">刷新</button></div>
 </div>
 <div class="bw-stat-grid">
  <div class="bw-stat"><div class="bw-stat-k">SSID</div><div class="bw-stat-v" id="bw-s-ssid">--</div></div>
  <div class="bw-stat"><div class="bw-stat-k">信道 / 频宽 / 频段</div><div class="bw-stat-v" id="bw-s-chan">--</div></div>
  <div class="bw-stat"><div class="bw-stat-k">实测发射功率</div><div class="bw-stat-v" id="bw-s-txpower">--</div></div>
  <div class="bw-stat"><div class="bw-stat-k">已连客户端</div><div class="bw-stat-v" id="bw-s-clients">--</div></div>
 </div>
 <div class="mud-r"><span class="mud-k">运行频率 / 国家码</span><span class="mud-v" id="bw-s-freq">--</span></div>
 <div class="mud-r"><span class="mud-k">当前代际标准 / 加密</span><span class="mud-v" id="bw-s-proto">--</span></div>
 <div class="mud-r"><span class="mud-k">固定访问地址 / 动态网关</span><span class="mud-v bw-mono" id="bw-s-lanip">--</span></div>
</section>

<section class="mud-card" style="margin-top:16px">
 <h3 style="margin-top:0">热点参数配置</h3>
 <label class="bw-toggle"><input type="checkbox" id="bw-enabled"> 启用无线热点</label>
 <div class="bw-grid">
  <div>
   <div class="bw-field"><label for="bw-ssid">热点名称 (SSID，最多 32 字节)</label><input id="bw-ssid" maxlength="32" autocomplete="off"></div>
   <div class="bw-field"><label for="bw-pass">热点密码（留空保持当前密码）</label>
    <div class="bw-pw"><input id="bw-pass" type="password" maxlength="63" placeholder="留空保持当前密码" autocomplete="new-password"><button class="mud-btn" id="bw-eye" type="button">显示</button></div>
   </div>
   <label class="bw-toggle"><input type="checkbox" id="bw-hidden"> 隐藏网络名称（不广播 SSID）</label>
   <div class="bw-field"><label for="bw-fixed-ip">热点固定主机 IP（不随热点重启变化）</label>
    <div class="bw-pw"><input id="bw-fixed-ip" maxlength="15" placeholder="例如 192.168.43.1（留空关闭）" autocomplete="off"><button class="mud-btn" id="bw-fixed-save" type="button">应用 IP</button></div>
    <div class="bw-chips">
     <button class="bw-chip" type="button" data-fixed-ip="192.168.43.1">192.168.43.1</button>
     <button class="bw-chip" type="button" data-fixed-ip="10.42.0.1">10.42.0.1</button>
     <button class="bw-chip" type="button" data-fixed-ip="192.168.8.1">192.168.8.1</button>
     <button class="bw-chip" type="button" data-fixed-ip="">关闭固定 IP</button>
    </div>
    <div class="bw-muted">纯宿主机 /32 别名，热点开启后 1 秒内自动挂载、不中断原厂 DHCP 与硬件 IPA 卸载；修改后立即生效且无需重启热点。</div>
   </div>
  </div>
  <div>
   <div class="bw-field"><label for="bw-band">频段</label><select id="bw-band"><option value="bg">2.4 GHz（穿墙兼容）</option><option value="a">5 GHz（高速稳定）</option><option value="6ghz">6 GHz（Wi-Fi 6E/7 · 需 WPA3）</option></select></div>
   <div class="bw-field"><label for="bw-sec">加密方式</label><select id="bw-sec"><option value="wpa2">WPA2-PSK</option><option value="wpa2-wpa3">WPA2 / WPA3 混合</option><option value="wpa3">WPA3-SAE（Wi-Fi 7 推荐）</option><option value="open">开放网络（无密码）</option></select></div>
   <div class="bw-field"><label for="bw-country">国家 / 地区码</label><select id="bw-country"><option value="">保持当前 / 驱动默认</option><option value="CN">CN（中国）</option><option value="JP">JP（日本）</option><option value="US">US（美国）</option><option value="HK">HK（中国香港）</option><option value="TW">TW（中国台湾）</option><option value="SG">SG（新加坡）</option><option value="GB">GB（英国）</option><option value="DE">DE（德国）</option><option value="KR">KR（韩国）</option><option value="AU">AU（澳大利亚）</option></select></div>
   <div class="bw-field"><label for="bw-idle">无客户端自动休眠</label><select id="bw-idle"><option value="0">关闭（常开不休眠）</option><option value="5">5 分钟无客户端后自动关闭</option><option value="10">10 分钟无客户端后自动关闭</option><option value="15">15 分钟无客户端后自动关闭</option><option value="30">30 分钟无客户端后自动关闭</option><option value="60">60 分钟无客户端后自动关闭</option></select><div class="bw-muted">由宿主机守护进程持续监测，连续无设备连接达到设定时长后自动关闭热点省电；修改立即保存。</div></div>
  </div>
 </div>
 <div class="bw-muted" style="margin-top:4px">注：Wi-Fi 代际（802.11ax/be）与发射功率由 Android 驱动及当前地区监管域自动协商，已实时显示在上方状态卡。</div>
 <div class="bw-actions"><button class="mud-btn primary" id="bw-apply" type="button">保存并应用</button><span class="bw-muted">保存后热点会短暂重启；若你正连着热点，请重连后刷新。</span></div>
</section>

<section class="mud-card" style="margin-top:16px">
 <div style="display:flex;align-items:center;justify-content:space-between;gap:10px;flex-wrap:wrap">
  <div><h3 style="margin:0">已连设备管理</h3><div class="bw-muted" style="margin-top:4px">↑ 客户端上传 · ↓ 客户端下载（每 5 秒自动刷新，自动反查 iPhone 等 mDNS 设备名）</div></div>
  <button class="mud-btn" id="bw-clients-refresh" type="button">立即刷新设备</button>
 </div>
 <div class="bw-table-wrap">
  <table class="bw-table">
   <thead><tr><th>设备 / 主机名</th><th>IP 地址</th><th>MAC 地址</th><th>信号强度</th><th>↑↓ 协商速率</th><th>已连时长</th><th>上下行流量</th><th>操作</th></tr></thead>
   <tbody id="bw-clients-body"></tbody>
  </table>
 </div>
 <div class="mud-note" id="bw-msg" style="margin-top:12px" role="status" aria-live="polite">--</div>
</section>
<div class="bw-modal" id="bw-qr-modal" hidden>
 <div class="bw-modal-card" role="dialog" aria-modal="true" aria-labelledby="bw-qr-title">
  <h3 id="bw-qr-title" style="margin-top:0">扫码连接 Wi-Fi</h3>
  <div class="bw-muted" id="bw-qr-ssid">--</div>
  <div id="bw-qr-body"></div>
  <div style="margin-top:14px"><button class="mud-btn" id="bw-qr-close" type="button">关闭</button></div>
 </div>
</div>`;

		M.localize(root);
		var q = function(id) { return root.querySelector('#bw-' + id); };
		var busy = false, clientsBusy = false, hasSavedPass = false, lastCfg = initialCfg || {};
		var bandNames = { bg: '2.4 GHz', a: '5 GHz', '6ghz': '6 GHz' };
		var secNames = { wpa2: 'WPA2-PSK', 'wpa2-wpa3': 'WPA2/WPA3 混合', wpa3: 'WPA3-SAE', open: '开放网络' };

		function setText(id, text) { q(id).textContent = text == null || text === '' ? '--' : String(text); }

		function paintStatus(c) {
			c = c || {};
			lastCfg = c;
			hasSavedPass = !!c.has_password;
			var badge = q('state-badge');
			badge.textContent = M.translate(c.active ? '运行中' : '已关闭');
			badge.className = 'bw-badge ' + (c.active ? 'on' : 'off');
			setText('s-ssid', c.ssid || '--');
			var bLabel = bandNames[c.band] || c.band || '--';
			setText('s-chan', (c.channel != null ? ('信道 ' + c.channel + ' · ') : '') + (c.width || '--') + ' · ' + bLabel + (c.standard ? ' · Wi-Fi ' + c.standard : ''));
			var txVal = c.txpower;
			setText('s-txpower', (txVal == null || txVal === '' || txVal === 'auto') ? '自动' : (isFinite(Number(txVal)) ? (txVal + ' dBm') : String(txVal)));
			setText('s-clients', c.clients_count != null ? (c.clients_count + ' 台') : '--');
			setText('s-freq', (c.freq ? (c.freq + ' MHz') : '--') + ' · ' + (c.country || '默认地区'));
			setText('s-proto', (c.standard ? ('Wi-Fi ' + c.standard) : '自动协商') + ' · ' + (secNames[c.security] || c.security || '--') + (c.hidden ? ' · 隐藏 SSID' : ''));
			var lanParts = [];
			if (c.fixed_ip) {
				lanParts.push('固定 http://' + c.fixed_ip + ':' + (c.port || 8080));
			} else if (c.fixed_ip_conflict) {
				lanParts.push('固定 IP 冲突：' + c.fixed_ip_conflict);
			} else if (c.fixed_lan_ip) {
				lanParts.push('固定 ' + c.fixed_lan_ip + (c.active ? '（待绑定）' : '（开热点生效）'));
			} else {
				lanParts.push('固定 IP 已关闭');
			}
			if (c.ip) lanParts.push('动态网关 ' + c.ip);
			setText('s-lanip', lanParts.join(' · '));
		}

		function ensureOption(sel, value, label) {
			if (!sel || !sel.options || value == null || value === '') return;
			var v = String(value);
			for (var i = 0; i < sel.options.length; i++) if (sel.options[i].value === v) return;
			var opt = document.createElement('option');
			opt.value = v; opt.textContent = label || v;
			sel.appendChild(opt);
		}

		function fillForm(c) {
			c = c || {};
			q('enabled').checked = !!c.active;
			if (c.ssid) q('ssid').value = c.ssid;
			q('band').value = (c.band === 'bg' || c.band === '6ghz') ? c.band : 'a';
			q('sec').value = (c.security === 'wpa3' || c.security === 'wpa2-wpa3' || c.security === 'open') ? c.security : 'wpa2';
			q('hidden').checked = !!c.hidden;
			ensureOption(q('country'), c.country || '', (c.country || '') + '（当前）');
			q('country').value = c.country || '';
			q('pass').value = '';
			q('pass').placeholder = c.has_password ? '留空保持当前密码' : '请输入 8-63 位密码';
			var fixInput = q('fixed-ip');
			if (fixInput && document.activeElement !== fixInput) {
				fixInput.value = c.fixed_lan_ip || '';
			}
			syncBandRules();
		}

		function syncBandRules() {
			var b = q('band').value, secSel = q('sec');
			var openOpt = secSel && secSel.querySelector('option[value="open"]');
			if (openOpt) openOpt.disabled = (b === '6ghz');
			if (b === '6ghz' && secSel.value !== 'wpa3') secSel.value = 'wpa3';
		}

		function cellText(text, cls) {
			var td = document.createElement('td');
			if (cls) td.className = cls;
			td.textContent = text == null ? '--' : String(text);
			return td;
		}

		function twoLine(top, bottom) {
			var td = document.createElement('td');
			var d1 = document.createElement('div'); d1.textContent = top;
			var d2 = document.createElement('div'); d2.className = 'bw-muted'; d2.textContent = bottom;
			td.append(d1, d2);
			return td;
		}

		function paintClients(data) {
			data = data || {};
			var list = Array.isArray(data.clients) ? data.clients : [];
			var tbody = q('clients-body');
			tbody.textContent = '';
			setText('s-clients', (data.clients_count != null ? data.clients_count : list.length) + ' 台');
			if (!list.length) {
				var tr0 = document.createElement('tr'), td0 = cellText('当前没有已连客户端', 'bw-empty');
				td0.colSpan = 8; tr0.appendChild(td0); tbody.appendChild(tr0);
				return;
			}
			list.forEach(function(st) {
				var tr = document.createElement('tr');
				var nameTd = cellText(st.hostname || '未命名设备');
				var macTd = cellText(st.mac || '--', 'bw-mono');
				var sigNum = (st.signal === null || st.signal === undefined || st.signal === '') ? NaN : Number(st.signal);
				var hasSig = isFinite(sigNum) && sigNum >= -120 && sigNum < 0;
				var sigText = hasSig ? (sigNum + ' dBm · ' + signalQuality(sigNum)) : '--';
				var ackNum = (st.ack_signal === null || st.ack_signal === undefined || st.ack_signal === '') ? NaN : Number(st.ack_signal);
				if (isFinite(ackNum) && ackNum >= -120 && ackNum < 0) macTd.title = 'ACK 信号: ' + ackNum + ' dBm';
				var sigTd = cellText(sigText);
				if (hasSig) sigTd.style.color = sigNum >= -70 ? '#37c978' : (sigNum >= -80 ? '#e2b93b' : '#ef6461');
				var rateTd = twoLine('↑ ' + fmtRate(st.uplink_mbps != null ? st.uplink_mbps : st.rx_rate), '↓ ' + fmtRate(st.downlink_mbps != null ? st.downlink_mbps : st.tx_rate));
				var durTd = cellText(fmtDuration(st.connected_time != null ? st.connected_time : st.uptime));
				var flowTd = twoLine('↑ ' + fmtBytes(st.uplink_bytes), '↓ ' + fmtBytes(st.downlink_bytes));
				var actTd = document.createElement('td');
				var btn = document.createElement('button');
				btn.type = 'button'; btn.className = 'mud-btn'; btn.textContent = '断开连接';
				btn.onclick = function() {
					if (clientsBusy || self._disposed) return;
					M.confirmBox('断开客户端？', '确定断开客户端 ' + (st.hostname || st.ip || st.mac) + ' (' + st.mac + ') 吗？', { danger: true, okText: '断开' })
						.then(function(yes) {
							if (!yes || self._disposed) return;
							clientsBusy = true; btn.disabled = true; btn.textContent = '断开中…';
							callKick(st.mac).then(function(r) {
								if (self._disposed) return;
								if (r && r.ok) {
									M.toast('已断开客户端 ' + st.mac, { type: 'success' });
									q('msg').textContent = '已踢出 ' + st.mac + '，客户端列表稍后自动更新。';
									setTimeout(function() { clientsBusy = false; if (!self._disposed) refreshClients(); }, 600);
								} else {
									M.toast((r && r.error) || '断开失败', { type: 'error' });
									q('msg').textContent = '断开失败：' + ((r && r.error) || '未知错误');
									clientsBusy = false; btn.disabled = false; btn.textContent = '断开连接';
								}
							}).catch(function(e) {
								clientsBusy = false; btn.disabled = false; btn.textContent = '断开连接';
								if (!self._disposed) q('msg').textContent = '断开请求失败：' + e.message;
							});
						});
				};
				actTd.appendChild(btn);
				tr.append(nameTd, cellText(st.ip || '--', 'bw-mono'), macTd, sigTd, rateTd, durTd, flowTd, actTd);
				tbody.appendChild(tr);
			});
		}

		function refreshClients(quiet) {
			if (clientsBusy || self._disposed) return Promise.resolve();
			clientsBusy = true;
			return callClients().then(function(r) {
				if (self._disposed) return;
				if (r && r.ok !== false) paintClients(r);
				else if (!quiet) q('msg').textContent = '客户端列表读取失败：' + ((r && r.error) || '未知错误');
			}).catch(function(e) {
				if (!self._disposed && !quiet) q('msg').textContent = '客户端列表读取失败：' + e.message;
			}).finally(function() { clientsBusy = false; });
		}

		q('band').onchange = syncBandRules;
		q('eye').onclick = function() {
			var p = q('pass');
			p.type = p.type === 'password' ? 'text' : 'password';
			q('eye').textContent = p.type === 'password' ? '显示' : '隐藏';
		};
		q('refresh').onclick = function() {
			if (busy) return;
			busy = true; q('msg').textContent = '正在读取热点状态与配置…';
			Promise.all([callGet(), callClients()]).then(function(rs) {
				if (self._disposed) return;
				paintStatus(rs[0]); fillForm(rs[0]); paintClients(rs[1]);
				q('msg').textContent = (rs[0] && rs[0].ok !== false) ? '已刷新。' : ('读取失败：' + ((rs[0] && rs[0].error) || '未知错误'));
			}).catch(function(e) {
				if (!self._disposed) q('msg').textContent = '刷新失败：' + e.message;
			}).finally(function() { busy = false; });
		};
		q('clients-refresh').onclick = function() { refreshClients(false); };

		function paintIdle(data) {
			var sel = q('idle');
			if (!sel) return;
			var raw = data && data.minutes != null && data.minutes !== '' ? Number(data.minutes) : 0;
			var m = (isFinite(raw) && raw >= 0 && raw <= 120) ? Math.floor(raw) : 0;
			ensureOption(sel, String(m), m === 0 ? '关闭（常开不休眠）' : (m + ' 分钟无客户端后自动关闭'));
			sel.value = String(m);
		}
		paintIdle(initialIdle);

		var idleSel = q('idle');
		if (idleSel) idleSel.onchange = function() {
			var minutes = Number(idleSel.value);
			idleSel.disabled = true;
			callIdleSet(minutes).then(function(r) {
				if (self._disposed) return;
				if (r && r.ok) {
					paintIdle(r);
					M.toast(minutes ? ('无客户端自动休眠已设为 ' + minutes + ' 分钟') : '已关闭无客户端自动休眠', { type: 'success' });
				} else {
					M.toast((r && r.error) || '自动休眠设置保存失败', { type: 'error' });
					callIdleGet().then(paintIdle).catch(function() {});
				}
			}).catch(function(e) {
				if (!self._disposed) M.toast('自动休眠设置失败：' + e.message, { type: 'error' });
			}).finally(function() { idleSel.disabled = false; });
		};

		function submitFixedIp(rawVal) {
			var val = String(rawVal == null ? '' : rawVal).trim();
			var saveBtn = q('fixed-save'), inp = q('fixed-ip');
			if (val !== '' && !isValidPrivateIPv4(val)) {
				M.toast('请输入合法私网 IPv4（如 192.168.43.1 或 10.42.0.1，不可为 .0/.255），或留空关闭', { type: 'error' });
				return;
			}
			if (saveBtn) saveBtn.disabled = true;
			callFixedIpSet(val).then(function(r) {
				if (self._disposed) return;
				if (r && r.ok) {
					if (inp) inp.value = r.fixed_lan_ip || '';
					paintStatus(Object.assign({}, lastCfg, r));
					var msg = r.fixed_lan_ip
						? ('固定热点 IP 已设为 ' + r.fixed_lan_ip + (r.fixed_ip_conflict ? ('（注意：' + r.fixed_ip_conflict + '）') : (r.active ? '，已保存并将在 1 秒内生效' : '，下次开启热点自动生效')))
						: '已关闭固定热点 IP（仅使用系统动态网关）';
					M.toast(msg, { type: r.fixed_ip_conflict ? 'warn' : 'success' });
					q('msg').textContent = msg;
					setTimeout(function() {
						if (!self._disposed) callGet().then(paintStatus).catch(function() {});
					}, 1200);
				} else {
					var err = (r && r.error) || '固定 IP 保存失败';
					M.toast(err, { type: 'error' });
					q('msg').textContent = '固定 IP 保存失败：' + err;
				}
			}).catch(function(e) {
				if (!self._disposed) M.toast('固定 IP 请求失败：' + e.message, { type: 'error' });
			}).finally(function() { if (saveBtn) saveBtn.disabled = false; });
		}
		var fixedSaveBtn = q('fixed-save');
		if (fixedSaveBtn) fixedSaveBtn.onclick = function() {
			submitFixedIp(q('fixed-ip') ? q('fixed-ip').value : '');
		};
		root.querySelectorAll('[data-fixed-ip]').forEach(function(btn) {
			btn.onclick = function() {
				var v = btn.getAttribute('data-fixed-ip') || '';
				if (q('fixed-ip')) q('fixed-ip').value = v;
				submitFixedIp(v);
			};
		});

		function closeQrModal() { q('qr-modal').hidden = true; }
		q('qr-close').onclick = closeQrModal;
		q('qr-modal').onclick = function(ev) { if (ev.target === q('qr-modal')) closeQrModal(); };
		q('qr').onclick = function() {
			var modal = q('qr-modal'), bodyEl = q('qr-body');
			bodyEl.textContent = '正在生成二维码…';
			modal.hidden = false;
			callQr().then(function(r) {
				if (self._disposed) return;
				bodyEl.textContent = '';
				if (!r || !r.ok) {
					bodyEl.textContent = '生成失败：' + ((r && r.error) || '请确认热点配置已保存');
					return;
				}
				setText('qr-ssid', r.ssid || '');
				if (r.png_base64) {
					var img = document.createElement('img');
					img.alt = 'Wi-Fi 连接二维码';
					img.src = 'data:image/png;base64,' + r.png_base64;
					bodyEl.appendChild(img);
					var tip = document.createElement('div');
					tip.textContent = '使用手机相机或另一台设备扫码连接（二维码包含热点密码，请勿公开分享）。';
					tip.className = 'bw-muted';
					bodyEl.appendChild(tip);
				}
				var qrPayload = r.qr_text || r.payload || '';
				if (qrPayload) {
					var pre = document.createElement('div');
					pre.className = 'bw-qr-text';
					pre.textContent = qrPayload;
					var copyBtn = document.createElement('button');
					copyBtn.type = 'button';
					copyBtn.className = 'mud-btn';
					copyBtn.style.marginTop = '10px';
					copyBtn.textContent = '复制连接串';
					copyBtn.onclick = function() {
						if (navigator.clipboard && navigator.clipboard.writeText) {
							navigator.clipboard.writeText(qrPayload).then(function() {
								M.toast('已复制 Wi-Fi 连接串', { type: 'success' });
							}).catch(function() { M.toast('请手动长按上方文本复制', { type: 'info' }); });
						} else {
							M.toast('请手动长按上方文本复制', { type: 'info' });
						}
					};
					bodyEl.append(pre, copyBtn);
				}
			}).catch(function(e) {
				if (!self._disposed) bodyEl.textContent = '二维码请求失败：' + e.message;
			});
		};

		q('apply').onclick = function() {
			if (busy) return;
			var ssid = q('ssid').value.trim();
			var pass = q('pass').value;
			var sec = q('sec').value;
			if (!ssid) { M.toast('请填写热点名称 SSID', { type: 'error' }); return; }
			if (utf8ByteLength(ssid) > 32) { M.toast('热点名称 (SSID) UTF-8 长度不能超过 32 字节', { type: 'error' }); return; }
			if (sec !== 'open') {
				if (pass !== '' && (pass.length < 8 || pass.length > 63)) {
					M.toast('WPA/WPA2/WPA3 热点密码须为 8–63 位字符', { type: 'error' }); return;
				}
				if (pass === '' && !hasSavedPass) {
					M.toast('当前加密方式需要设置 8–63 位热点密码', { type: 'error' }); return;
				}
			}
			busy = true; q('apply').disabled = true; q('msg').textContent = '正在应用配置，热点将短暂重启…';
			callSet(
				q('enabled').checked ? '1' : '0',
				ssid,
				pass,
				q('band').value,
				lastCfg.standard || '',
				sec,
				q('hidden').checked ? '1' : '0',
				q('country').value,
				''
			).then(function(r) {
				if (self._disposed) return;
				if (r && r.ok) {
					paintStatus(r.config || {}); fillForm(r.config || {});
					var noteTxt = r.note ? ('（' + r.note + '）') : '';
					q('msg').textContent = '已应用并生效！' + noteTxt;
					M.toast('Wi-Fi 热点配置已生效' + noteTxt, { type: 'success' });
					setTimeout(function() { if (!self._disposed) refreshClients(true); }, 1200);
				} else {
					var err = (r && r.error) || '应用失败';
					q('msg').textContent = '失败：' + err;
					M.toast(err, { type: 'error' });
				}
			}).catch(function(e) {
				if (!self._disposed) q('msg').textContent = '请求超时或连接中断（若你正连着热点，请重新连回后刷新）：' + e.message;
			}).finally(function() { busy = false; q('apply').disabled = false; });
		};

		paintStatus(initialCfg);
		fillForm(initialCfg);
		paintClients(initialClients || { clients: [], clients_count: initialCfg.clients_count });
		q('msg').textContent = initialCfg.ok === false ? ('读取失败：' + (initialCfg.error || '未知错误')) : '与手机系统「设置 → 热点」共用底层驱动；修改配置会短暂断开热点重连。';
		this._timer = setInterval(function() {
			if (self._disposed || !root.isConnected) { clearInterval(self._timer); self._timer = null; return; }
			if (!busy && !clientsBusy && (typeof document.hidden === 'undefined' || !document.hidden)) refreshClients(true);
		}, 5000);
		return root;
	},
	unload: function() {
		this._disposed = true;
		if (this._timer) { clearInterval(this._timer); this._timer = null; }
	},
	handleSaveApply: null, handleSave: null, handleReset: null
});
