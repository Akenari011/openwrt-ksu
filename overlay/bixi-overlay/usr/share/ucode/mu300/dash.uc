// Native dashboard snapshot adapted for Xiaomi MIX Flip 2 (SM8750 / bixi) & Qualcomm Android container.
// No AT access, shell commands, configuration writes or private credentials.
// Require the match to cover the input: newer ucode may treat ^/$ as line anchors.
function whole(s, re) { let m = match(s, re); return m && m[0] === '' + s ? m : null; }

import * as fs from 'fs';
import * as nl from 'nl80211';
import * as rt from 'rtnl';
import { statvfs } from 'luci.core';
import { cursor } from 'uci';
import { connect } from 'ubus';
import * as uloop from 'uloop';
import * as hotspot from '/usr/libexec/unisoc-modem/hotspot.uc';
import * as apn from '/usr/libexec/unisoc-modem/apn.uc';

const ROOT = getenv('MU300_DASH_SYSROOT') || '';
const CONFIG = getenv('MU300_DASH_CONFIG') || '/etc/config';
const IS_ANDROID_HOST = getenv('BIXI_OWRT_ANDROID_HOST') == '1';

function rd(path) { return trim(fs.readfile(ROOT + path) || ''); }
function obj(path) { try { return json(rd(path)); } catch(e) { return null; } }
function num(v) { return v != null && whole(''+v, /^-?[0-9]+(\.[0-9]+)?$/) ? +v : null; }
function text(v) { return v == null || v === '' ? null : replace(''+v,/[\r\n]/g,''); }
function device(v) { return type(v)=='string' && v!='.' && v!='..' && whole(v,/^[A-Za-z0-9_.:-]{1,15}$/) ? v : null; }
function exists(p) { return fs.stat(ROOT+p)!=null; }
function executable(p) { return fs.access(ROOT+p,'x')==true; }

export function sim_state(slot) {
    if(!(slot in ['0','1']))return 'unknown';
    let row=obj('/run/mu300-registration/sim'+slot+'.json');
    if(type(row)!='object' || row.slot!==int(slot) || !exists('/run/mu300-registration/sim-power'+slot) ||
       !(row.state in ['ready','locked','absent']))return 'unknown';
    return row.state;
};

let equipment_job=null;
function equipment(atd,slots) {
    let dir='/run/unisoc-modem-equipment', boot_id=rd('/proc/sys/kernel/random/boot_id');
    let valid=boot_id!='' && rd(dir+'/boot_id')==boot_id;
    let values=map(['0','1'],n=>valid && whole(rd(dir+'/imei'+n),/^[0-9]{15}$/)?rd(dir+'/imei'+n):null);
    let stamp=fs.stat(ROOT+dir+'/attempt')?.mtime, age=stamp==null?null:time()-stamp;
    if(atd && boot_id!='' && !equipment_job && (values[0]==null || (slots=='2' && values[1]==null)) &&
       (!valid || age==null || age<0 || age>=60)) {
        equipment_job=uloop.process('/bin/sh',['/usr/libexec/unisoc-modem/dashboard-equipment'],{
            PATH:'/usr/sbin:/usr/bin:/sbin:/bin',MU300_EQUIPMENT_SLOTS:slots
        },()=>{equipment_job=null;});
    }
    return values;
};

function call(bus,o,m) { return bus?.call(o,m,{}) || {}; }

function parse_flags(fl) {
    if(!fl) return null;
    if(whole(fl, /^0[xX][0-9a-fA-F]+$/)) return int(fl, 16);
    if(whole(fl, /^[0-9]+$/)) return int(fl, 10);
    return null;
}

function iface_up(dev) {
    let p='/sys/class/net/'+dev+'/';
    let v=parse_flags(rd(p+'flags'));
    if(v!=null) return (v & 1)!=0 ? 1 : 0;
    let op=rd(p+'operstate');
    return (op=='up' || op=='unknown')?1:0;
}

function net(dev) {
    dev=device(dev);
    if(!dev || !exists('/sys/class/net/'+dev))return null;
    let p='/sys/class/net/'+dev+'/';
    return {rx:num(rd(p+'statistics/rx_bytes')),tx:num(rd(p+'statistics/tx_bytes')),up:iface_up(dev)};
};

