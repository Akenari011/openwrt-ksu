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
			t('高通 Android KernelSU/SukiSU 容器化 OpenWrt 与宿主机 QMI / Telephony 桥接参数。修改后无需改动看板、锁定或短信页面。'));
		var s = m.section(form.NamedSection, 'main', 'core', t('平台桥接参数'));
		s.addremove = false;

		var o = s.option(form.ListValue, 'sim_slots', t('SIM 卡槽数量'));
		o.value('1', t('单卡')); o.value('2', t('双卡')); o.default = '2'; o.rmempty = false;
		o.description = t('双卡通过宿主机 QRTR/QMI 与 Android Telephony 独立寻址；查看卡槽不会切换默认上网卡。');

		['0', '1'].forEach(function(slot) {
			var opt = s.option(form.Value, 'sim' + slot + '_device', t('分卡网卡映射') + ' · SIM ' + (Number(slot) + 1));
			opt.depends('sim_slots', '2'); opt.datatype = 'and(string,minlength(1),maxlength(15))';
			opt.placeholder = 'rmnet_data' + slot;
			opt.description = t('对应高通 IPA 蜂窝数据接口（默认 rmnet_data0 / rmnet_data1），用于双卡独立流量账本。');
		});

		o = s.option(form.Value, 'sms_command', t('短信桥接适配器'));
		o.placeholder = '/usr/libexec/bixi-sms';
		o.description = t('对接宿主机 QMI WMS 与 Android 短信数据库（支持 list、show、send、delete、sync）。');

		o = s.option(form.Value, 'sms_pool', t('本地短信池目录'));
		o.placeholder = '/etc/mu300/sms';
		o.description = t('面板与短信转发共用的本地缓存目录；更改后重启容器生效。');

		o = s.option(form.Value, 'data_device', t('主蜂窝数据网卡'));
		o.placeholder = 'rmnet_data0';
		o = s.option(form.Value, 'wifi_device', t('Wi-Fi 热点网卡'));
		o.placeholder = 'wlan0';
		o = s.option(form.Value, 'usb_device', t('USB 共享网卡'));
		o.placeholder = 'usb0';

		o = s.option(form.Value, 'home_refresh_interval', t('主页刷新间隔（秒）'));
		o.datatype = 'range(2,60)';
		o.placeholder = '2';
		o.default = '2';
		o.rmempty = false;
		o.cfgvalue = function(section) { return String(R.seconds(uci.get('unisoc_modem', section, 'home_refresh_interval'))); };
		o.description = t('主页状态每 2–60 秒刷新，网速独立每秒刷新；保存后重新进入主页生效。');

		return m.render();
	}
});
