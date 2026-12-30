'use strict';
'require view';
'require mu300.common as M';
'require mu300.network-performance as NetworkPerformance';
'require mu300.nfc as NFC';

/* Xiaomi MIX Flip 2 (bixi) 设备管理页：
 * 仅挂载高通 SM8750 宿主机桥接真实支持的硬件能力：
 *   1. Type-C USB 主从数据角色切换（OTG 主机 / 设备模式）与协商链路速率
 *   2. 5G-A 多核转发加速（Oryon IRQ/RPS、mihomo 大核亲和、nft flowtable）与 TCP 拥塞控制（BBR / CUBIC）
 *   3. NXP SN220 NFC 控制器开关
 * 已剔除展锐随身 Wi-Fi 专属且在容器中失效/重复的「实体按键」「旧 Wi-Fi 休眠（已迁至无线热点页）」「展锐 USB 共享协议 / 容器 LAN 网桥」。 */

return view.extend({
	load: function() { return L.resolveDefault(M.callUsbGet(), {}); },
	render: function(state) {
		this._disposed = false; this._timers = new Set(); this._busy = null; this._confirming = false; this._epoch = 0; this._edits = 0;
		M.injectCss();
		M.localizeMenu();
		var root = document.createElement('div');
		root.className = 'mud';
		root.innerHTML = `
<style>
.mud-device-field{display:flex;flex-direction:column;gap:7px;margin:12px 0}
.mud-device-field label{font-size:.8rem;color:var(--text-muted,var(--text-light,#777))}
.mud-device-field select{width:100%;min-width:0;box-sizing:border-box;min-height:38px;border:1px solid var(--hairline,var(--border,#ccc));border-radius:var(--radius-base,.5rem);padding:6px 10px;background:var(--surface,var(--background,#fff));color:var(--text,#222)}
.mud-device-state{margin-top:10px;overflow-wrap:anywhere;color:var(--warning,#b76d00)}
.mud-device-toggle{display:flex;align-items:center;gap:9px;font-size:.82rem;line-height:1.45;cursor:pointer}
.mud-device-toggle input{accent-color:var(--brand,var(--primary,#2f7bf6))}
.mud-device-actions{display:flex;gap:8px;flex-wrap:wrap;margin-top:14px}
.mud-device-head{display:flex;align-items:center;justify-content:space-between;gap:10px}
.mud-device-head h3{margin:0;font-size:.85rem}
</style>
<div class="mud-note mud-device-state" id="mud-usb-state-error" role="status"></div>
<section class="mud-card">
  <div class="mud-device-head"><h3>Type-C USB 数据角色</h3><button class="mud-btn" id="mud-usb-refresh">刷新</button></div>
  <div class="mud-r"><span class="mud-k">当前角色</span><span class="mud-v" id="mud-usb-role-now">--</span></div>
  <div class="mud-r"><span class="mud-k">USB 链路速率</span><span class="mud-v" id="mud-usb-link-speed">--</span></div>
  <div class="mud-device-field"><label for="mud-usb-role">切换 USB 数据角色</label>
   <select id="mud-usb-role"><option value="auto" hidden>自动（跟随 Type-C）</option><option value="device">设备模式（连接电脑 / USB 网络）</option><option value="host">主机模式（OTG 外设 / 扩展坞）</option></select></div>
  <div class="mud-device-actions"><button class="mud-btn" id="mud-usb-role-apply">应用角色</button></div>
  <div class="mud-note" id="mud-usb-role-note">切换 Type-C 数据角色（宿主机 /sys/class/usb_role）。切换为主机模式用于连接 OTG 外设，当前与电脑之间的 USB 网络连接会断开；手机充电仍由 Type-C PD 协议正常协商。</div>
</section>`;
		M.localize(root);
		this.root = root;
		this.state = state || {};
		this.wire();
		this.paint();
		this._networkPerformance = NetworkPerformance.mount(root);
		this._nfc = NFC.mount(root);
		return root;
	},
	q: function(id) { return this.root.querySelector('#mud-usb-' + id); },
	unload: function() {
		if (this._networkPerformance) this._networkPerformance.dispose();
		if (this._nfc) this._nfc.dispose();
		this._disposed = true; this._epoch++;
		this._timers.forEach(clearTimeout); this._timers.clear();
		if (this._toast) this._toast.close();
	},
	later: function(fn, ms) {
		var self = this, timer = setTimeout(function() { self._timers.delete(timer); if (!self._disposed) fn(); }, ms);
		this._timers.add(timer); return timer;
	},
	request: function(fn, ms) {
		var self = this;
		return new Promise(function(resolve, reject) {
			var timer = self.later(function() { reject(new Error('timeout')); }, ms || 5000);
			Promise.resolve().then(fn).then(resolve, reject).finally(function() { clearTimeout(timer); self._timers.delete(timer); });
		});
	},
	paint: function(fill) {
		var s = this.state || {};
		var forced = !!s.force_role_supported;
		this.q('role').querySelector('option[value="auto"]').hidden = !forced;
		this.q('state-error').textContent = M.translate(!s.ok ? 'USB 状态读取失败，请刷新重试' : s.role_error ? 'USB 角色后台切换失败，请重试' : s.role_pending ? '切换请求已接收，USB 连接可能短暂中断。' : '');
		this.q('role-now').textContent = s.role === 'host' ? M.translate('主机模式（OTG）') : s.role === 'device' ? M.translate('设备模式') : M.translate('未连接 / 自动');
		var link = s.usb_link || {}, rates = [];
		(link.links || []).forEach(function(l) {
			var n = Number(l.mbps), label = isFinite(n) && n > 0 ? (n >= 1000 ? n / 1000 + ' Gbit/s' : n + ' Mbit/s') : l.speed === 'super-speed-plus' ? 'SuperSpeedPlus' : '';
			if (label && rates.indexOf(label) < 0) rates.push(label);
		});
		this.q('link-speed').textContent = link.state === 'connected' && rates.length ? rates.join(' · ') : M.translate(link.state === 'disconnected' ? '链路未连接' : '未能确认');
		this.q('role').querySelector('option[value="host"]').disabled = s.host_supported === 0;
		if (fill !== false) {
			this.q('role').value = forced ? (s.role_override || 'auto') : (s.role === 'host' ? 'host' : 'device');
		}
		this.updateDisabled();
	},
	updateDisabled: function() {
		var busy = !!this._busy || !this.state.ok;
		this.q('role').disabled = this.q('role-apply').disabled = busy || this.state.host_supported === 0;
		this.q('refresh').disabled = !!this._busy;
	},
	wire: function() {
		var self = this;
		this.root.addEventListener('change', function() { self._edits++; });
		this.q('role').addEventListener('change', function() { self.updateDisabled(); });
		this.q('role-apply').addEventListener('click', function() {
			var role = self.q('role').value;
			var warning = role === 'host'
				? '切换为主机模式（OTG）会断开当前与电脑的 USB 数据/网络连接；充电仍正常维持。'
				: '切回设备模式后，与电脑的 USB 数据/网络连接将重新枚举。';
			self.confirm('确认切换 USB 数据角色？', warning, { danger: role === 'host', okText: '应用' }, function() {
				return self.perform('role', self.q('role-apply'), function() { return M.callUsbSet('role', role, '', '0'); }, function(r, msg) {
					if (!r || r.ok !== 1) { msg.update(r && r.ok === 0 ? '切换失败：' + (r.error || '未知错误') : '管理连接已中断；请重新连接后确认 USB 角色。', r && r.ok === 0 ? 'error' : 'info'); return; }
					if (r.pending) return self.watchRole(role, msg, Date.now() + 8000);
					msg.update('USB 角色已应用', 'success');
				});
			});
		});
		this.q('refresh').addEventListener('click', function() { self.reloadState(false); });
	},
	confirm: function(title, text, opts, apply) {
		if (this._disposed || this._busy || this._confirming) return;
		var self = this;
		this._confirming = true;
		return M.confirmBox(title, text, opts).then(function(yes) {
			if (yes && !self._disposed) return apply();
		}).finally(function() { self._confirming = false; });
	},
	perform: function(kind, btn, invoke, result) {
		var self = this;
		if (this._disposed || this._busy) return Promise.resolve();
		this._busy = kind; this._epoch++; this.updateDisabled(); M.busy(btn, true);
		if (this._toast) this._toast.close();
		var msg = this._toast = M.toast('正在切换 USB 角色…', {type:'busy',timeout:0});
		return this.request(invoke, 6000).then(function(r) {
			if (!self._disposed) return result(r, msg);
		}, function() {
			if (!self._disposed) msg.update('管理连接已中断；请重新连接后确认 USB 角色。', 'info');
		}).finally(function() {
			self._busy = null; M.busy(btn, false);
			if (!self._disposed) { self.updateDisabled(); self.later(function() { msg.close(); }, 5000); self.reloadState(); }
		});
	},
	reloadState: function(fill) {
		if (this._disposed || this._busy) return Promise.resolve();
		var self = this, epoch = this._epoch, edits = this._edits;
		if (this._stateReq && this._stateReq.epoch === epoch) return this._stateReq.promise;
		var req = this._stateReq = {epoch:epoch};
		req.promise = this.request(function() { return M.callUsbGet(); }).then(function(s) {
			if (self._disposed || self._epoch !== epoch) return;
			if (!s || !s.ok) throw new Error('unavailable');
			self.state = s; self.paint(fill !== false && edits === self._edits);
		}).catch(function() {
			if (!self._disposed && self._epoch === epoch) self.q('state-error').textContent = M.translate('USB 状态读取失败，请刷新重试');
		}).finally(function() { if (self._stateReq === req) self._stateReq = null; });
		return req.promise;
	},
	watchRole: function(role, msg, deadline) {
		var self = this;
		if (this._disposed) return Promise.resolve();
		if (Date.now() >= deadline) { msg.update('切换指令已下发；若当前未插 Type-C 线缆，将在下次接入设备时生效。', 'info'); return Promise.resolve(); }
		return this.request(function() { return M.callUsbGet(); }, Math.min(1500, deadline - Date.now())).catch(function() { return null; }).then(function(s) {
			if (self._disposed) return;
			if (!s || !s.ok) { msg.update('暂时无法确认角色；请重新连接后刷新页面。', 'info'); return; }
			if (s && s.ok && (role === 'auto' ? s.role_override === 'auto' : s.role === role && (!s.force_role_supported || s.role_override === role))) { self.state = s; self.paint(); msg.update('USB 角色已应用', 'success'); return; }
			if (s && s.role_target === role && s.role_error) { self.state = s; self.paint(); msg.update('USB 角色后台切换失败，请重试', 'error'); return; }
			return new Promise(function(resolve) { self.later(resolve, Math.min(700, Math.max(0, deadline - Date.now()))); }).then(function() { return self.watchRole(role, msg, deadline); });
		});
	}
});
