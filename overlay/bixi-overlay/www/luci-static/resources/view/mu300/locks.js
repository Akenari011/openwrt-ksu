'use strict';
'require view';
'require mu300.refresh as R';
'require mu300.common as M';
'require mu300.roaming as Roaming';

/* 网络锁定（高通 QMI NAS 原生适配版）：
 * 模式 / 频段 / EN-DC / 小区锁定经 ubus mu300dash lock_set -> 宿主机 bixi-owrtd AF_QIPCRTR QMI NAS；
 * VoLTE / VoNR 由原厂 Android / HyperOS 协议栈托管并实时展示 IMS 注册态。 */

var MODES = [
	[ 'auto', '自动' ],
	[ '4g', '仅 4G' ],
	[ 'sa', '5G SA' ],
	[ 'nr_only', '仅 5G SA' ],
	[ 'nsa', '5G NSA' ]
];

var NR_BAND_OPTIONS = [ '', 'n1', 'n3', 'n5', 'n7', 'n8', 'n20', 'n28', 'n38', 'n40', 'n41', 'n66', 'n71', 'n77', 'n78', 'n79' ];

function inferBand(rat, ch) {
	var n = Number(ch);
	if (!isFinite(n) || n < 0) return '';
	if (rat === 'nr') {
		if (n >= 620000 && n <= 653333) return 'n78';
		if (n >= 653334 && n <= 680000) return 'n77';
		if (n >= 693334 && n <= 733333) return 'n79';
		if (n >= 499200 && n <= 537999) return 'n41';
		if (n >= 514000 && n <= 524000) return 'n38';
		if (n >= 460000 && n <= 480000) return 'n40';
		if (n >= 422000 && n <= 434000) return 'n1';
		if (n >= 386000 && n <= 398000) return 'n2';
		if (n >= 361000 && n <= 376000) return 'n3';
		if (n >= 173800 && n <= 178800) return 'n5';
		if (n >= 524000 && n <= 538000) return 'n7';
		if (n >= 185000 && n <= 192000) return 'n8';
		if (n >= 145800 && n <= 149200) return 'n12';
		if (n >= 151600 && n <= 160600) return 'n28';
		if (n >= 158200 && n <= 164200) return 'n20';
		if (n >= 422000 && n <= 440000) return 'n66';
		if (n >= 123400 && n <= 130400) return 'n71';
		return '';
	}
	if (rat === 'lte') {
		if (n >= 0 && n <= 599) return 'B1';
		if (n >= 600 && n <= 1199) return 'B2';
		if (n >= 1200 && n <= 1949) return 'B3';
		if (n >= 1950 && n <= 2399) return 'B4';
		if (n >= 2400 && n <= 2649) return 'B5';
		if (n >= 2750 && n <= 3449) return 'B7';
		if (n >= 3450 && n <= 3799) return 'B8';
		if (n >= 5010 && n <= 5179) return 'B12';
		if (n >= 5180 && n <= 5279) return 'B13';
		if (n >= 5730 && n <= 5849) return 'B17';
		if (n >= 5850 && n <= 5999) return 'B18';
		if (n >= 6000 && n <= 6149) return 'B19';
		if (n >= 6150 && n <= 6449) return 'B20';
		if (n >= 8040 && n <= 8689) return 'B25';
		if (n >= 8690 && n <= 9039) return 'B26';
		if (n >= 9210 && n <= 9659) return 'B28';
		if (n >= 36200 && n <= 36349) return 'B34';
		if (n >= 37750 && n <= 38249) return 'B38';
		if (n >= 38250 && n <= 38649) return 'B39';
		if (n >= 38650 && n <= 39649) return 'B40';
		if (n >= 39650 && n <= 41589) return 'B41';
		if (n >= 41590 && n <= 43589) return 'B42';
		if (n >= 55240 && n <= 56739) return 'B48';
		if (n >= 66436 && n <= 67335) return 'B66';
		if (n >= 68586 && n <= 68935) return 'B71';
	}
	return '';
}

function formatCellKey(key) {
	var parts = String(key || '').split(':');
	var rat = parts[0] === 'nr' ? '5G NR' : (parts[0] === 'lte' ? '4G LTE' : String(parts[0] || '').toUpperCase());
	var fp = (parts[1] || '').split(',');
	var band = fp[3] ? fp[3] : inferBand(parts[0], fp[0]);
	var out = rat + (band ? ' · ' + band : '') + ' · 频点 ' + (fp[0] || '?');
	if (fp[1] && fp[1] !== 'any') out += ' · PCI ' + fp[1];
	else if (parts[0] === 'nr') out += '（仅锁频点）';
	if (parts[0] === 'nr' && fp[2]) out += ' · SCS ' + fp[2] + 'kHz';
	return out;
}

