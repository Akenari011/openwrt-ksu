'use strict';
'require view';
'require poll';
'require mu300.common as M';

/* 短信（高通 QMI WMS & Android 系统短信数据库双卡隔离版） */

var DEFAULT_MAX_PAGES = 5;

return view.extend({
	load: function() { return Promise.resolve(); },

	render: function() {
		M.injectCss();
		M.watchSms();
		var root = document.createElement('div');
		root.className = 'mud mud-sms';
		root.innerHTML = `
<div class="mud-sec" style="margin-top:0">
  <div class="mud-sms-heading"><h2 id="mud-sms-title">短信</h2><span id="mud-sms-stat"></span></div>
  <div class="mud-note" id="mud-sms-capacity" style="display:none;margin-bottom:10px"></div>
  <div class="mud-sms-toolbar">
    <button class="mud-btn" id="mud-sms-refresh">刷新</button>
    <button class="mud-btn" id="mud-sms-sync">同步系统短信</button>
    <button class="mud-btn" id="mud-sms-more" style="display:none">加载更多历史</button>
    <button class="mud-btn warn" id="mud-sms-clear">清空本地缓存</button>
  </div>
  <div class="mud-chat">
    <div class="mud-sms-sidebar">
      <div class="mud-sms-pane-title">会话</div>
      <div class="mud-convs" id="mud-sms-convs"><div class="mud-note">加载中…</div></div>
    </div>
    <div class="mud-thread">
      <div class="mud-msgs" id="mud-sms-msgs"><div class="mud-note" style="margin:8px 2px">选择左侧会话，或直接在下方输入号码发送。</div></div>
      <div class="mud-sms-compose">
        <div class="mud-sms-address"><label><span>收件人</span>
          <input id="mud-sms-num" placeholder="收件人：号码，如 10086 或 +86..." spellcheck="false" inputmode="tel"/>
        </label></div>
      <div class="mud-comp">
        <textarea id="mud-sms-text" placeholder="短信内容（Enter 发送，Shift+Enter 换行）" rows="1"></textarea>
        <button class="mud-btn" id="mud-sms-send">发送</button>
      </div>
      </div>
    </div>
  </div>
  <div class="mud-note" id="mud-sms-note">按当前查看 SIM 卡槽严格隔离收发与显示（可在上方切换查看卡槽）；发送经高通 QMI WMS，同步读取 Android 宿主机短信库。删除单条请点击气泡右上角图标。</div>
</div>`;
		root.prepend(E('link', { rel: 'stylesheet', href: L.resource('view/mu300/sms.css') }));
		M.localize(root);
		this._root = root;
		this._disposed = false;
		this.Q = function(id) { return root.querySelector('#mud-' + id); };
		this.sel = null;
		this.convs = {};
		this.cache = {};
		this.maxPages = DEFAULT_MAX_PAGES;
		this.wire(root);
		this.reload();
		M.simSelector(root);
		this.watchJob(true);
		return root;
	},

	unload: function() {
		this._disposed = true;
		if (this._poll) poll.remove(this._poll);
		if (this._syncTimer) { clearTimeout(this._syncTimer); this._syncTimer = null; }
		if (this._sentTimer) { clearTimeout(this._sentTimer); this._sentTimer = null; }
		if (this._jobTimer) { clearTimeout(this._jobTimer); this._jobTimer = null; }
	},

	wire: function(root) {
		var self = this;

		this.Q('sms-refresh').onclick = function() { self._sig = null; self.reload(); };
		this._poll = function() {
			if (self._disposed || document.hidden || !root.isConnected) return Promise.resolve();
			return self.reload();
		};
		poll.add(this._poll, 5);
		this.Q('sms-more').onclick = function() {
			self.maxPages += 5;
			self._sig = null;
			self.reload();
		};
		this.Q('sms-sync').onclick = function() {
			var btn = this;
			M.busy(btn, true);
			M.toast('正在从宿主机系统短信库同步当前卡槽短信…', { type: 'busy' });
			L.resolveDefault(M.callSmsSync()).then(function() {
				M.busy(btn, false);
				if (self._disposed) return;
				M.toast('短信同步已启动，稍后自动刷新。', { type: 'success' });
				if (self._syncTimer) clearTimeout(self._syncTimer);
				self._syncTimer = setTimeout(function() {
					if (!self._disposed) { self._sig = null; self.reload(); }
				}, 3500);
			}, function() {
				M.busy(btn, false);
				if (!self._disposed) M.toast('触发同步失败', { type: 'error' });
			});
		};
		this.Q('sms-clear').onclick = function() {
			var slotLabel = M.slotName(M.selectedSlot());
			M.confirmBox('清空本地短信缓存（' + slotLabel + '）', '仅清理当前卡槽在容器内的本地缓存，手机系统短信库不受影响；再次同步可恢复。', { danger: true, okText: '清空' })
				.then(function(go) {
					if (!go || self._disposed) return;
					L.resolveDefault(M.callSmsDel('all', '0')).then(function(r) {
						if (self._disposed) return;
						if (r && r.ok === 0) {
							self.note(M.translate('清空失败：') + (r.error || '未知错误'), 'error');
							return;
						}
						self.sel = null;
						self.cache = {};
						self._sig = null;
						self.clearThread();
						self.reload();
					});
				});
		};
		this.Q('sms-send').onclick = function() { self.send(); };
		var txt = this.Q('sms-text');
		txt.addEventListener('keydown', function(ev) {
			if (ev.isComposing || ev.keyCode === 229) return;
			if (ev.key == 'Enter' && !ev.shiftKey) { ev.preventDefault(); self.send(); }
		});
		txt.addEventListener('input', function() {
			this.style.height = 'auto';
			this.style.height = Math.min(120, this.scrollHeight) + 'px';
		});
	},

	clearThread: function() {
		var msgsEl = this.Q('sms-msgs');
		if (msgsEl) {
			msgsEl.innerHTML = '<div class="mud-note" style="margin:8px 2px">' + M.esc(M.translate('选择左侧会话，或直接在下方输入号码发送。')) + '</div>';
		}
	},

	delMsg: function(id) {
		var self = this;
		M.choiceBox('删除这条短信', '「仅删本地缓存」仅从面板移除；「同步删系统短信」会同时从 Android 系统短信数据库中删除，不可恢复。',
			[{ label: '取消', value: null },
			 { label: '仅删本地缓存', value: 'local' },
			 { label: '同步删系统短信', value: 'sim', danger: true }])
			.then(function(choice) {
				if (!choice || self._disposed) return;
				L.resolveDefault(M.callSmsDel(String(id), choice === 'sim' ? '1' : '0')).then(function(r) {
					if (self._disposed) return;
					r = r || {};
					if (!r.ok) { self.note(M.translate('删除失败') + (r.error ? ': ' + r.error : ''), 'error'); return; }
					delete self.cache[id];
					self._sig = null;
					self.note(choice === 'sim' ? '已删除（本地 + 系统短信）' : '已删除（仅本地缓存）', 'success');
					self.reload();
				});
			});
	},

	note: function(t, type) { if (!this._disposed) M.toast(t, { type: type || 'info' }); },

	watchJob: function(quiet) {
		if (this._jobWatch) return;
		this._jobWatch = true;
		var self = this, btn = this.Q('sms-send'), announced = !quiet;
		var slot = M.selectedSlot(), started = Date.now();
		var stop = function() { self._jobWatch = false; M.busy(btn, false); };
		var tick = function() {
			if (self._disposed || !btn || !btn.isConnected) { stop(); return; }
			M.callSmsJob(slot).then(function(j) {
				if (self._disposed || !btn.isConnected) { stop(); return; }
				if (j && j.running && Date.now() - started < 120000) {
					if (!announced) { M.busy(btn, true); self.note('发送中…', 'busy'); announced = true; }
					self._jobTimer = setTimeout(tick, 1000);
					return;
				}
				stop();
				if (j && j.done && announced) self.sent(j);
				else if (announced) self.note('调用失败', 'error');
			}, function() { stop(); if (announced) self.note('调用失败', 'error'); });
		};
		tick();
	},

	sent: function(r) {
		if (this._disposed) return;
		if (r.ok) {
			this.note('已发送，稍后自动刷新。', 'success');
			var txt = this.Q('sms-text');
			if (txt) { txt.value = ''; txt.style.height = 'auto'; }
			var self = this;
			if (this._sentTimer) clearTimeout(this._sentTimer);
			this._sentTimer = setTimeout(function() {
				if (!self._disposed) { self._sig = null; self.reload(); }
			}, 2500);
		} else {
			this.note(M.translate('发送失败：') + M.translate(r.error || '未知错误') +
				(r.busy ? M.translate('（QMI 通道繁忙，稍后重试）') : ''), 'error');
		}
	},

	send: function() {
		if (this._sending || this._jobWatch) return;
		var self = this;
		var num = (this.Q('sms-num').value || '').trim();
		var text = (this.Q('sms-text').value || '').replace(/\s+$/, '');
		if (!num || !text) { this.note('号码和内容都要填。', 'error'); return; }
		var btn = this.Q('sms-send');
		this._sending = true;
		M.busy(btn, true);
		this.note('发送中…', 'busy');
		L.resolveDefault(M.callSmsSend(num, text)).then(function(r) {
			self._sending = false;
			if (self._disposed) return;
			r = r || {};
			if (r.ok && r.job) { self.watchJob(false); return; }
			M.busy(btn, false);
			self.sent(r);
		}, function() { self._sending = false; M.busy(btn, false); self.note('调用失败', 'error'); });
	},

	reload: function() {
		if (this._disposed) return Promise.resolve();
		var self = this;
		var slot = String(M.selectedSlot());
		var titleEl = this.Q('sms-title');
		if (titleEl) titleEl.textContent = M.translate('短信') + ' · ' + M.slotName(slot);
		var all = [], page = 1, totalPages = 1;
		var step = function() {
			return L.resolveDefault(M.callSmsList(String(page))).then(function(r) {
				if (self._disposed) return;
				r = r || {};
				if (r.error) {
					self.Q('sms-convs').innerHTML = '<div class="mud-note">' + M.esc(r.error) + '</div>';
					return;
				}
				all = all.concat(r.msgs || []);
				totalPages = Number(r.pages) || 1;
				if (page < totalPages && page < self.maxPages) { page++; return step(); }
				self.stat = r;
				var moreBtn = self.Q('sms-more');
				if (moreBtn) moreBtn.style.display = (totalPages > self.maxPages) ? '' : 'none';
				self.build(all, slot);
			});
		};
		return step();
	},

	build: function(all, slot) {
		var self = this;
		var sig = slot + '|' + (this.stat && this.stat.total) + '|' +
			(this.stat && this.stat.sim_used) + '/' + (this.stat && this.stat.sim_total) + '|' + all.map(function(m) {
			return m.id + ':' + m.status;
		}).join(',');
		if (sig === this._sig) return;
		this._sig = sig;
		this.convs = {};
		all.forEach(function(m) {
			var peer = m.peer || '?';
			if (!self.convs[peer]) self.convs[peer] = { msgs: [], unread: 0 };
			self.convs[peer].msgs.push(m);
			if (m.status === 'unread') self.convs[peer].unread++;
		});
		var peers = Object.keys(this.convs).sort(function(a, b) {
			var ma = self.convs[a].msgs[0], mb = self.convs[b].msgs[0];
			return (mb && mb.time || '').localeCompare(ma && ma.time || '');
		});
		var st = this.stat || {};
		this.Q('sms-stat').textContent = M.translate('· ' + (st.total || all.length) + ' 条' +
			(st.unread ? '，' + st.unread + ' 条未读' : '') + ' · ' + peers.length + ' 个会话');
		var cap = this.Q('sms-capacity');
		var fresh = st.sim_seen && (Date.now() / 1000 - st.sim_seen < 120);
		cap.style.display = fresh && st.sim_total > 0 ? '' : 'none';
		if (fresh && st.sim_total > 0) {
			cap.textContent = M.translate('SIM 存储') + ': ' + st.sim_used + '/' + st.sim_total +
				(st.sim_used >= st.sim_total ? ' · ' + M.translate('SIM 存储已满；请检查短信服务。') : '');
			cap.style.color = st.sim_used >= st.sim_total ? 'var(--error,#c93636)' : '';
		}
		var box = this.Q('sms-convs');
		if (!peers.length) {
			this.sel = null;
			this.clearThread();
			box.innerHTML = '<div class="mud-note" style="margin:6px">' + M.esc(M.translate('当前卡槽暂无短信：收发短信后会显示在这里，也可点「同步系统短信」。')) + '</div>';
			return;
		}
		box.innerHTML = peers.map(function(p) {
			var cv = self.convs[p];
			var last = cv.msgs[0];
			return '<div class="mud-conv' + (p === self.sel ? ' sel' : '') + '" data-peer="' + M.esc(p) + '">' +
				'<div class="n"><span style="overflow:hidden;text-overflow:ellipsis;white-space:nowrap">' + M.esc(p) + '</span>' +
				(cv.unread ? '<span class="mud-badge">' + cv.unread + '</span>' : '') + '</div>' +
				'<div class="p">' + M.esc((last.dir === 'mo' ? M.translate('我: ') : '') + (last.preview || '')) + '</div>' +
				'<div class="p" style="opacity:.7">' + M.esc(last.time || '') + '</div></div>';
		}).join('');
		box.querySelectorAll('.mud-conv').forEach(function(el) {
			el.onclick = function() { self.open(el.getAttribute('data-peer')); };
		});
		if (this.sel && this.convs[this.sel]) {
			this.open(this.sel);
		} else if (this.sel && !this.convs[this.sel]) {
			this.sel = null;
			this.clearThread();
		}
	},

	open: function(peer) {
		var self = this;
		var keepScroll = this.Q('sms-msgs') ? this.Q('sms-msgs').scrollTop : 0;
		this.sel = peer;
		this.cache = this.cache || {};
		this.Q('sms-num').value = peer.replace(/[^+0-9]/g, '');
		this.Q('sms-convs').querySelectorAll('.mud-conv').forEach(function(el) {
			el.className = (el.getAttribute('data-peer') === peer ? 'mud-conv sel' : 'mud-conv');
		});
		var cv = this.convs[peer];
		var msgsEl = this.Q('sms-msgs');
		msgsEl.innerHTML = '';
		cv.msgs.slice().reverse().forEach(function(m) {
			var div = document.createElement('div');
			div.className = 'mud-bub' + (m.dir === 'mo' ? ' out' : '');
			div.setAttribute('data-id', m.id);
			var full = self.cache[m.id];
			div.innerHTML = '<span class="bd">' + M.esc(full || m.preview || '') +
				(!full && m.preview && m.preview.length >= 44 ? '…' : '') + '</span>' +
				'<span class="tm">' + M.esc((m.time || '').split(' ').pop() || '') + '</span>';
			msgsEl.appendChild(div);
			if (!full && m.status === 'unread') div.querySelector('.bd').style.fontWeight = '600';
			msgsEl.scrollTop = keepScroll;
			if (!full) {
				L.resolveDefault(M.callSmsShow(String(m.id))).then(function(r) {
					if (self._disposed) return;
					r = r || {};
					if (!r.ok) return;
					var body = (r.text || '').split('\n---\n').slice(1).join('\n---\n').trim();
					if (!body) return;
					self.cache[m.id] = body;
					var bd = div.querySelector('.bd');
					if (bd && document.contains(div)) {
						bd.textContent = body;
						bd.style.fontWeight = '';
						bd.classList.add('fadein');
					}
				});
			}
			var del = document.createElement('button');
			del.className = 'mud-del';
			del.title = M.translate('删除');
			del.innerHTML = '<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">' +
				'<path d="M3 6h18"/><path d="M8 6V4a1 1 0 0 1 1-1h6a1 1 0 0 1 1 1v2"/>' +
				'<path d="M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6"/><path d="M10 11v6M14 11v6"/></svg>';
			del.onclick = function(ev) { ev.stopPropagation(); self.delMsg(m.id); };
			div.appendChild(del);
		});
		msgsEl.scrollTop = msgsEl.scrollHeight;
	}
});
