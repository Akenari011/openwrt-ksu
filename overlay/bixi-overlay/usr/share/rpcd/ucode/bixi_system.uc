// Lightweight rpcd ucode implementation of ubus `system` (board + info),
// read-only `network.interface` (dump) and read-only `log` (read)
// for containerized OpenWrt when bare-metal procd/netifd/logd are replaced by bixi-container-init.
import * as fs from 'fs';
import * as rtnl from 'rtnl';
import { statvfs as luci_statvfs } from 'luci.core';
import { cursor } from 'uci';

function rd(p) { return trim(fs.readfile(p) || ''); }

function parse_release() {
    let raw = rd('/etc/openwrt_release');
    let m = (k) => {
        let r = match(raw, regexp(k + "='([^']*)'"));
        return r ? r[1] : '';
    };
    return {
        distribution: m('DISTRIB_ID') || 'OpenWrt',
        version: m('DISTRIB_RELEASE') || '25.12.7',
        revision: m('DISTRIB_REVISION') || '',
        target: m('DISTRIB_TARGET') || 'armsr/armv8',
        description: m('DISTRIB_DESCRIPTION') || 'OpenWrt 25.12.7'
    };
}

function get_hostname() {
    let h = '';
    try {
        let c = cursor();
        h = c.get('system', '@system[0]', 'hostname') || '';
    } catch (e) {}
    if (!h) h = rd('/proc/sys/kernel/hostname');
    return h || 'bixi-openwrt';
}

function detect_rootfs_type() {
    let raw = rd('/proc/mounts');
    for (let ln in split(raw, '\n')) {
        let f = split(ln, ' ');
        if (f[1] == '/' && f[2]) return f[2];
    }
    return 'f2fs';
}

function detect_system_soc() {
    let envSoc = trim(getenv('BIXI_HOST_SOC') || '');
    let compat = lc(replace(rd('/proc/device-tree/compatible'), /\x00/g, ' '));
    let probe = lc(envSoc) + ' ' + compat;
    if (index(probe, 'sm8850') >= 0) return 'Qualcomm Snapdragon 8 Elite Gen 5 (SM8850)';
    if (index(probe, 'sm8750') >= 0 || index(probe, 'sun') >= 0 || index(probe, 'bixi') >= 0)
        return 'Qualcomm Snapdragon 8 Elite (SM8750)';
    if (index(probe, 'sm8650') >= 0 || index(probe, 'pineapple') >= 0) return 'Qualcomm Snapdragon 8 Gen 3 (SM8650)';
    if (index(probe, 'sm8550') >= 0 || index(probe, 'kalama') >= 0) return 'Qualcomm Snapdragon 8 Gen 2 (SM8550)';
    if (index(probe, 'sm8475') >= 0) return 'Qualcomm Snapdragon 8+ Gen 1 (SM8475)';
    if (index(probe, 'sm8450') >= 0 || index(probe, 'taro') >= 0) return 'Qualcomm Snapdragon 8 Gen 1 (SM8450)';
    if (index(probe, 'sm8350') >= 0 || index(probe, 'lahaina') >= 0) return 'Qualcomm Snapdragon 888 (SM8350)';
    if (index(probe, 'sm8250') >= 0 || index(probe, 'kona') >= 0) return 'Qualcomm Snapdragon 865 (SM8250)';
    if (envSoc) return 'Qualcomm ' + envSoc;
    let raw = rd('/proc/cpuinfo');
    let hw = match(raw, /Hardware\s*:\s*([^\n]+)/);
    if (hw && trim(hw[1])) return trim(hw[1]);
    return 'ARM64 Qualcomm Mobile Platform';
}

function board_info() {
    let dtModel = trim(replace(rd('/proc/device-tree/model'), /\x00/g, ''));
    let model = trim(getenv('BIXI_HOST_MODEL') || '') || rd('/tmp/sysinfo/model') || dtModel || 'Qualcomm Android Device';
    let compat = split(rd('/proc/device-tree/compatible'), '\x00')[0] || 'android,arm64';
    return {
        kernel: rd('/proc/sys/kernel/osrelease'),
        hostname: get_hostname(),
        system: detect_system_soc(),
        model,
        board_name: compat,
        rootfs_type: detect_rootfs_type(),
        release: parse_release()
    };
}

function stat_kib(path) {
    // OpenWrt `system.info` reports root/tmp in KiB for LuCI 25_storage.js
    try {
        if (type(luci_statvfs) == 'function') {
            let st = luci_statvfs(path);
            if (st && st.blocks > 0) {
                let unit = st.frsize || st.bsize || 4096;
                let total = int((st.blocks * unit) / 1024);
                let free = int((st.bfree * unit) / 1024);
                let avail = int((st.bavail * unit) / 1024);
                let used = total >= free ? (total - free) : 0;
                return { total, free, used, avail };
            }
        }
    } catch (e) {}
    try {
        let p = fs.popen('df -k ' + path + ' 2>/dev/null');
        if (p) {
            let out = p.read('all') || '';
            p.close();
            let lines = split(trim(out), '\n');
            if (length(lines) >= 2) {
                let cols = filter(split(trim(lines[length(lines) - 1]), /\s+/), (x) => length(x) > 0);
                if (length(cols) >= 4) {
                    let total = int(cols[1]) || 0;
                    let used = int(cols[2]) || 0;
                    let avail = int(cols[3]) || 0;
                    let free = total >= used ? (total - used) : avail;
                    return { total, free, used, avail };
                }
            }
        }
    } catch (e) {}
    return { total: 0, free: 0, used: 0, avail: 0 };
}