function address(rows,dev,global6) {
    for(let a in rows || []) if(a.dev==dev && a.address) {
        let s=replace(a.address,/\/.*/,'');
        if(!global6 || match(s,/^[23]/))return s;
    }
    return null;
};

function resolv_dns() {
    let dns=[];
    for(let line in split(rd('/etc/resolv.conf'),'\n')) {
        let m=match(line,/^[ \t]*nameserver[ \t]+([0-9a-fA-F:.]+)/);
        if(m && m[1]!='127.0.0.1' && m[1]!='127.0.0.53' && m[1]!='::1' && index(dns,m[1])<0)push(dns,m[1]);
    }
    return dns;
};

function board() {
    let compat=replace(rd('/proc/device-tree/compatible'),/\x00/g,' ');
    if(IS_ANDROID_HOST ||
       match(compat,/(^| )xiaomi,bixi( |$)/) ||
       exists('/sys/class/power_supply/bq27z561-0') ||
       exists('/sys/class/power_supply/xiaomi-mca-usb'))return 'bixi';
    if(exists('/proc/device-tree/charger_policy_service'))return 'u30air';
    if(exists('/proc/device-tree/soc/soc:ap-ahb/i2c@2270000/aw9523b_led@5b'))return 'v50';
    if(exists('/proc/device-tree'))return 'f50';
    return rd('/run/mu300/device');
};

function normalize_android_ua(ua, st, usb) {
    if(!IS_ANDROID_HOST || ua==null) return ua;
    if(st=='Discharging' && ua>0) return -ua;
    if(st=='Charging' && ua<0) return -ua;
    if((st=='Not charging' || st=='Full') && usb==1 && ua<0) return -ua;
    return ua;
}

function detect_external_usb(base) {
    let usb=null;
    for(let name in ['xiaomi-mca-usb','usb','wireless','ac',...(fs.lsdir(ROOT+base) || [])]) {
        let p=base+'/'+name, kind=rd(p+'/type');
        if(name in ['xiaomi-mca-usb','usb','wireless','ac','bq256xx-charger'] || match(kind,/^(USB|Mains|Wireless)/)) {
            let on=num(rd(p+'/online'));
            if(on==1)usb=1; else if(on==0 && usb==null)usb=0;
        }
    }
    return usb;
}

function battery_history_ready() {
    return (exists('/etc/mu300/battery/battery.csv') || exists('/run/unisoc-battery-history/present')) ? 1 : 0;
}

function bixi_power() {
    const base='/sys/class/power_supply';
    let usb=detect_external_usb(base);
    let hist_ready=battery_history_ready();
    // On Android host kernels, /sys/class/power_supply/battery already aggregates dual cells accurately.
    if(IS_ANDROID_HOST && exists(base+'/battery') && rd(base+'/battery/present')!='0') {
        let bp=base+'/battery';
        let raw=rd(bp+'/capacity'), cap=whole(raw,/^[0-9]+$/)?+raw:null;
        let volts=num(rd(bp+'/voltage_now'));
        let st=text(rd(bp+'/status'));
        let ua=normalize_android_ua(num(rd(bp+'/current_now')), st, usb);
        if(cap!=null && cap>=0 && cap<=100) {
            return {present:1,capacity:cap,status:st,
                volt:volts!=null && volts>0?+sprintf('%.2f',volts/1000000.0):null,
                ua,usb,history_ready:hist_ready};
        }
    }
    const cells=[{name:'bq27z561-0',nom:3900},{name:'bq27z561-1',nom:1265}];
    let wsum=0, wtot=0, vsum=0, vn=0, ua_sum=0, has_ua=false, status=null, found=0;
    for(let cell in cells) {
        let p=base+'/'+cell.name;
        if(!exists(p) || rd(p+'/present')=='0')continue;
        let raw=rd(p+'/capacity'), cap=whole(raw,/^[0-9]+$/)?+raw:null;
        if(cap!=null && cap>=0 && cap<=100) {
            let w=num(rd(p+'/energy_full')) || num(rd(p+'/charge_full')) || cell.nom;
            if(w<=0)w=cell.nom;
            wsum+=cap*w; wtot+=w; found++;
        }
        let v=num(rd(p+'/voltage_now'));
        if(v!=null && v>0) { vsum+=v; vn++; }
        let st=text(rd(p+'/status'));
        if(st=='Charging' || (status==null && st))status=st;
        let ua=normalize_android_ua(num(rd(p+'/current_now')), st, usb);
        if(ua!=null) { ua_sum+=ua; has_ua=true; }
    }
    if(!found)return null;
    let avg_v=vn>0?vsum/vn:null;
    return {present:1,capacity:wtot>0?int(wsum/wtot+0.5):null,status,
        volt:avg_v!=null?+sprintf('%.2f',avg_v/1000000.0):null,
        ua:has_ua?ua_sum:null,usb,history_ready:hist_ready};
};

