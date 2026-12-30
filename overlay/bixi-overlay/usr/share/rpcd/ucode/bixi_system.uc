// Lightweight rpcd ucode implementation of ubus `system` (board + info)
// for containerized OpenWrt when bare-metal procd is replaced by bixi-container-init.
import * as fs from 'fs';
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

function board_info() {
    let model = replace(rd('/proc/device-tree/model'), /\x00/g, '') || 'Xiaomi MIX Flip 2';
    let compat = split(rd('/proc/device-tree/compatible'), '\x00')[0] || 'xiaomi,bixi';
    return {
        kernel: rd('/proc/sys/kernel/osrelease'),
        hostname: get_hostname(),
        system: 'Qualcomm Snapdragon 8 Elite (SM8750)',
        model,
        board_name: compat,
        rootfs_type: 'ext4',
        release: parse_release()
    };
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
        }
    };
}

return {
    system: {
        board: { call: () => board_info() },
        info: { call: () => sys_info() }
    }
};
