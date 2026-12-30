'use strict';
'require view';
'require rpc';
'require poll';
'require mu300.common as M';
'require mu300.sim-radio as SimRadio';
'require mu300.sim-pin as SimPin';

var get = rpc.declare({ object: 'mu300dash', method: 'data_sim_get', nobatch: true, expect: { '': {} } });
var getV50 = rpc.declare({ object: 'mu300dash', method: 'v50_sim_get', nobatch: true, expect: { '': {} } });
var start = rpc.declare({ object: 'mu300dash', method: 'data_sim_set', params: ['target'], nobatch: true, expect: { '': {} } });
var status = rpc.declare({ object: 'mu300dash', method: 'data_sim_status', params: ['id'], nobatch: true, expect: { '': {} } });
var errors = {
	dual_sim_unavailable: '当前配置不支持双卡切换', invalid_sim: 'SIM 卡槽无效', modem_busy: '另一项模组操作正在执行',
	sim_read_failed: '无法核验当前上网卡', sim_not_ready: '目标 SIM 尚未就绪', data_disconnect_failed: '旧数据连接未停止，已取消切换',
	sim_switch_failed_restored: '切换失败，已恢复原上网卡', sim_rollback_failed: '切换失败且恢复不完整，请检查 SIM 和信号',
	storage_failed: '设置保存失败', dual_boot_required: '双卡状态尚未就绪，请稍候自动刷新'
};
errors['Enable the target SIM radio before switching'] = '请先开启目标 SIM 的射频，再切换上网卡';
function message(s) { return M.translate(errors[s] || s); }
function el(tag, text, cls) { var n = document.createElement(tag); if (text != null) n.textContent = text; if (cls) n.className = cls; return n; }
function card(n) { return n === 0 || n === 1 ? 'SIM ' + (n + 1) : M.translate('未连接'); }
var CSS = `
.mud-sim-page .mud-sim-panel{padding:20px;min-width:0}
.mud-sim-page .mud-sim-panel h3{margin:0 0 10px;padding:0;border:0;font-size:1rem;font-weight:600;color:var(--text,#222)}
.mud-sim-page .mud-sim-intro{margin:0 0 16px;line-height:1.65}
.mud-sim-page .mud-data-sim{display:grid;gap:10px;margin:0;padding:14px;border:1px solid var(--hairline,var(--border-color,#ddd));border-radius:10px;min-width:0}
.mud-sim-page .mud-data-sim + .mud-data-sim{margin-top:16px}
.mud-sim-page .mud-data-sim-controls{display:flex;align-items:center;flex-wrap:wrap;gap:8px 12px}
.mud-sim-page .mud-data-sim-controls label{flex:1;min-width:110px;font-weight:600;margin:0;color:var(--text,#222)}
.mud-sim-page .mud-data-sim-controls input[type="checkbox"]{width:18px;height:18px;min-height:0;margin:0;flex:none;accent-color:var(--brand,var(--primary,#2f7bf6))}
.mud-sim-page .mud-data-sim-controls select{width:auto;min-width:100px;max-width:100%;margin:0}
.mud-sim-page .mud-data-sim-controls .mud-btn{margin:0;max-width:100%;white-space:normal}
.mud-sim-page .mud-sim-status{display:flex;flex-wrap:wrap;gap:6px 18px;padding:10px 0 0;border-top:1px solid var(--hairline,var(--border-color,#ddd));font-size:.8rem;line-height:1.6;color:var(--text-muted,#777)}
.mud-sim-page .mud-sim-status span{min-width:0;overflow-wrap:anywhere}
.mud-sim-page .mud-note{line-height:1.65;overflow-wrap:anywhere}
.mud-sim-page .mud-data-sim .mud-note{margin:0}
@media(max-width:480px){.mud-sim-page .mud-sim-panel{padding:16px}.mud-sim-page .mud-data-sim{padding:12px}.mud-sim-page .mud-data-sim-controls label{flex-basis:100%}.mud-sim-page .mud-data-sim-controls select{flex:1;min-width:0}.mud-sim-page .mud-data-sim-controls .mud-btn{flex:1}.mud-sim-page .mud-sim-status{flex-direction:column;gap:3px}}
`;
return view.extend({
	load: function() { return Promise.all([M.callSimGet().catch(function() { return { slots: 2 }; }), get().catch(function() { return {}; }), getV50().catch(function() { return {}; })]); },
	render: function(data) {
		M.injectCss(); M.localizeMenu();
		var self = this, root = this.root = el('div', null, 'mud mud-sim-page');
		root.append(el('style', CSS));
		var panel = el('section', null, 'mud-card mud-sim-panel'); root.append(panel);
		function showError(error, slot, label) {
			if (!root.isConnected) return Promise.resolve();
			if (error !== 'sim_not_ready') { M.toast(message(error), { type: 'error' }); return Promise.resolve(); }
			return SimPin.explain(slot, label).then(function(detail) {
				if (root.isConnected) M.toast(detail || M.translate('目标 SIM 尚未就绪；请查看下方解锁状态，并检查 SIM 卡和射频状态。'), { type: 'error', timeout: 10000 });
			});
		}
		panel.append(el('h3', M.translate('SIM 卡管理')));
		panel.append(el('p', M.translate('切换默认上网卡后，看板、网络锁定、流量与短信的查看卡槽会自动跟随；仍可在页面顶部手动切换查看另一张卡。'), 'mud-note mud-sim-intro'));
		var controls = el('div', null, 'mud-data-sim'); panel.append(controls);
		var actual = el('span'), saved = el('span'), connection = el('span'), select = el('select'), button = el('button', M.translate('切换上网卡'), 'mud-btn');
		select.id = 'mud-data-sim-select'; button.type = 'button';
		[0, 1].forEach(function(n) { var o = el('option', card(n)); o.value = n; select.append(o); });
		var row = el('div', null, 'mud-data-sim-controls');
		var label = el('label', M.translate('默认上网卡')); label.htmlFor = select.id;
		row.append(label, select, button); controls.append(row);
		var summary = el('div', null, 'mud-sim-status'); summary.append(actual, connection, saved); controls.append(summary);
		controls.append(el('p', M.translate('切换会短暂中断移动数据，成功后同步为系统默认数据卡；不会中断 Wi-Fi 热点或 USB 连接。'), 'mud-note'));
		controls.append(el('p', M.translate('欠费或无信号不影响选卡；数据连接失败不会自动切回。'), 'mud-note'));
		var disabledNote = el('p', '', 'mud-note');
		disabledNote.hidden = true;
		panel.append(disabledNote);

		var slots = (data[1] && data[1].slots) || (data[0] && data[0].slots) || 2;
		var last = data[1] || {};
		function paint(r, initial) {
			r = r || {};
			last = r;
			var effSlots = r.slots || slots || 1;
			var canSwitch = effSlots === 2 && !!r.ok && r.ready !== false;
			button.disabled = !canSwitch || !!self.busy;
			select.disabled = effSlots !== 2 || !r.ok || !!self.busy;
			if (!canSwitch) {
				disabledNote.textContent = message(r.ready === false && effSlots === 2 ? 'dual_boot_required' : 'dual_sim_unavailable');
				disabledNote.hidden = false;
			} else {
				disabledNote.textContent = '';
				disabledNote.hidden = true;
			}
			actual.textContent = M.translate('当前上网卡') + '：' + card(r.actual_sim);
			saved.textContent = M.translate('系统默认') + '：' + card(r.saved_sim);
			connection.textContent = M.translate('数据连接') + '：' + M.translate(r.data_connected ? '已连接' : '未连接');
			if (initial) select.value = (r.actual_sim === 1 || r.saved_sim === 1) ? '1' : '0';
		}
		paint(last, true);

		function wait(id) {
			return new Promise(function(resolve, reject) {
				self.cancelWait = function() { reject(new Error('页面已关闭')); };
				var deadline = performance.now() + 240000;
				function next() {
					if (!root.isConnected) return reject(new Error('页面已关闭'));
					if (performance.now() > deadline) return reject(new Error('应用超时，请刷新确认模组状态'));
					status(id).then(function(r) {
						if (r.id !== id || r.state === 'error') return reject(new Error(r.error || '网络设置执行失败'));
						if (r.state === 'done' && r.ok) return resolve(r);
						self.timer = setTimeout(next, 1000);
					}).catch(reject);
				}
				next();
			});
		}
		button.onclick = function() {
			if (self.busy) return;
			var target = select.value; self.busy = true;
			M.confirmBox('切换上网卡？', M.translate('目标卡槽') + '：' + card(Number(target)), { danger: true }).then(function(yes) {
				if (!yes || !root.isConnected) return;
				M.busy(button, true); select.disabled = true;
				var toast = M.toast('正在切换上网卡…', { type: 'busy', timeout: 0 });
				return start(target).then(function(r) {
					if (!r.ok || !r.id) throw new Error(r.error || '网络设置提交失败');
					return wait(r.id);
				}).then(function() { M.selectViewedSlot(target, true); M.toast('上网卡切换完成', { type: 'success' }); })
					.catch(function(e) { return showError(e.message, target, 'IMEI' + (Number(target) + 1) + '（' + M.slotName(target) + '）'); })
					.finally(function() { toast.close(); M.busy(button, false); select.disabled = false; if (root.isConnected) return get().then(function(r) { if (root.isConnected) paint(r, true); }).catch(function() {}); });
			}).finally(function() { self.busy = false; paint(last, false); });
		};
		this.refresh = function() {
			if (document.hidden || !root.isConnected || self.busy || self.inflight) return Promise.resolve();
			self.inflight = true;
			return get().then(function(r) { if (root.isConnected) paint(r, false); })
				.catch(function() {}).finally(function() { self.inflight = false; });
		};
		poll.add(this.refresh, 3);
		this.pins = SimPin.attach(root, slots, { slotName: M.slotName });
		var radioPanel = el('section', null, 'mud-card mud-sim-panel'); root.append(radioPanel);
		radioPanel.style.marginTop = '16px';
		this.radios = SimRadio.attach(radioPanel, { dsds: false });
		this.refreshRadios = function() { return self.radios.refresh(); }; poll.add(this.refreshRadios, 3);
		return root;
	},
	unload: function() {
		if (this.pins) this.pins.dispose();
		poll.remove(this.refresh);
		poll.remove(this.refreshRadios);
		if (this.radios) this.radios.dispose();
		clearTimeout(this.timer);
		if (this.cancelWait) this.cancelWait();
	},
	handleSaveApply: null, handleSave: null, handleReset: null
});