export function power() {
    const base='/sys/class/power_supply';
    let model=board();
    if(model=='bixi') {
        let bp=bixi_power();
        if(bp)return bp;
    }
    let battery=null, usb=detect_external_usb(base);
    let names=['battery','sc27xx-fgu',...(fs.lsdir(ROOT+base) || [])], seen={};
    for(let name in names) {
        if(seen[name])continue; seen[name]=true;
        let p=base+'/'+name, kind=rd(p+'/type');
        if(model!='f50' && model!='v50' && !battery &&
           (name=='battery' || name=='sc27xx-fgu' || kind=='Battery') &&
           rd(p+'/present')!='0') {
            let raw=rd(p+'/capacity'), cap=whole(raw,/^[0-9]+$/)?+raw:null;
            if(cap!=null && cap>=0 && cap<=100)battery=p;
        }
    }
    let volts=battery?num(rd(battery+'/voltage_now')):null;
    let pst=battery?text(rd(battery+'/status')):null;
    let pua=battery?normalize_android_ua(num(rd(battery+'/current_now')), pst, usb):null;
    return {present:battery?1:0,capacity:battery?num(rd(battery+'/capacity')):null,
        status:pst,
        volt:volts!=null && volts>0?+sprintf('%.2f',volts/1000000.0):null,
        ua:pua,usb,history_ready:battery_history_ready()};
};

export function boot() {
    return {default:'linux', temporary:false, can_set_default:false};
};

function host_hotspot_clients(leases) {
    let hs=obj('/run/bixi-hotspot/status.json');
    if(type(hs)!='object' || type(hs.clients)!='array') return null;
    let rows=[], seen={};
    for(let c in hs.clients) {
        if(type(c)!='object') continue;
        let mac=lc(c.mac || '');
        if(!whole(mac,/^([0-9a-f]{2}:){5}[0-9a-f]{2}$/) || seen[mac]) continue;
        seen[mac]=true;
        let lease=leases[mac] || {};
        let sig=num(c.signal);
        if(sig!=null && sig>=0) sig=null;
        let conn=text(c.conn);
        if(!conn && num(c.connected_sec)!=null) conn=sprintf('%d min', int(num(c.connected_sec)/60));
        push(rows,{
            mac,
            host:text(c.host) || lease.host || null,
            ip:text(c.ip) || lease.ip || null,
            signal:sig,
            tx:text(c.tx),
            rx:text(c.rx),
            conn:conn
        });
    }
    return {rows, count:length(rows)};
}