return view.extend({
	load: function() { return Promise.resolve(); },

	render: function() {
		M.injectCss();
		M.watchSms();
		var root = document.createElement('div');
		this._root = root;
		this._disposed = false;
		this._timers = [];
		root.className = 'mud mud-locks';
		root.innerHTML = `
<style>
.mud-cell-form{margin:8px 0;display:flex;flex-wrap:wrap;gap:6px;align-items:center}
.mud-cell-input{box-sizing:border-box;min-height:36px;padding:6px 10px;border:1px solid var(--hairline,var(--border,#444));border-radius:var(--radius-base,.5rem);background:var(--surface,var(--background,#18181c));color:var(--text,#eee);font:inherit;font-size:.82rem}
.mud-cell-input:focus{outline:2px solid var(--brand,var(--primary,#2f7bf6));outline-offset:1px}
</style>
<div class="mud-card mud-hero">
  <div class="mud-hero-l">
    <div class="mud-lock-heading" style="font-size:.78rem;color:var(--text-muted,var(--text-light,#777))">
      <span class="mud-heading-label">当前驻网</span>
      <span class="mud-progress mud-lock-progress" id="mud-serving-progress" role="status"></span>
    </div>
    <div style="font-size:1.25rem;font-weight:700;margin-top:2px" id="mud-srv-rat">--</div>
    <div class="mud-cellline" id="mud-srv"></div>
  </div>
  <div class="mud-hero-r">
    <div class="mud-rsrp" id="mud-srv-rsrp" style="font-size:1.9rem">--</div>
    <div class="mud-chips" id="mud-srv-chips"></div>
  </div>
</div>

<div class="mud-sec">
  <h3 class="mud-lock-heading"><span class="mud-heading-label">网络模式 · EN-DC</span><span class="mud-progress mud-lock-progress" id="mud-lock-progress" role="status"></span></h3>
  <div class="mud-ctl" id="mud-lock-modes" style="grid-template-columns:repeat(auto-fit,minmax(96px,1fr));max-width:600px"></div>
  <div class="mud-ctl" style="margin-top:7px;grid-template-columns:1fr 1fr;max-width:340px">
    <button class="mud-btn" id="mud-lock-endc">EN-DC</button>
    <button class="mud-btn" id="mud-lock-refresh">刷新锁定状态</button>
  </div>
  <div class="mud-ctl" style="margin-top:7px;max-width:340px">
    <button class="mud-btn" id="mud-lock-auto-apply">开机自动应用</button>
  </div>
  <div class="mud-note">关闭后只停止下次开机回放，已保存的网络与频段设置不会被删除。</div>
</div>

<div id="mud-roaming"></div>
<div class="mud-sec">
  <h3>VoLTE · VoNR</h3>
  <div class="mud-note">由原厂 Android / HyperOS 协议栈托管（可在系统 SIM 卡设置中开关 VoLTE / VoNR）。</div>
  ${['volte', 'vonr'].map(function(kind) {
    var name = { volte: 'VoLTE', vonr: 'VoNR' }[kind];
    return '<div class="mud-r mud-voice-row"><span class="mud-k">' + name + '</span>' +
      '<span class="mud-v" id="mud-lock-' + kind + '-state">--</span>' +
      '<button type="button" class="mud-btn mud-voice-switch" data-voice="' + kind + '" role="switch" aria-label="' + name + '" aria-checked="false" disabled style="display:none">' +
      '<span class="mud-voice-track" aria-hidden="true"></span></button></div>';
  }).join('')}
  <div class="mud-note">在 5G SA 驻网下自动优先使用 VoNR，4G 驻网下自动使用 VoLTE。</div>
</div>

<div class="mud-sec">
  <h3>频段锁定</h3>
  <div class="mud-cols">
    <div>
      <div class="mud-rows">
        <div class="mud-r"><span class="mud-k">NR 频段</span><span class="mud-v" id="mud-lock-nrline">--</span></div>
      </div>
      <div class="mud-chiprow" id="mud-lock-nr"></div>
    </div>
    <div>
      <div class="mud-rows">
        <div class="mud-r"><span class="mud-k">LTE 频段</span><span class="mud-v" id="mud-lock-lteline">--</span></div>
      </div>
      <div class="mud-chiprow" id="mud-lock-lte"></div>
    </div>
  </div>
  <div class="mud-ctl" style="margin-top:8px;max-width:360px">
    <button class="mud-btn" id="mud-lock-nr-apply">应用 NR 频段</button>
    <button class="mud-btn" id="mud-lock-lte-apply">应用 LTE 频段</button>
  </div>
</div>

<div class="mud-sec">
  <h3 class="mud-lock-heading"><span class="mud-heading-label">邻区监测与小区锁定</span><span class="mud-progress mud-lock-progress" id="mud-neighbor-progress" role="status"></span></h3>
  <div id="mud-lockedcells"></div>
  <div class="mud-cell-form">
    <select class="mud-cell-input" id="mud-cell-rat" style="flex:0 0 92px">
      <option value="nr">5G NR</option>
      <option value="lte">4G LTE</option>
    </select>
    <input class="mud-cell-input" id="mud-cell-arfcn" type="number" min="0" max="3279165" inputmode="numeric" placeholder="频点 ARFCN / EARFCN" style="flex:1 1 135px;min-width:120px" />
    <input class="mud-cell-input" id="mud-cell-pci" type="number" min="0" max="1007" inputmode="numeric" placeholder="PCI (NR 可空仅锁频点)" style="flex:1 1 125px;min-width:110px" />
    <select class="mud-cell-input" id="mud-cell-band" style="flex:0 0 108px" title="可选：若频点跨重叠 NR 频段，可手动指定频段">
      ${NR_BAND_OPTIONS.map(function(b) {
        return '<option value="' + b + '">' + (b ? b : '频段自动') + '</option>';
      }).join('')}
    </select>
    <select class="mud-cell-input" id="mud-cell-scs" style="flex:0 0 106px" title="子载波间隔 SCS（默认按频段自动推断：FDD=15kHz，TDD=30kHz）">
      <option value="">SCS 自动</option>
      <option value="15">15 kHz</option>
      <option value="30">30 kHz</option>
      <option value="60">60 kHz</option>
      <option value="120">120 kHz</option>
    </select>
    <button class="mud-btn" id="mud-cell-apply" type="button" style="flex:0 0 auto">锁定小区</button>
  </div>
  <div class="mud-scroll">
  <table class="mud-table"><thead><tr><th>制式/频段</th><th>PCI</th><th>频点</th><th>RSRP</th><th>RSRQ</th><th>SINR</th><th></th></tr></thead>
  <tbody id="mud-neigh"><tr><td colspan="7" style="color:var(--text-muted,var(--text-light,#777))">--</td></tr></tbody></table>
  </div>
  <div class="mud-note">应用模式、频段或小区锁定通过高通 QMI NAS 原生下发，蜂窝可能短暂重选驻网。频段全不选再点应用 = 恢复全部硬件支持频段。</div>
</div>

<div class="mud-sec">
  <h3>清除全部蜂窝锁定</h3>
  <div class="mud-note">按当前查看 SIM 恢复自动网络模式与全部硬件支持频段、解除 NR/LTE 小区锁定并开启 EN-DC；只清除当前卡的已保存锁定。</div>
  <div class="mud-ctl" style="margin-top:10px;max-width:400px">
    <button class="mud-btn warn" id="mud-lock-reset">清除当前 SIM 全部锁定</button>
  </div>
</div>`;
		M.localize(root);
		this.wire(root);
		M.simSelector(root);
		return root;
	},

	wire: function(root) {
		var self = this;
		this.lockSel = { nr: {}, lte: {} };
		this.lockCand = { nr: [], lte: [] };
		this.Q = function(id) { return root.querySelector('#mud-' + id); };
		this._roaming = Roaming.mount(this.Q('roaming'));

		var apply = function(kind, val, what, opts) {
			opts = opts || {};
			var slot = M.selectedSlot();
			opts.slot = slot;
			var defaultMsg = opts.noSfun
				? '将更新当前 SIM 卡的蜂窝配置，可能引起短时网络重选。'
				: '将通过高通 QMI NAS 更新射频策略，蜂窝连接可能短暂重选或中断。';
			var isDanger = opts.danger !== undefined ? !!opts.danger : !opts.noSfun;
			return M.confirmBox(
				opts.title || (M.translate('应用「%s」？').replace('%s', what)),
				opts.message || M.translate(defaultMsg),
				{ danger: isDanger, okText: opts.okText || '应用' }
			).then(function(go) {
				if (self._disposed || !go || !root.isConnected) return;
				if (M.selectedSlot() !== slot) { self.note('查看卡槽已改变，请重新确认操作', 'info'); return; }
				applyNow(kind, val, what, opts);
			});
		};
		var applyNow = function(kind, val, what, opts) {
			if (self._applying) { self.note('另一项网络设置仍在执行，请稍后重试', 'info'); return; }
			self._applying = true;
			var btn = opts.btn;
			if (opts.optimistic) opts.optimistic();
			M.busy(btn, true);
			self.note('正在通过 QMI 应用 ' + what + ' …', 'busy');
			var run = function() {
				if (opts.prepare && (self._disposed || M.selectedSlot() !== opts.slot))
					throw new Error(M.translate('查看卡槽已改变，请重新确认操作'));
				return M.callLockSet(kind, val);
			};
			var operation = opts.prepare ? Promise.resolve().then(opts.prepare).then(run) : run();
			operation.then(function(r) {
				if (self._disposed) return;
				r = r || {};
				if (!r.ok) {
					self._applying = false;
					M.busy(btn, false);
					self.note('失败：' + (r.error || '未知错误'), 'error');
					self.refresh();
					return;
				}
				self.note('正在确认设置结果…', 'busy');
				return self.readback(r, btn);
			}, function(error) { self._applying = false; M.busy(btn, false); self.note(error && error.message || '调用失败', 'error'); });
		};

		this.Q('lock-modes').innerHTML = MODES.map(function(m) {
			return '<button class="mud-btn" data-mode="' + m[0] + '">' + M.esc(M.translate(m[1])) + '</button>';
		}).join('');
		root.querySelectorAll('#mud-lock-modes .mud-btn').forEach(function(b) {
			b.onclick = function() {
				var m = b.getAttribute('data-mode');
				if (m === (self.lastLock && self.lastLock.mode && self.lastLock.mode.label)) return;
				var btn = b;
				apply('mode', m, M.translate('网络模式') + '：' + b.textContent, {
					btn: btn,
					danger: true,
					message: '将通过高通 QMI NAS 切换当前 SIM 的网络制式，蜂窝可能短暂重选。',
					optimistic: function() {
						Array.prototype.forEach.call(self.Q('lock-modes').querySelectorAll('.mud-btn'), function(x) {
							x.className = x === btn ? 'mud-btn on' : 'mud-btn';
						});
					}
				});
			};
		});
		this.Q('lock-endc').onclick = function() {
			var on = self.lastLock && self.lastLock.endc === '1';
			var btn = this;
			apply('endc', on ? 'off' : 'on', on ? '关闭 EN-DC（NSA 锚点）' : '开启 EN-DC（NSA 锚点）', {
				btn: btn,
				noSfun: true,
				message: on
					? '关闭 EN-DC 后将停止通过 4G 锚点附加 5G NSA 载波，不影响纯 5G SA 驻网。'
					: '开启 EN-DC 后允许在 4G 锚点下附加 5G NSA 载波。',
				optimistic: function() {
					btn.className = 'mud-btn' + (on ? '' : ' on');
					btn.textContent = on ? 'EN-DC' : 'EN-DC ✓';
				}
			});
		};
		this.Q('lock-auto-apply').onclick = function() {
			var on = !self.lastLock || self.lastLock.auto_apply !== 0;
			var btn = this;
			apply('auto_apply', on ? 'off' : 'on', on ? '关闭开机自动应用' : '开启开机自动应用', {
				btn: btn,
				noSfun: true,
				message: on
					? '关闭后下次开机将不再自动重放当前卡的锁定设置，已保存配置本身不会删除。'
					: '开启后每次容器/守护启动将自动重放已保存的模式与频段锁定配置。',
				optimistic: function() {
					btn.className = 'mud-btn' + (on ? '' : ' on');
					btn.textContent = M.translate(on ? '开机自动应用' : '开机自动应用 ✓');
				}
			});
		};
		root.querySelectorAll('[data-voice]').forEach(function(btn) {
			btn.onclick = function() {
				var kind = btn.dataset.voice, state = (self.lastLock || {})[kind];
				if (self._applying || btn.disabled || !state || typeof state.enabled !== 'boolean') return;
				var val = state.enabled ? 'off' : 'on';
				var name = { volte: 'VoLTE', vonr: 'VoNR' }[kind];
				apply(kind, val, M.translate(val === 'on' ? '开启' : '关闭') + ' ' + name, {
					btn: btn,
					noSfun: true,
					message: '将修改 ' + name + ' 开关状态。'
				});
			};
		});
		this.Q('lock-refresh').onclick = function() {
			var btn = this;
			M.busy(btn, true);
			self.note('正在直读调制解调器（QMI）…', 'busy');
			L.resolveDefault(M.callLockFresh('1')).then(function(l) {
				if (self._disposed) return;
				M.busy(btn, false);
				l = l || {};
				self.lastLock = l;
				self.paint();
				if (l.error) {
					self.note('刷新失败：' + l.error, 'error');
				} else {
					self.note('已刷新', 'success');
				}
				var nb = self.Q('neigh');
				if (nb && self.lastCell) nb.innerHTML = M.neighborRows(self.neighborCell || self.lastCell, self.lastLock.cells || []);
			}, function() { M.busy(btn, false); self.note('刷新失败', 'error'); });
			self.loadServing();
		};

		this.chipRow = function(el, rat, cand) {
			el.innerHTML = cand.map(function(b) {
				return '<span class="mud-chip" data-rat="' + rat + '" data-b="' + b + '">' + (rat === 'nr' ? 'n' : 'B') + b + '</span>';
			}).join('');
			Array.prototype.forEach.call(el.children, function(ch) {
				var b = ch.getAttribute('data-b');
				if (self.lockSel[rat][b]) ch.className = 'mud-chip on';
			});
		};
		['nr', 'lte'].forEach(function(rat) {
			self.Q('lock-' + rat + '-apply').disabled = true;
			self.Q('lock-' + rat).textContent = M.translate('等待模组能力数据');
		});
		['nr', 'lte'].forEach(function(rat) {
			self.Q('lock-' + rat).addEventListener('click', function(ev) {
				if (self._applying) return;
				var ch = ev.target && ev.target.closest ? ev.target.closest('[data-b]') : ev.target;
				if (!ch || !ch.getAttribute || !ch.getAttribute('data-b')) return;
				var b = ch.getAttribute('data-b');
				self.lockSel[rat][b] = !self.lockSel[rat][b];
				ch.className = self.lockSel[rat][b] ? 'mud-chip on' : 'mud-chip';
			});
		});
		var selBands = function(rat) {
			return Object.keys(self.lockSel[rat]).filter(function(b) { return self.lockSel[rat][b]; })
				.map(Number).sort(function(a, b) { return a - b; });
		};
		this.Q('lock-nr-apply').onclick = function() {
			var sel = selBands('nr');
			if (!sel.length) return apply('nr', '', 'NR 频段：恢复自动', {
				btn: this,
				message: '将恢复当前 SIM 全部硬件支持的 5G NR 频段，蜂窝可能短暂重选。'
			});
			apply('nr', sel.join(','), 'NR 频段锁定：n' + sel.join(' n'), {
				btn: this,
				message: '将仅允许当前 SIM 接入所选 5G NR 频段，若周边无对应基站可能导致无法驻留 5G。'
			});
		};
		this.Q('lock-lte-apply').onclick = function() {
			var sel = selBands('lte');
			if (!sel.length) return apply('lte', '', 'LTE 频段：恢复自动', {
				btn: this,
				message: '将恢复当前 SIM 全部硬件支持的 4G LTE 频段，蜂窝可能短暂重选。'
			});
			apply('lte', sel.join(','), 'LTE 频段锁定：B' + sel.join(' B'), {
				btn: this,
				message: '将仅允许当前 SIM 接入所选 4G LTE 频段，若周边无对应基站可能导致无法驻留 4G。'
			});
		};

		this.Q('lock-reset').onclick = function() {
			apply('reset', 'auto', '清除当前 SIM 全部锁定', {
				btn: this,
				noSfun: true,
				danger: true,
				okText: '确认清除',
				title: M.translate('清除 SIM %s 的全部锁定？').replace('%s', Number(M.selectedSlot()) + 1),
				message: '恢复自动网络模式和全部支持频段、解除 NR/LTE 小区锁定并开启 EN-DC，仅清除当前卡的已保存锁定项；蜂窝会短暂重选。'
			});
		};

		/* 切换手动锁小区制式时同步频段/SCS 可见性与 PCI 上限提示 */
		var ratSel = this.Q('cell-rat'), bandSel = this.Q('cell-band'), scsSel = this.Q('cell-scs'), pciIn = this.Q('cell-pci');
		var syncCellForm = function() {
			var isNr = !ratSel || ratSel.value === 'nr';
			if (bandSel) bandSel.style.display = isNr ? '' : 'none';
			if (scsSel) scsSel.style.display = isNr ? '' : 'none';
			if (pciIn) {
				pciIn.max = isNr ? '1007' : '503';
				pciIn.placeholder = M.translate(isNr ? 'PCI (0-1007, 可空)' : 'PCI (0-503, 必填)');
			}
		};
		if (ratSel) ratSel.onchange = syncCellForm;
		syncCellForm();

		/* 已锁定小区表的解锁按钮（委托） */
		var lcBox = this.Q('lockedcells');
		if (lcBox) lcBox.addEventListener('click', function(ev) {
			var btn = ev.target && ev.target.closest ? ev.target.closest('[data-unlock]') : ev.target;
			if (!btn || !btn.getAttribute || !btn.getAttribute('data-unlock')) return;
			var rat = btn.getAttribute('data-unlock');
			apply('cell', 'off-' + rat, '解除 ' + rat.toUpperCase() + ' 小区锁定', {
				btn: btn,
				noSfun: true,
				danger: false,
				okText: '确认解锁',
				message: '将通过高通 QMI NAS 解除 ' + rat.toUpperCase() + ' 小区锁定，网络可能短暂重选。'
			});
		});

		/* 手动锁定 NR/LTE 小区或频点 */
		var cellApplyBtn = this.Q('cell-apply');
		if (cellApplyBtn) cellApplyBtn.onclick = function() {
			var rat = (ratSel && ratSel.value) || 'nr';
			var arfcn = String((self.Q('cell-arfcn') && self.Q('cell-arfcn').value) || '').trim();
			var pci = String((pciIn && pciIn.value) || '').trim();
			var band = String((bandSel && bandSel.value) || '').trim();
			var scs = String((scsSel && scsSel.value) || '').trim();
			if (!/^[0-9]+$/.test(arfcn)) { self.note('请输入有效的频点 (ARFCN / EARFCN)', 'error'); return; }
			var arfcnNum = Number(arfcn);
			if (rat === 'nr' && (arfcnNum <= 0 || arfcnNum > 3279165)) {
				self.note('NR ARFCN 须在 1..3279165 范围内', 'error'); return;
			}
			if (rat === 'lte' && (arfcnNum < 0 || arfcnNum > 262143)) {
				self.note('LTE EARFCN 须在 0..262143 范围内', 'error'); return;
			}
			if (rat === 'lte') {
				if (!/^[0-9]+$/.test(pci) || Number(pci) > 503) {
					self.note('LTE 锁小区必须填写有效 PCI (0..503)', 'error'); return;
				}
			} else if (pci !== '') {
				if (!/^[0-9]+$/.test(pci) || Number(pci) > 1007) {
					self.note('NR PCI 须在 0..1007 范围内', 'error'); return;
				}
			}
			var key;
			if (rat === 'nr') {
				key = 'nr:' + arfcn + ',' + (pci !== '' ? pci : 'any');
				if (band !== '') key += ',' + scs + ',' + band;
				else if (scs !== '') key += ',' + scs;
			} else {
				key = 'lte:' + arfcn + ',' + pci;
			}
			var desc = formatCellKey(key);
			apply('cell', key, '小区锁定：' + desc, {
				btn: this,
				noSfun: true,
				danger: true,
				okText: '锁定',
				message: '目标：' + desc + '\n将通过高通 QMI NAS 锁定该小区，若目标小区不可达将导致断网，需解锁恢复。'
			});
		};

		/* 邻区表逐行一键锁定（委托） */
		var nbBox = this.Q('neigh');
		if (nbBox) nbBox.addEventListener('click', function(ev) {
			var btn = ev.target && ev.target.closest ? ev.target.closest('[data-lock]') : ev.target;
			if (!btn || !btn.getAttribute || !btn.getAttribute('data-lock')) return;
			var key = btn.getAttribute('data-lock');
			var desc = formatCellKey(key);
			apply('cell', key, '锁定小区 ' + desc, {
				btn: btn,
				noSfun: true,
				danger: false,
				okText: '锁定',
				message: '目标：' + desc + '\n将通过高通 QMI NAS 锁定该邻区，蜂窝可能短暂重选。'
			});
		});

		this.loading('serving', true);
		this.loading('neighbor', true);
		this.loading('lock', true);
		this.refresh();
		var active = function() { return !self._disposed && root.isConnected; };
		this._stopMeta = R.poll(function() { return self.loadServingMeta(); }, function() {}, function() { return 2000; }, null, null, active);
		this._stopSignal = R.poll(function() { return self.loadServing(); }, function() {}, function() { return 2000; }, null, null, active);
	},

	note: function(txt, type) {
		if (this._disposed) return;
		if (this._toast) this._toast.close();
		this._toast = M.toast(txt, { type: type || 'info' });
	},

	unload: function() {
		this._disposed = true;
		if (this._roaming) this._roaming.dispose();
		if (this._stopMeta) this._stopMeta();
		if (this._stopSignal) this._stopSignal();
		(this._timers || []).forEach(clearTimeout);
		if (this._toast) this._toast.close();
	},

	later: function(fn, ms) {
		var self = this;
		if (this._disposed) return;
		var timer = setTimeout(function() {
			self._timers = self._timers.filter(function(t) { return t !== timer; });
			if (!self._disposed) fn();
		}, ms);
		this._timers.push(timer);
		return timer;
	},

	loading: function(part, pending, failed, notice) {
		var el = this.Q(part + '-progress');
		if (!el || this._disposed) return;
		el.classList.toggle('is-loading', !!pending && !failed);
		el.textContent = M.translate(notice || (failed ? '读取失败，稍后重试' : pending ? '正在更新…' : ''));
		el.title = el.textContent;
	},

	loadServingMeta: function() {
		if (this._disposed) return Promise.resolve();
		if (this._metaRequest) return this._metaRequest;
		var self = this;
		this._metaRequest = M.callCells().then(function(st) {
			if (self._disposed || (self._root && !self._root.isConnected) || document.hidden) return;
			st = st || {};
			self.servingMeta = M.mergeCell(self.servingMeta, st.cell) || {};
			if (st.cell && !st.cell.neigh_pending && !st.cell.error) self.neighborCell = st.cell;
			var signal = self.liveSignal || st.sig;
			if (signal && signal.partial && self.servingMeta.ts)
				signal = { ts: signal.ts, cfun: signal.cfun, reg: signal.reg, reg5g: signal.reg5g };
			self.paintServing(self.servingSnapshot(self.servingMeta, signal));
			self.loading('neighbor', !st.cell || !st.cell.ts || !!st.cell.neigh_pending,
				!!(st.cell && st.cell.error));
		}, function() { self.loading('neighbor', false, true); }).finally(function() {
			self._metaRequest = null;
		});
		return this._metaRequest;
	},

	loadServing: function() {
		if (this._disposed) return Promise.resolve();
		if (this._signalRequest) return this._signalRequest;
		var self = this;
		this.loading('serving', true);
		this._signalRequest = M.callSignal().then(function(live) {
			if (self._disposed || (self._root && !self._root.isConnected) || document.hidden) return;
			if (live && (live.busy || live.error === 'busy')) {
				self.loading('serving', true, false, 'QMI 通道繁忙，正在等待更新…'); return;
			}
			if (!live || live.error || !live.ts) {
				self.loading('serving', false, true);
				self.liveSignal = null;
				self.paintServing(null);
				var progress = self.Q('serving-progress');
				if (progress) progress.title = live && live.error ? M.translate(live.error) : M.translate('模组尚未返回有效的实时信号');
				return;
			}
			self.liveSignal = live;
			self.paintServing(self.servingSnapshot(self.servingMeta, live));
			self.loading('serving', false);
		}, function() { if (self._disposed) return; self.liveSignal = null; self.paintServing(null); self.loading('serving', false, true); }).finally(function() {
			self._signalRequest = null;
		});
		return this._signalRequest;
	},

	servingSnapshot: function(meta, signal) {
		if (signal && signal.ts && !signal.error) {
			if (meta && meta.error && Number(meta.ts) > Number(signal.ts)) return meta;
			var cell = Object.assign({}, meta && !meta.error ? meta : {}, signal);
			delete cell.error;
			return cell;
		}
		return meta;
	},

	paintServing: function(c) {
		var e = this.Q('srv'); if (!e || this._disposed) return;
		this.lastCell = c;
		if (!c || !c.ts || c.error) {
			this.Q('srv-rat').textContent = M.translate('暂无驻网数据');
			this.Q('srv-rsrp').textContent = '--';
			this.Q('srv-chips').innerHTML = '';
			e.innerHTML = '';
			return;
		}
		var nr5g = (c.nr5g && typeof c.nr5g === 'object') ? c.nr5g : {};
		var lteCarriers = (c.lte && Array.isArray(c.lte.carriers))
			? c.lte.carriers.filter(function(item) { return item && (item.band || item.earfcn != null); }) : [];
		/* 严格 3GPP 制式判定：禁孤立 rsrp 造 NR；5G-A 仅纯 SA；纯 LTE 绝不标 5G */
		var hasNr = !!(c.nr && (c.nr.band || c.nr.arfcn != null));
		var hasLte = !!(c.lte && (c.lte.band || c.lte.earfcn != null));
		var is5ga = !!(hasNr && !hasLte && (c['5ga'] || nr5g.is_5ga === true || nr5g.nr_ca === true || Number(nr5g.ca_count) >= 2));
		var ratTxt;
		if (c.sim_absent) {
			ratTxt = M.translate('未插卡');
		} else if (c.cfun === 0 && !hasNr && !hasLte) {
			ratTxt = M.translate('无线电已关');
		} else if (hasNr && hasLte) {
			ratTxt = '5G NSA';
		} else if (hasNr) {
			ratTxt = is5ga ? '5G-A' : '5G SA';
		} else if (hasLte) {
			var act = (c.operator && c.operator.act != null ? c.operator.act : (c.reg && c.reg.act));
			var hasLteCa = lteCarriers.length > 1 || !!(c.lte && c.lte.ca);
			if (act >= 2 && act <= 6) ratTxt = '3G';
			else if (act === 0 || act === 1) ratTxt = '2G';
			else ratTxt = hasLteCa ? '4G+' : '4G';
		} else {
			ratTxt = M.translate('未驻网');
		}
		var sig = c.sig || {}, label = M.qLabel(sig.rsrp, sig.rsrq, sig.sinr);
		var operName = M.carrierName(c.operator);
		if (operName === '--' && c.ident && c.ident.imsi) {
			var imsi = String(c.ident.imsi);
			operName = M.translate(M.PLMN_CN[imsi.substring(0, 5)] || M.PLMN_CN[imsi.substring(0, 6)] || imsi.substring(0, 5));
		}
		var ccPart = (is5ga && Number(nr5g.ca_count) >= 2) ? (' · ' + Number(nr5g.ca_count) + 'CC') : '';
		this.Q('srv-rat').textContent = ratTxt + ccPart + ' · ' + operName;
		this.Q('srv-rat').style.color = M.qCol(label);
		var rsrpEl = this.Q('srv-rsrp');
		rsrpEl.textContent = '--';
		if (sig.rsrp != null) { rsrpEl.innerHTML = sig.rsrp.toFixed(1) + '<small> dBm</small>'; rsrpEl.style.color = M.qCol(label); }
		this.Q('srv-chips').innerHTML =
			(sig.rsrq != null ? '<span class="mud-tag">RSRQ ' + sig.rsrq.toFixed(1) + '</span>' : '') +
			(sig.sinr != null ? '<span class="mud-tag">SINR ' + sig.sinr.toFixed(1) + '</span>' : '') +
			(nr5g.ca_summary ? '<span class="mud-tag">' + M.esc(nr5g.ca_summary) + '</span>' : '');
		var rows = [];
		var nrCarriers = Array.isArray(nr5g.carriers)
			? nr5g.carriers.filter(function(item) { return item && (item.band || item.arfcn != null); }) : [];
		if (nrCarriers.length > 0 && hasNr) {
			nrCarriers.forEach(function(item) {
				var segs = [(item.band_name || (item.band ? ('n' + item.band) : 'NR'))];
				if (item.bw_mhz != null) segs.push(item.bw_mhz + ' MHz');
				if (item.pci != null) segs.push('PCI ' + item.pci);
				if (item.arfcn != null) segs.push('ARFCN ' + item.arfcn);
				rows.push(['NR ' + (item.role || '载波'), segs.join(' · ')]);
			});
		} else if (hasNr) {
			rows.push(['NR 服务小区', (c.nr.band ? ('n' + c.nr.band) : 'NR') +
				(c.nr.pci != null ? ' · PCI ' + c.nr.pci : '') +
				(c.nr.arfcn != null ? ' · ARFCN ' + c.nr.arfcn : '') +
				(c.nr.bw_mhz ? ' · ' + c.nr.bw_mhz + ' MHz' : '')]);
		}
		if (lteCarriers.length > 1) {
			lteCarriers.forEach(function(item) {
				var role = item.role || 'LTE';
				var segs = [(item.band ? ('B' + item.band) : 'LTE')];
				if (item.bw_mhz != null) segs.push(item.bw_mhz + ' MHz');
				if (item.pci != null) segs.push('PCI ' + item.pci);
				if (item.earfcn != null) segs.push('EARFCN ' + item.earfcn);
				rows.push([(hasNr && role === 'PCC' ? 'LTE 锚点' : ('LTE ' + role)), segs.join(' · ')]);
			});
		} else if (hasLte) {
			rows.push([hasNr ? 'LTE 锚点' : 'LTE 服务小区', (c.lte.band ? ('B' + c.lte.band) : 'LTE') +
				(c.lte.pci != null ? ' · PCI ' + c.lte.pci : '') +
				(c.lte.earfcn != null ? ' · EARFCN ' + c.lte.earfcn : '') +
				(c.lte.ca ? ' · ' + c.lte.ca : '')]);
		}
		e.innerHTML = rows.map(function(x) {
			return '<div class="mud-srvline"><span class="k">' + M.esc(M.translate(x[0])) + '</span><span class="v">' + M.esc(x[1]) + '</span></div>';
		}).join('');
		var nb = this.Q('neigh');
		if (nb) nb.innerHTML = M.neighborRows(this.neighborCell || c, (this.lastLock || {}).cells || []);
	},

	readback: function(operation, btn) {
		var self = this;
		return M.waitLockJob(operation, function() { return !self._disposed; }).finally(function() {
			self._applying = false;
			M.busy(btn, false);
		}).then(function() {
			if (self._disposed) return;
			self.note(operation.kind === 'auto_apply' ? '开机自动应用设置已保存' :
				operation.kind === 'reset' ? '当前 SIM 的全部锁定已清除' :
				(operation.kind === 'lte' || operation.kind === 'nr') ? '频段设置已通过 QMI 应用' : '已应用并核对模组状态', 'success');
			return self.refresh();
		}).catch(function(error) {
			if (self._disposed) return;
			self.note('失败：' + (error.message || error), 'error');
			return self.refresh();
		});
	},

	refresh: function() {
		if (this._disposed) return;
		var self = this;
		return L.resolveDefault(M.callLockGet()).then(function(l) {
			if (self._disposed) return;
			l = l || {};
			if (!l.mode && !l.error && (self._retry = (self._retry || 0) + 1) <= 3)
				return self.later(function() { self.refresh(); }, 1800);
			self._retry = 0;
			self.loading('lock', false, !l.mode || !!l.error);
			self.lastLock = l;
			self.paint();
		});
	},

	paintVoiceSwitches: function(l) {
		var self = this;
		if (l && l.ims_managed) {
			var imsText = l.ims_state === 'registered'
				? '已注册（原厂 Android 协议栈托管）'
				: l.ims_state === 'registering'
					? '注册中（原厂 Android 协议栈托管）'
					: '待机（原厂 Android 协议栈托管）';
			['volte', 'vonr'].forEach(function(kind) {
				var status = self.Q('lock-' + kind + '-state');
				if (status) status.textContent = M.translate(imsText);
				if (self._root) self._root.querySelectorAll('[data-voice="' + kind + '"]').forEach(function(btn) {
					btn.style.display = 'none';
				});
			});
			return;
		}
		['volte', 'vonr'].forEach(function(kind) {
			var state = l[kind] || {}, known = typeof state.enabled === 'boolean';
			var text = M.translate(known ? (state.enabled ? '已开启' : '已关闭') : '由原厂 Android / HyperOS 托管');
			var status = self.Q('lock-' + kind + '-state');
			if (status) status.textContent = text;
			var box = self._root;
			if (box) box.querySelectorAll('[data-voice="' + kind + '"]').forEach(function(btn) {
				btn.style.display = known ? '' : 'none';
				btn.className = 'mud-btn mud-voice-switch' + (known && state.enabled ? ' on' : '');
				btn.setAttribute('aria-checked', String(known && state.enabled));
				btn.setAttribute('aria-label', kind === 'volte' ? 'VoLTE' : 'VoNR');
				btn.disabled = !!self._applying || !known;
			});
		});
	},

	paint: function() {
		var l = this.lastLock || {};
		var self = this;
		this.paintVoiceSwitches(l);
		var setR = function(id, txt) { var e = self.Q(id); if (e) e.textContent = (txt == null || txt === '') ? '--' : txt; };
		if (l.error) { setR('lock-nrline', l.error); setR('lock-lteline', ''); return; }
		var cur = this.Q('lock-modes');
		if (cur) Array.prototype.forEach.call(cur.querySelectorAll('.mud-btn'), function(b) {
			b.classList.toggle('on', b.getAttribute('data-mode') === (l.mode && l.mode.label));
		});
		var eb = this.Q('lock-endc');
		if (eb) {
			var endcOn = l.endc === '1';
			eb.className = 'mud-btn' + (endcOn ? ' on' : '');
			eb.textContent = endcOn ? 'EN-DC ✓' : 'EN-DC';
		}
		var ab = this.Q('lock-auto-apply'), autoApply = l.auto_apply !== 0;
		if (ab) { ab.className = 'mud-btn' + (autoApply ? ' on' : ''); ab.textContent = M.translate(autoApply ? '开机自动应用 ✓' : '开机自动应用'); }

		/* 已锁定小区表：实时展示 QMI 读出的 NR / LTE 锁定小区与一键解锁 */
		var lc = self.Q('lockedcells');
		if (lc) {
			var cells = Array.isArray(l.cells) ? l.cells : [];
			lc.innerHTML = cells.length
				? '<div class="mud-note" style="margin:0 0 6px;color:var(--brand,var(--primary,#2f7bf6));font-weight:600">' + M.esc(M.translate('当前已锁定小区（QMI 实测生效中）')) + '</div>' +
					'<table class="mud-table" style="margin-bottom:8px"><thead><tr><th>' + M.esc(M.translate('制式/频段')) + '</th><th>' + M.esc(M.translate('频点')) + '</th><th>PCI</th><th></th></tr></thead><tbody>' +
					cells.map(function(k) {
						var parts = String(k).split(':'), rat = parts[0], fp = (parts[1] || '').split(',');
						var btag = fp[3] ? fp[3] : inferBand(rat, fp[0]);
						var ratLabel = (rat === 'nr' ? '5G NR' : '4G LTE') + (btag ? ' · ' + btag : '');
						return '<tr><td>' + M.esc(ratLabel) + '</td><td>' + M.esc(fp[0] || '?') + '</td>' +
							'<td>' + M.esc((fp[1] === 'any' || fp[1] === '') ? M.translate('仅锁频点') : (fp[1] || '?')) + '</td>' +
							'<td><button type="button" class="mud-lockbtn on" data-unlock="' + M.esc(rat) + '">' + M.esc(M.translate('解锁')) + ' ' + (rat === 'nr' ? 'NR' : 'LTE') + '</button></td></tr>';
					}).join('') + '</tbody></table>'
				: '';
		}
		var nb2 = self.Q('neigh');
		if (nb2 && self.lastCell) nb2.innerHTML = M.neighborRows(self.neighborCell || self.lastCell, l.cells || []);

		var caps = l.caps || {};
		['nr', 'lte'].forEach(function(rat) {
			var rawCaps = (l.write_caps || caps)[rat] || '';
			var capList = /^[1-9][0-9]*(,[1-9][0-9]*)*$/.test(rawCaps) ? rawCaps.split(',').map(Number) : [];
			self.Q('lock-' + rat + '-apply').disabled = !capList.length;
			if (!capList.length) {
				self.lockCand[rat] = []; self.lockSel[rat] = {};
				self.Q('lock-' + rat).textContent = M.translate('等待模组能力数据');
				setR('lock-' + rat + 'line', '--'); return;
			}
			capList.sort(function(a, b) { return a - b; });
			self.lockCand[rat] = capList;
			var box = self.Q('lock-' + rat);
			if (box) self.chipRow(box, rat, capList);
			var locked = (l[rat] && l[rat].locked) || '';
			var arr = locked ? locked.split(',').map(Number) : [];
			var isAuto = arr.length === 0 || self.lockCand[rat].every(function(b) { return arr.indexOf(b) >= 0; });
			setR('lock-' + rat + 'line', M.translate(isAuto
				? '自动（支持 ' + self.lockCand[rat].length + ' 个）'
				: '已锁 ' + arr.length + ' 个：' + (rat === 'nr' ? 'n' : 'B') + arr.join(' ' + (rat === 'nr' ? 'n' : 'B'))));
			if (box) Array.prototype.forEach.call(box.children, function(ch) {
				var b = ch.getAttribute('data-b');
				var on = !isAuto && arr.indexOf(Number(b)) >= 0;
				self.lockSel[rat][b] = on;
				ch.className = on ? 'mud-chip on' : 'mud-chip';
			});
		});
	}
});
