'use strict';
'require form';
'require uci';
'require mu300.refresh as R';
'require view';
'require mu300.common as M';

return view.extend({
	load: function() { return uci.load('unisoc_modem'); },
	render: function() {
		M.localizeMenu();
		var t = M.translate;
		var m = new form.Map('unisoc_modem', t('适配设置'),
			t('OpenWrt-KSU (Android KernelSU/SukiSU 容器化 OpenWrt) 面板参数设置。双卡卡槽、QMI-QRTR 通道、蜂窝与热点接口均由宿主机守护进程自动探测与维护，无需手动填写底层设备名。'));
		var s = m.section(form.NamedSection, 'main', 'core', t('面板与缓存设置'));
		s.addremove = false;

		var o = s.option(form.Value, 'home_refresh_interval', t('状态看板刷新间隔（秒）'));
		o.datatype = 'range(2,60)';
		o.placeholder = '2';
		o.default = '2';
		o.rmempty = false;
		o.cfgvalue = function(section) { return String(R.seconds(uci.get('unisoc_modem', section, 'home_refresh_interval'))); };
		o.description = t('状态看板打开时每 2–60 秒刷新一次（后台或关闭网页时自动停止轮询，不耗电）；网速图独立每秒刷新。保存后重新进入状态看板生效。');

		o = s.option(form.Value, 'sms_pool', t('本地短信缓存目录'));
		o.placeholder = '/etc/mu300/sms';
		o.description = t('面板与短信转发共用的容器内短信缓存路径（双卡自动分槽隔离）；如无特殊需求请保持默认。');

		o = s.option(form.DummyValue, '_bridge_info', t('宿主机桥接模式'));
		o.cfgvalue = function() {
			return t('原生高通 AF_QIPCRTR (QMI NAS/DMS/UIM/WMS) + Android Telephony / SoftAP 桥接（双卡自动启用，由 bixi-owrtd 托管）');
		};

		return m.render();
	}
});
