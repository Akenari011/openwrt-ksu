'use strict';
'require view';
'require mu300.refresh as R';
'require mu300.common as M';
'require mu300.auto-mode as AutoMode';
'require mu300.roaming as Roaming';

/* 网络锁定（bixi / 高通 X80 QMI NAS 适配版）：
 * 模式 / 频段 / EN-DC 经 ubus mu300dash lock_set -> 宿主机 bixi-owrt-bridge QMI NAS；
 * VoLTE / VoNR 由宿主机 dmail IMS 守护进程自动托管并实时展示 IMS 注册态。 */

var MODES = [ [ 'auto', '自动' ], [ '4g', '仅 4G' ], [ 'sa', '5G SA' ], [ 'nsa', '5G NSA' ] ];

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
  <div class="mud-ctl" id="mud-lock-modes" style="grid-template-columns:repeat(4,1fr);max-width:520px"></div>
  <div id="mud-auto-mode" hidden></div>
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
  <div class="mud-note">宿主机 dmail 守护进程通过 QMI IMSA / DCM 原生托管高清语音与 5G SA VoNR 注册。</div>
  ${['volte','vonr'].map(function(kind) {
    var name = {volte:'VoLTE',vonr:'VoNR'}[kind];
    return '<div class="mud-r mud-voice-row"><span class="mud-k">'+name+'</span>'+
      '<span class="mud-v" id="mud-lock-'+kind+'-state">--</span>'+
      '<button type="button" class="mud-btn mud-voice-switch" data-voice="'+kind+'" role="switch" aria-label="'+name+'" aria-checked="false" disabled>'+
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
  <h3 class="mud-lock-heading"><span class="mud-heading-label">邻区监测</span><span class="mud-progress mud-lock-progress" id="mud-neighbor-progress" role="status"></span></h3>
  <div id="mud-lockedcells"></div>
  <div class="mud-scroll">
  <table class="mud-table"><thead><tr><th>制式/频段</th><th>PCI</th><th>频点</th><th>RSRP</th><th>RSRQ</th><th>SINR</th><th></th></tr></thead>
  <tbody id="mud-neigh"><tr><td colspan="7" style="color:var(--text-muted,var(--text-light,#777))">--</td></tr></tbody></table>
  </div>
  <div class="mud-note">应用模式或频段通过高通 QMI NAS 下发，蜂窝可能短暂重选驻网。频段全不选再点应用 = 恢复全部硬件支持频段。</div>
</div>

<div class="mud-sec">
  <h3>清除全部蜂窝锁定</h3>
  <div class="mud-note">按当前查看 SIM 恢复自动网络模式与全部硬件支持频段，并开启 EN-DC；只清除当前卡的已保存锁定。</div>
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
			return M.confirmBox(opts.title || ('应用「' + what + '」？'),
				opts.message || (opts.noSfun ? '' : '将通过 QMI NAS 更新射频策略，蜂窝连接可能短暂重选。'),
				{ danger: !opts.noSfun, okText: opts.okText || '应用' })
				.then(function(go) {
			if (self._disposed || !go || !root.isConnected) return;
			if (M.selectedSlot() !== slot) { self.note('查看卡槽已改变，请重新确认操作', 'info'); return; }
			applyNow(kind, val, what, opts); });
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
					M.busy(btn, false); self.paintAutoMode();
					self.note('失败：' + (r.error || '未知错误'), 'error');
					self.refresh();
					return;
				}
				self.note('正在确认设置结果…', 'busy');
				return self.readback(r, btn);
			}, function(error) { self._applying = false; M.busy(btn, false); self.paintAutoMode(); self.note(error && error.message || '调用失败', 'error'); });
		};

		this.autoMode = AutoMode.attach(this.Q('auto-mode'), function(btn, prepare) {
			apply('mode', 'auto', M.translate('自动模式兼容性'), {btn:btn, prepare:prepare});
		});

		this.Q('lock-modes').innerHTML = MODES.map(function(m) {
			return '<button class="mud-btn" data-mode="' + m[0] + '">' + M.esc(M.translate(m[1])) + '</button>';
		}).join('');
		root.querySelectorAll('#mud-lock-modes .mud-btn').forEach(function(b) {
			b.onclick = function() {
				var m = b.getAttribute('data-mode');
				if (m === (self.lastLock && self.lastLock.mode && self.lastLock.mode.label)) return;
				var btn = b;
				apply('mode', m, '网络模式：' + b.textContent, { btn: btn, optimistic: function() {
					Array.prototype.forEach.call(self.Q('lock-modes').querySelectorAll('.mud-btn'), function(x) {
						x.className = x === btn ? 'mud-btn on' : 'mud-btn';
					});
				} });
			};
		});
		this.Q('lock-endc').onclick = function() {
			var on = self.lastLock && self.lastLock.endc === '1';
			var btn = this;
			apply('endc', on ? 'off' : 'on', on ? '关闭 EN-DC（NSA 锚点）' : '开启 EN-DC（NSA 锚点）',
				{ btn: btn, noSfun: true, optimistic: function() {
					btn.className = 'mud-btn' + (on ? '' : ' on');
					btn.textContent = on ? 'EN-DC' : 'EN-DC ✓';
				} });
		};
		this.Q('lock-auto-apply').onclick = function() {
			var on = !self.lastLock || self.lastLock.auto_apply !== 0;
			var btn = this;
			apply('auto_apply', on ? 'off' : 'on', on ? '关闭开机自动应用' : '开启开机自动应用',
				{ btn: btn, noSfun: true, optimistic: function() {
					btn.className = 'mud-btn' + (on ? '' : ' on');
					btn.textContent = on ? '开机自动应用' : '开机自动应用 ✓';
				} });
		};
		root.querySelectorAll('[data-voice]').forEach(function(btn) {
			btn.onclick = function() {
				var kind = btn.dataset.voice, state = (self.lastLock || {})[kind];
				if (self._applying || btn.disabled || !state || typeof state.enabled !== 'boolean') return;
				var val = state.enabled ? 'off' : 'on';
				var name = {volte:'VoLTE',vonr:'VoNR'}[kind];
				apply(kind, val, M.translate(val === 'on' ? '开启' : '关闭')+' '+name,
					{btn:btn,noSfun:true});
			};
		});
		this.Q('lock-refresh').onclick = function() {
			if (self.autoMode) self.autoMode.reload();
			var btn = this;
			M.busy(btn, true);
			self.note('正在直读调制解调器（QMI）…', 'busy');
			L.resolveDefault(M.callLockFresh('1')).then(function(l) {
			if (self._disposed) return;
				M.busy(btn, false); self.paintAutoMode();
				self.lastLock = l || {};
				self.paint();
				self.note('已刷新', 'success');
				var nb = self.Q('neigh');
				if (nb && self.lastCell) nb.innerHTML = M.neighborRows(self.neighborCell || self.lastCell, self.lastLock.cells || []);
			}, function() { M.busy(btn, false); self.paintAutoMode(); self.note('刷新失败', 'error'); });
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
		[ 'nr', 'lte' ].forEach(function(rat) {
			self.Q('lock-' + rat + '-apply').disabled = true;
			self.Q('lock-' + rat).textContent = M.translate('等待模组能力数据');
		});
		[ 'nr', 'lte' ].forEach(function(rat) {
			self.Q('lock-' + rat).addEventListener('click', function(ev) {
				var ch = ev.target;
				if (!ch.getAttribute || !ch.getAttribute('data-b')) return;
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
			if (!sel.length) return apply('nr', '', 'NR 频段：恢复自动', { btn: this });
			apply('nr', sel.join(','), 'NR 频段锁定：n' + sel.join(' n'), { btn: this });
		};
		this.Q('lock-lte-apply').onclick = function() {
			var sel = selBands('lte');
			if (!sel.length) return apply('lte', '', 'LTE 频段：恢复自动', { btn: this });
			apply('lte', sel.join(','), 'LTE 频段锁定：B' + sel.join(' B'), { btn: this });
		};

		this.Q('lock-reset').onclick = function() {
			apply('reset', 'auto', '清除当前 SIM 全部锁定', {
				btn: this, okText: '确认清除',
				title: M.translate('清除 SIM %s 的全部锁定？').replace('%s', Number(M.selectedSlot()) + 1),
				message: '恢复自动网络模式和全部支持频段并开启 EN-DC，仅清除当前卡的已保存锁定项。'
			});
		};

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
			self.loading('neighbor', !st.cell || !!st.cell.neigh_pending || !!st.refreshing,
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
		var ratTxt = (c.nr && c.nr.band) ? ((c.lte && c.lte.band) ? (c['5ga'] ? '5G-A NSA' : '5G NSA') : (c['5ga'] ? '5G-A SA' : '5G SA')) : 'LTE';
		var sig = c.sig || {}, label = M.qLabel(sig.rsrp, sig.rsrq, sig.sinr);
		var operName = M.carrierName(c.operator);
		if (operName === '--' && c.ident && c.ident.imsi)
			operName = M.translate(M.PLMN_CN[c.ident.imsi.substring(0, 5)] || c.ident.imsi.substring(0, 5));
		this.Q('srv-rat').textContent = ratTxt + ' · ' + operName;
		this.Q('srv-rat').style.color = M.qCol(label);
		var rsrpEl = this.Q('srv-rsrp');
		rsrpEl.textContent = '--';
		if (sig.rsrp != null) { rsrpEl.innerHTML = sig.rsrp.toFixed(1) + '<small> dBm</small>'; rsrpEl.style.color = M.qCol(label); }
		this.Q('srv-chips').innerHTML =
			(sig.rsrq != null ? '<span class="mud-tag">RSRQ ' + sig.rsrq.toFixed(1) + '</span>' : '') +
			(sig.sinr != null ? '<span class="mud-tag">SINR ' + sig.sinr.toFixed(1) + '</span>' : '');
		var rows = [];
		if (c.nr && c.nr.band) rows.push([ 'NR 服务小区', 'n' + c.nr.band + ' · PCI ' + c.nr.pci + ' · ARFCN ' + c.nr.arfcn + (c.nr.bw_mhz ? ' · ' + c.nr.bw_mhz + ' MHz' : '') ]);
		if (c.lte && c.lte.band) rows.push([ 'LTE 锚点', 'B' + c.lte.band + ' · PCI ' + c.lte.pci + ' · EARFCN ' + c.lte.earfcn ]);
		e.innerHTML = rows.map(function(x) {
			return '<div class="mud-srvline"><span class="k">' + M.esc(M.translate(x[0])) + '</span><span class="v">' + M.esc(x[1]) + '</span></div>';
		}).join('');
		var nb = this.Q('neigh');
		if (nb) nb.innerHTML = M.neighborRows(this.neighborCell || c, []);
		/* Hide per-row cell lock buttons since QMI NAS cell locking is not supported on X80 */
		if (nb) Array.prototype.forEach.call(nb.querySelectorAll('[data-lock]'), function(btn) { btn.style.display = 'none'; });
	},

	readback: function(operation, btn) {
		var self = this;
		return M.waitLockJob(operation, function() { return !self._disposed; }).finally(function() {
			self._applying = false;
			M.busy(btn, false); self.paintAutoMode();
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
				? '已注册（宿主机 dmail 自动托管）'
				: l.ims_state === 'registering'
					? '注册中（宿主机 dmail 自动托管）'
					: '待机（宿主机 dmail 自动托管）';
			['volte', 'vonr'].forEach(function(kind) {
				var status = self.Q('lock-' + kind + '-state');
				if (status) status.textContent = M.translate(imsText);
				if (self._root) self._root.querySelectorAll('[data-voice="' + kind + '"]').forEach(function(btn) {
					btn.style.display = 'none';
				});
			});
			return;
		}
		['volte','vonr'].forEach(function(kind) {
			var state = l[kind] || {}, known = typeof state.enabled === 'boolean';
			var text = M.translate(known ? (state.enabled ? '已开启' : '已关闭') : '由宿主机 dmail 自动托管');
			var status = self.Q('lock-'+kind+'-state');
			if (status) status.textContent = text;
			var box = self._root;
			if (box) box.querySelectorAll('[data-voice="'+kind+'"]').forEach(function(btn) {
				btn.style.display = known ? '' : 'none';
				btn.className = 'mud-btn mud-voice-switch'+(known && state.enabled ? ' on' : '');
				btn.setAttribute('aria-checked', String(known && state.enabled));
				btn.setAttribute('aria-label', kind === 'volte' ? 'VoLTE' : 'VoNR');
				btn.disabled = !!self._applying || !known;
			});
		});
	},

	paintAutoMode: function() {
		if (this.autoMode) this.autoMode.update((this.lastLock || {}).mode, !!this._applying);
	},

	paint: function() {
		this.paintAutoMode();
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
		if (eb) { eb.className = 'mud-btn' + (l.endc === '1' ? ' on' : ''); eb.textContent = 'EN-DC'; }
		var ab = this.Q('lock-auto-apply'), autoApply = l.auto_apply !== 0;
		if (ab) { ab.className = 'mud-btn' + (autoApply ? ' on' : ''); ab.textContent = M.translate(autoApply ? '开机自动应用 ✓' : '开机自动应用'); }

		var caps = l.caps || {};
		[ 'nr', 'lte' ].forEach(function(rat) {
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