function clients(dev,bus,leases) {
    let host_c=host_hotspot_clients(leases);
    if(host_c!=null) return host_c;
    if(!device(dev) || !exists('/sys/class/net/'+dev))return {rows:[],count:0};
    let dump=nl.request(nl.const.NL80211_CMD_GET_STATION,nl.const.NLM_F_DUMP,{dev}), rows=[], seen={};
    for(let s in dump || []) {
        let mac=lc(s.mac || '');
        if(!whole(mac,/^([0-9a-f]{2}:){5}[0-9a-f]{2}$/) || seen[mac])continue;
        seen[mac]=true;
        let i=s.sta_info || {}, lease=leases[mac] || {};
        let rate=(r)=>(r?.bitrate32 ?? r?.bitrate)!=null?sprintf('%g Mbit/s',(r.bitrate32 ?? r.bitrate)/10.0):null;
        let sig=(i.signal!=null && i.signal<0)?i.signal
            :(i.signal_avg!=null && i.signal_avg<0 && i.signal_avg>-95)?i.signal_avg
            :(i.ack_signal!=null && i.ack_signal<0)?i.ack_signal
            :(i.ack_signal_avg!=null && i.ack_signal_avg<0)?i.ack_signal_avg:null;
        push(rows,{mac,host:lease.host,ip:lease.ip,signal:sig,
            tx:rate(i.tx_bitrate),rx:rate(i.rx_bitrate),
            conn:i.connected_time!=null?sprintf('%d min',int(i.connected_time/60)):null});
    }
    if(!length(rows)) {
        let associated=call(bus,'hostapd.'+dev,'get_clients').clients;
        if(associated!=null && dump==null)dump=[];
        for(let mac in associated || {}) {
            mac=lc(mac);
            if(!whole(mac,/^([0-9a-f]{2}:){5}[0-9a-f]{2}$/))continue;
            let lease=leases[mac] || {};
            push(rows,{mac,host:lease.host,ip:lease.ip,signal:null,tx:null,rx:null,conn:null});
        }
    }
    return {rows,count:dump==null && !length(rows)?null:length(rows)};
};

export function conntrack() {
    let raw=rd('/proc/sys/net/netfilter/nf_conntrack_count');
    let scalar=whole(raw,/^[0-9]+$/)?+raw:null;
    if(scalar!=null)return scalar;
    fs.error();
    let table=fs.open(ROOT+'/proc/net/nf_conntrack','r');
    if(!table)return null;
    let count=0;
    while(true) {
        let chunk=table.read(4096);
        if(chunk==null || chunk=='')break;
        count+=length(split(chunk,'\n'))-1;
    }
    let error=fs.error(); table.close();
    return error?null:count;
};

function thermal_bucket(kind, labels) {
    if(labels[kind])return labels[kind];
    let k=lc(kind);
    if(match(k,/^(cpuss|cpu[-_0-9])/))return 'cpu';
    if(match(k,/^(mdmss|modem)/))return 'modem';
    if(match(k,/^(quiet-therm|xo-therm|skin-therm|board|shell_back)/))return 'board';
    if(match(k,/^(soc|aoss|nspss|gpuss)/))return 'soc';
    return null;
};

function bixi_wifi_status(cfg_dev) {
    let hs=obj('/run/bixi-hotspot/status.json');
    let hsc=obj('/tmp/unisoc-modem/hotspot.json');
    if(type(hs)!='object' && type(hsc)!='object') {
        if(!exists('/run/bixi-owrt/bridge.sock'))return null;
        return {
            available:true,enabled:false,pending:false,section:'bixi-hotspot',radio:null,
            error:null,up:false,ssid:null,channel:null,band:null,
            width:null,country:null,enc:'open',hidden:0,ip:null,
            device:null,hostapd_active:false
        };
    }
    hs=type(hs)=='object'?hs:{};
    hsc=type(hsc)=='object'?hsc:{};
    let active=hs.active===true || hs.active==1 || (hs.active==null && hsc.active===true);
    let band_raw=hs.band ?? hsc.band;
    let b=band_raw=='6ghz'?'6 GHz':band_raw=='a'?'5 GHz':band_raw=='bg'?'2.4 GHz':text(band_raw);
    let std_raw=hs.standard ?? hsc.standard;
    let std=std_raw?'Wi-Fi '+text(std_raw):null;
    let ch=text(hs.channel ?? hsc.channel);
    let country=text(hs.country ?? hsc.country);
    if(country=='00')country=null;
    return {
        available:true,enabled:active,pending:false,section:'bixi-hotspot',radio:std,
        error:null,up:active,ssid:text(hs.ssid ?? hsc.ssid),channel:ch,band:b,
        width:text(hs.width ?? hsc.width) || std,
        country:country,enc:text(hs.security ?? hsc.security) || 'open',
        hidden:(hs.hidden ?? hsc.hidden)?1:0,
        ip:text(hs.fixed_ip ?? hs.ip ?? hsc.ip),
        device:active?device(hs.iface ?? hsc.iface ?? cfg_dev):null,hostapd_active:active
    };
};

