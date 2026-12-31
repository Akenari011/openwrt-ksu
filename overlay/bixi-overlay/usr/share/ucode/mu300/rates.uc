// Resident rate sampler for Android OpenWrt container (follows active default/WAN interface).
// Require the match to cover the input: newer ucode may treat ^/$ as line anchors.
function whole(s, re) { let m = match(s, re); return m && m[0] === '' + s ? m : null; }

import { readfile, glob } from 'fs';
import { cursor } from 'uci';
import { connect } from 'ubus';

function valid_dev(name) {
	return type(name) == 'string' && whole(name, /^[A-Za-z0-9_.:-]{1,15}$/) != null &&
		readfile('/sys/class/net/' + name + '/statistics/rx_bytes') != null;
}

function parse_flags(fl) {
	if (!fl) return null;
	if (whole(fl, /^0[xX][0-9a-fA-F]+$/)) return int(fl, 16);
	if (whole(fl, /^[0-9]+$/)) return int(fl, 10);
	return null;
}

function iface_is_up(name) {
	let fl = trim(readfile('/sys/class/net/' + name + '/flags') || '');
	let v = parse_flags(fl);
	if (v != null) return (v & 1) != 0;
	let op = trim(readfile('/sys/class/net/' + name + '/operstate') || '');
	return op == 'up' || op == 'unknown';
}

function wan_json_dev() {
	let raw = readfile('/tmp/unisoc-modem/wan.json');
	if (!raw) return null;
	try {
		let obj = json(raw);
		// Prefer Android's live default outbound interface (wlan0 when on Wi-Fi, rmnet_dataN when on cellular)
		if (valid_dev(obj?.default_iface) && iface_is_up(obj.default_iface)) return obj.default_iface;
		if (valid_dev(obj?.iface) && iface_is_up(obj.iface)) return obj.iface;
		if (valid_dev(obj?.default_iface)) return obj.default_iface;
		if (valid_dev(obj?.iface)) return obj.iface;
	} catch (e) {}
	return null;
}

function best_active_dev() {
	let best = null, best_score = -1;
	let cands = glob('/sys/class/net/rmnet_data*') || [];
	if (valid_dev('wlan0')) push(cands, '/sys/class/net/wlan0');
	for (let p in cands) {
		let m = match(p, /\/([A-Za-z0-9_.:-]+)$/);
		if (!m) continue;
		let dev = m[1];
		if (!iface_is_up(dev)) continue;
		let rx = readfile(p + '/statistics/rx_bytes');
		let tx = readfile(p + '/statistics/tx_bytes');
		if (rx == null || tx == null) continue;
		let total = (+trim(rx)) + (+trim(tx));
		if (total > best_score) {
			best_score = total;
			best = dev;
		}
	}
	return best;
}

export function sample() {
	const cfg = cursor();
	const iface = cfg.get('unisoc_modem', 'main', 'data_interface') || 'wan';
	const wan_dev = wan_json_dev();
	let status;
	if (!wan_dev && whole(iface, /^[A-Za-z0-9_]{1,32}$/)) {
		let bus = null;
		try {
			bus = connect(null, 1);
			status = bus?.call('network.interface.' + iface, 'status', {});
		} catch (e) {}
		if (bus) bus.disconnect();
	}
	const cfg_dev = cfg.get('unisoc_modem', 'main', 'data_device');
	const device = wan_dev ||
		(valid_dev(status?.l3_device) && iface_is_up(status.l3_device) ? status.l3_device : null) ||
		(valid_dev(status?.device) && iface_is_up(status.device) ? status.device : null) ||
		best_active_dev() ||
		(valid_dev(cfg_dev) ? cfg_dev : 'rmnet_data0');
	if (!whole(device, /^[A-Za-z0-9_.:-]{1,15}$/)) {
		return {available:false};
	}
	const path = '/sys/class/net/' + device + '/';
	const rx = readfile(path + 'statistics/rx_bytes');
	const tx = readfile(path + 'statistics/tx_bytes');
	const index = readfile(path + 'ifindex');
	const uptime = readfile('/proc/uptime');
	const valid = rx != null && tx != null && index != null && uptime != null;
	return {
		available: valid,
		device: device,
		ifindex: valid ? int(index) : null,
		boot_id: trim(readfile('/proc/sys/kernel/random/boot_id') || ''),
		ts: valid ? +split(uptime, ' ')[0] : null,
		rx: valid ? +trim(rx) : null,
		tx: valid ? +trim(tx) : null
	};
};