function sys_info() {
    let up = split(rd('/proc/uptime'), ' ');
    let la = split(rd('/proc/loadavg'), ' ');
    let load = map([0, 1, 2], (i) => int((+(la[i] || 0)) * 65536));
    let mem = {};
    for (let line in split(rd('/proc/meminfo'), '\n')) {
        let m = match(line, /^([A-Za-z0-9_()]+):\s+([0-9]+)/);
        if (m) mem[m[1]] = (+m[2]) * 1024;
    }
    return {
        localtime: time(),
        uptime: int(+(up[0] || 0)),
        load,
        memory: {
            total: mem.MemTotal || 0,
            free: mem.MemFree || 0,
            shared: mem.Shmem || 0,
            buffered: mem.Buffers || 0,
            available: mem.MemAvailable || 0,
            cached: mem.Cached || 0
        },
        swap: {
            total: mem.SwapTotal || 0,
            free: mem.SwapFree || 0
        },
        root: stat_kib('/'),
        tmp: stat_kib('/tmp')
    };
}

function read_json_obj(p) {
    let raw = fs.readfile(p);
    if (!raw) return {};
    try { return json(raw) || {}; } catch (e) { return {}; }
}

function dump_interfaces() {
    let by_dev = {};
    let dev_by_idx = {};
    try {
        let links = rtnl.request(rtnl.const.RTM_GETLINK, rtnl.const.NLM_F_DUMP, {}) || [];
        for (let l in links) {
            let name = l?.dev;
            if (!name) continue;
            let up = ((l.flags || 0) & 1) != 0;
            dev_by_idx[l.index] = name;
            by_dev[name] = {
                name,
                up,
                v4: [],
                v6: []
            };
        }
        let addrs = rtnl.request(rtnl.const.RTM_GETADDR, rtnl.const.NLM_F_DUMP, {}) || [];
        for (let a in addrs) {
            let dname = a?.dev || dev_by_idx[a?.index];
            if (!dname || !by_dev[dname]) continue;
            let ip = a.local || a.address;
            if (!ip) continue;
            let entry = { address: ip, mask: a.mask || (a.family == 10 ? 64 : 24) };
            if (a.family == 2) push(by_dev[dname].v4, entry);
            else if (a.family == 10 && !match(ip, /^fe80:/i)) push(by_dev[dname].v6, entry);
        }
    } catch (e) {}

    let wan_j = read_json_obj('/tmp/unisoc-modem/wan.json');
    let hs_j = read_json_obj('/run/bixi-hotspot/status.json');
    let dns = type(wan_j.dns) == 'array' ? wan_j.dns : [];

    let out = [];
    let added_dev = {};
    function emit(ifname, dev, proto, extra_dns) {
        let d = by_dev[dev];
        if (!d) return;
        added_dev[dev] = true;
        push(out, {
            interface: ifname,
            up: !!d.up,
            pending: false,
            available: true,
            autostart: true,
            dynamic: false,
            proto: proto || 'static',
            l3_device: dev,
            device: dev,
            'ipv4-address': d.v4,
            'ipv6-address': d.v6,
            route: [],
            'dns-server': extra_dns || [],
            data: {}
        });
    }

    emit('loopback', 'lo', 'static', []);
    let wan_dev = wan_j.iface || wan_j.default_iface || null;
    if (wan_dev && by_dev[wan_dev]) emit('wan', wan_dev, 'dhcp', dns);
    if (hs_j.active && hs_j.iface && by_dev[hs_j.iface] && !added_dev[hs_j.iface])
        emit('lan', hs_j.iface, 'static', []);
    for (let dev in keys(by_dev)) {
        if (added_dev[dev]) continue;
        let d = by_dev[dev];
        if (!d.up || (!length(d.v4) && !length(d.v6))) continue;
        if (match(dev, /^(wlan|swlan|ap|rmnet_data|rndis|usb|eth|tun)/)) {
            emit(dev, dev, 'dhcp', []);
        }
    }
    return { interface: out };
}

function read_container_logs(req) {
    let want = int(req?.args?.lines || 200);
    if (want <= 0 || want > 1000) want = 200;
    let lines = [];
    for (let item in [
        { tag: 'daemon', path: '/run/bixi-owrt/daemon.log' },
        { tag: 'container', path: '/run/bixi-owrt/container.log' }
    ]) {
        let raw = fs.readfile(item.path);
        if (!raw) continue;
        for (let ln in split(trim(raw), '\n')) {
            if (length(trim(ln))) push(lines, { msg: '[' + item.tag + '] ' + ln, id: length(lines) + 1, priority: 6, source: 1, time: time() * 1000 });
        }
    }
    if (length(lines) > want) lines = slice(lines, length(lines) - want);
    return { log: lines };
}

return {
    system: {
        board: { call: () => board_info() },
        info: { call: () => sys_info() }
    },
    'network.interface': {
        dump: { call: () => dump_interfaces() }
    },
    log: {
        read: {
            args: { lines: 0, stream: false, oneshot: true },
            call: (req) => read_container_logs(req)
        }
    }
};