function find_usb_net_dev(cfg_usb) {
    for(let cand in [cfg_usb, 'rndis0', 'ncm0', 'usb0']) {
        let d=device(cand);
        if(d && exists('/sys/class/net/'+d)) return d;
    }
    return device(cfg_usb) || 'usb0';
}

function find_active_rmnet(rows4, rows6) {
    let best=null, best_score=-1;
    for(let p in fs.glob(ROOT+'/sys/class/net/rmnet_data*') || []) {
        let m=match(p,/\/([A-Za-z0-9_.:-]+)$/);
        if(!m)continue;
        let d=m[1];
        if(!iface_up(d))continue;
        let ip4=address(rows4,d,false), ip6=address(rows6,d,true);
        if(!ip4 && !ip6)continue;
        let rx=num(rd('/sys/class/net/'+d+'/statistics/rx_bytes')) || 0;
        let tx=num(rd('/sys/class/net/'+d+'/statistics/tx_bytes')) || 0;
        let sc=(ip4?1000:0)+(ip6?100:0)+(rx+tx>0?10:0);
        if(sc>best_score) { best_score=sc; best=d; }
    }
    return best;
}

export function info(slot) {
    const c=cursor(CONFIG), bus=connect(null,2), now=time();
    function cfg(k,d) { return c.get('unisoc_modem','main',k) || d; }
    let iface=cfg('data_interface','wan'), iface6=cfg('data_interface_v6','wan6');
    let wan=whole(iface,/^[A-Za-z0-9_]{1,32}$/)?call(bus,'network.interface.'+iface,'status'):{};
    let wan6=whole(iface6,/^[A-Za-z0-9_]{1,32}$/)?call(bus,'network.interface.'+iface6,'status'):{};
    let sim0_dev=device(cfg('sim0_device','rmnet_data0')) || 'rmnet_data0';
    let sim1_dev=device(cfg('sim1_device','rmnet_data1')) || 'rmnet_data1';
    let bixi_wan=obj('/tmp/unisoc-modem/wan.json') || {};
    let rows4=rt.request(rt.const.RTM_GETADDR,rt.const.NLM_F_DUMP,{family:rt.const.AF_INET});
    let rows6=rt.request(rt.const.RTM_GETADDR,rt.const.NLM_F_DUMP,{family:rt.const.AF_INET6});
    let def_rmnet=(type(bixi_wan.default_iface)=='string' && match(bixi_wan.default_iface,/^rmnet_data/))?bixi_wan.default_iface:null;
    let mobile=device(bixi_wan.iface || def_rmnet || wan.l3_device || wan.device || find_active_rmnet(rows4,rows6) || cfg('data_device','rmnet_data0'));
    let lan_cfg=device(cfg('lan_device','wlan0'));
    let usb=find_usb_net_dev(cfg('usb_device','usb0'));
    let bixi_wifi=bixi_wifi_status(cfg('wifi_device','wlan0'));
    let wifi=bixi_wifi || hotspot.status(c,call(bus,'network.wireless','status'),cfg('wifi_iface',null),cfg('wifi_device','wlan0'));
    let wd=bixi_wifi?(bixi_wifi.hostapd_active?device(bixi_wifi.device):null):device(wifi.device || cfg('wifi_device','wlan0'));
    let lan=wd || lan_cfg;
    let lease_file=exists('/run/bixi-hotspot/dnsmasq.leases')?'/run/bixi-hotspot/dnsmasq.leases':'/tmp/dhcp.leases';
    let leases=[], bymac={};
    for(let line in split(rd(lease_file),'\n')) {
        let f=split(trim(line),/[ \t]+/);
        if(length(f)<4)continue;
        let row={host:f[3]=='*'?null:text(f[3]),ip:text(f[2]),mac:text(f[1]),left:max(0,(num(f[0]) || 0)-now)};
        push(leases,row); bymac[lc(f[1])]=row;
    }
    let stations=(bixi_wifi && !bixi_wifi.hostapd_active)?{rows:[],count:0}:clients(wd,bus,bymac);
    let hapd=bixi_wifi?{status:bixi_wifi.hostapd_active?'ENABLED':'DISABLED'}:(wd?call(bus,'hostapd.'+wd,'get_status'):{});
    if(bus) bus.disconnect();
    let cpu=split(split(rd('/proc/stat'),'\n')[0],/[ \t]+/), total=0;
    for(let i=1;i<=8;i++)total+=num(cpu[i]) || 0;
    let freqs=[];
    for(let p in fs.glob(ROOT+'/sys/devices/system/cpu/cpufreq/policy*') || []) {
        if(fs.readfile(p+'/scaling_cur_freq')==null)continue;
        push(freqs,{cur:num(trim(fs.readfile(p+'/scaling_cur_freq') || '')),max:num(trim(fs.readfile(p+'/cpuinfo_max_freq') || ''))});
    }
    let mem={};
    for(let line in split(rd('/proc/meminfo'),'\n')) {
        let m=match(line,/^(MemTotal|MemAvailable):[ \t]+([0-9]+)/);
        if(m)mem[m[1]]=+m[2];
    }
    let temps={soc:null,cpu:null,modem:null,board:null,hottest:null};
    let labels={
        'soc-thmzone':'soc','apcpu0-thmzone':'cpu','nr0-thmzone':'modem','board-thmzone':'board',
        'cpuss':'cpu','cpu':'cpu','mdmss':'modem','quiet-therm':'board'
    };
    for(let z in fs.glob(ROOT+'/sys/class/thermal/thermal_zone*') || []) {
        let raw_t=num(trim(fs.readfile(z+'/temp') || '')), kind=trim(fs.readfile(z+'/type') || '');
        if(raw_t==null)continue;
        let t=raw_t>150 ? raw_t/1000.0 : raw_t;
        if(t<=1.0 || t>125.0)continue;
        t=+sprintf('%.1f',t);
        if(temps.hottest==null || t>temps.hottest)temps.hottest=t;
        let bucket=thermal_bucket(kind,labels);
        if(bucket && (temps[bucket]==null || t>temps[bucket]))temps[bucket]=t;
    }
    let vfs=statvfs(ROOT || '/'), storage={total_kb:null,used_kb:null,avail_kb:null};
    if(vfs?.frsize)storage={total_kb:vfs.blocks*vfs.frsize/1024,used_kb:(vfs.blocks-vfs.bfree)*vfs.frsize/1024,avail_kb:vfs.bavail*vfs.frsize/1024};
    let release=match(rd('/etc/openwrt_release'),/DISTRIB_DESCRIPTION='([^']*)'/);
    let kernel=rd('/proc/sys/kernel/osrelease'), fw=release?release[1]:'Linux '+kernel;
    let private_fw=obj('/etc/unisoc-ota/current.json')?.version || rd('/etc/mu300/image-version');
    if(private_fw)fw=private_fw+' ('+fw+')';
    let data_slot=cfg('data_sim','0')=='1'?'1':'0';
    let active_slot=(bixi_wan.active_slot==0 || bixi_wan.active_slot==1)
        ? (''+int(bixi_wan.active_slot))
        : (rd('/run/mu300-data-sim-actual') || data_slot);
    let mob_ip4=text(bixi_wan.ip4) ?? wan['ipv4-address']?.[0]?.address ?? (mobile ? address(rows4,mobile,false) : null);
    let mob_ip6=text(bixi_wan.ip6) ?? (mobile ? address(rows6,mobile,true) : null);
    let mob_net=net(mobile);
    let wan_up=0;
    if(bixi_wan.data_enabled===false || bixi_wan.data_state=='disabled') {
        wan_up=0;
    } else if(bixi_wan.data_state=='connected' || bixi_wan.up===true) {
        wan_up=1;
    } else {
        wan_up=(wan.up || mob_ip4 || (mob_net && mob_net.up))?1:0;
    }
    if(wan_up && !IS_ANDROID_HOST && bixi_wan.active_slot==null) {
        if(mobile==sim0_dev)active_slot='0';
        else if(mobile==sim1_dev)active_slot='1';
    }
    if(exists('/run/mu300/sim-active-unknown'))active_slot='';
    let viewing_other_slot=(slot in ['0','1'] && active_slot in ['0','1'] && slot!=active_slot);
    let traffic_slot=slot in ['0','1']?slot:active_slot in ['0','1']?active_slot:data_slot;
    let selection=apn.status(c,obj('/run/unisoc-apn-sim'+data_slot+'.json') || {}), selected_apn=null;
    if(!viewing_other_slot) {
        if(selection.ok && (slot==null || ''+selection.data_sim==slot) && selection.source in ['sim','auto','network','default'] &&
           type(selection.apn)=='string' && length(selection.apn)<=100 && !match(selection.apn,/[^A-Za-z0-9.-]/))
            selected_apn=selection.apn || '(SIM default)';
        if(!selected_apn && type(bixi_wan.apn)=='string' && length(bixi_wan.apn)>0)
            selected_apn=text(bixi_wan.apn);
    }
    let dns=[];
    if(!viewing_other_slot && wan_up) {
        for(let w in [wan,wan6])for(let ip in w['dns-server'] || [])if(index(dns,ip)<0)push(dns,ip);
        if(!length(dns) && type(bixi_wan.dns)=='array')
            for(let ip in bixi_wan.dns)if(type(ip)=='string' && ip!='' && index(dns,ip)<0)push(dns,ip);
        if(!length(dns))dns=resolv_dns();
    }
    let wan_uptime=(!viewing_other_slot && wan_up)
        ? (wan.uptime ?? ((num(bixi_wan.since)>0 && now>=num(bixi_wan.since))?(now-num(bixi_wan.since)):null))
        : null;
    let atd=false;
    for(let p in ['/run/mu300-at','/run/mu300-at4']) {
        let pid=rd(p+'/owner/pid');
        if(whole(pid,/^[1-9][0-9]*$/) && exists('/proc/'+pid) && fs.stat(ROOT+p+'/cmd')?.type=='fifo')atd=true;
    }
    let bridge_alive=exists('/run/bixi-owrt/bridge.sock');
    let urc=fs.stat(ROOT+'/run/mu300-at/urc/stty_nr0.log');
    let ht=replace(wifi.htmode || '',/[^0-9]/g,'');
    let width_str=wifi.width || (ht?ht+' MHz':null);
    let modem_alive=(atd || bridge_alive || (urc && now-urc.mtime<240))?1:0;
    let model_name=text(getenv('BIXI_HOST_MODEL') || rd('/tmp/sysinfo/model') || replace(rd('/proc/device-tree/model'),/\x00/g,'')) || 'Qualcomm Android Device';
    let lan_ip=(bixi_wifi && bixi_wifi.hostapd_active && bixi_wifi.ip) ? bixi_wifi.ip : address(rows4,lan,false);
    let data_paused=(bixi_wan.data_enabled===false || exists('/run/mu300-mobile-data-down'))?1:0;
    let slot_wan_up=(!viewing_other_slot && wan_up)?1:0;
    return {ts:now,uptime:int(rd('/proc/uptime')),host:text(c.get('system','@system[0]','hostname') || rd('/proc/sys/kernel/hostname')),
        model:model_name,fw,kernel,
        cpu:{n:length(filter(split(rd('/proc/cpuinfo'),'\n'),line=>!!match(line,/^processor[ \t]*:/))),total,idle:(num(cpu[4]) || 0)+(num(cpu[5]) || 0),freqs},
        mem:{total_kb:mem.MemTotal ?? null,avail_kb:mem.MemAvailable ?? null},storage,temps,power:power(),
        net:{mobile:mob_net,sipa_eth0:mob_net,rmnet_data0:net(sim0_dev),rmnet_data1:net(sim1_dev),brlan:net(lan),wlan0:net(wd),usb0:net(usb)},
        wan:{up:slot_wan_up,uptime:wan_uptime,proto:text(wan.proto || (bridge_alive?'qmi':null)),device:viewing_other_slot?null:mobile,apn:selected_apn,
            ip4:slot_wan_up?mob_ip4:null,ip6:slot_wan_up?mob_ip6:null,dns:text(join(', ',dns))},
        wifi:{available:wifi.available?1:0,enabled:wifi.enabled?1:0,pending:wifi.pending?1:0,section:text(wifi.section),radio:text(wifi.radio),
            error:text(wifi.error),up:wifi.up && hapd.status=='ENABLED' && exists('/sys/class/net/'+wd)?1:0,
            ssid:text(wifi.ssid),channel:text(wifi.channel),band:text(wifi.band),width:width_str,
            country:text(wifi.country),enc:wifi.enc || 'open',hidden:wifi.hidden ?? null,hostapd:hapd.status=='ENABLED'?1:0,
            clients:stations.rows,clients_n:stations.count},
        lan:{leases:length(leases),ip:lan_ip,list:leases},
        modem:{data_sim:active_slot in ['0','1']?int(active_slot):null,alive:modem_alive,atd:(atd || bridge_alive)?1:0,data_paused:data_paused,
            imeis:equipment(atd,cfg('sim_slots','2')),sims:map(['0','1'],n=>({slot:int(n),state:modem_alive?sim_state(n):'unknown'}))},
        boot:boot(),capabilities:{dualboot:executable('/opt/mu300/bin/mu300-next-boot')?1:0},
        conns:conntrack(),traffic:obj('/run/unisoc-modem-traffic/'+(traffic_slot=='1'?'sim1/':'')+'view.json')};
};

function age(path) { let s=fs.stat(ROOT+path); return s?.size>0?time()-s.mtime:-1; }
function owner(dir) {
    let pid=rd(dir+'/pid');
    return whole(pid,/^[1-9][0-9]*$/) && exists('/proc/'+pid) &&
        !!match(join(' ',split(rd('/proc/'+pid+'/cmdline'),'\x00')),/unisoc-modem\/cell|mu300-modemd|bixi-modemd/);
};

export function status(slot,cells) {
    let c=cursor(CONFIG);
    if(!(slot in ['0','1']) || (!IS_ANDROID_HOST && slot=='1' && c.get('unisoc_modem','main','sim_slots')!='2'))return {error:'SIM 卡槽不可用'};
    let dir='/tmp/unisoc-modem'+(slot=='1'?'/sim1':''), cage=age(dir+'/cell.json'), sage=age(dir+'/sig.json');
    let busy=exists('/run/unisoc-modem-lock-apply') || exists('/run/unisoc-data-sim-switch') || owner(dir+'/collect.lck');
    let fast=busy || owner(dir+'/fast.lck'), failed=false;
    let mode=cage<0 || cage>=5?'full':sage<0 || sage>=1?'fast':null;
    if(mode && !(mode=='full'?busy:fast)) {
        let sbus=connect(null,2);
        let r=sbus?.call('mu300.modem','collect',{slot,mode});
        if(sbus) sbus.disconnect();
        failed=!r?.started && !r?.busy;
        if(mode=='full' && (r?.started || r?.busy))busy=true;
    }
    return {info:cells?null:info(slot),cell:failed?{error:'Unable to read cellular status'}:obj(dir+'/cell.json'),
        sig:failed?{error:'Unable to read cellular status'}:obj(dir+'/sig.json'),cell_age:cage,sig_age:sage,refreshing:busy?1:0};
};

export function sms_head(slot) {
    let c=cursor(CONFIG);
    if(!(slot in ['0','1']) || (!IS_ANDROID_HOST && slot=='1' && c.get('unisoc_modem','main','sim_slots')!='2'))return {error:'SIM 卡槽不可用'};
    let cmd=c.get('unisoc_modem','main','sms_command') || '';
    let pool=rtrim(c.get('unisoc_modem','main','sms_pool') || '/etc/mu300/sms','/');
    if(pool=='/etc/unisoc-modem/sms')pool='/etc/mu300/sms';
    if(substr(pool,0,1)!='/' || match(pool,/[[:cntrl:]]/) || index(pool,'//')>=0 ||
       length(filter(split(pool,'/'),part=>part=='.' || part=='..')))
        return {error:'Invalid SMS pool'};
    let slot_pool=slot=='1'?pool+'/sim1':pool;
    let s=fs.stat(ROOT+slot_pool+'/msg');
    let out={source:slot_pool,next_id:num(rd(slot_pool+'/next_id')),count:length(filter(fs.lsdir(ROOT+slot_pool+'/msg') || [],f=>!!whole(f,/^[0-9]+$/))),mtime:s?.mtime ?? null};
    if(cmd && !match(cmd,/(^|\/)mu300-sms$/)) out.adapter=true;
    return out;
};
