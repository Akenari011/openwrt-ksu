// Shared, read-only alert projection and native uhttpd/ubus SSE endpoint.
// Accounting and policy retain ownership of sampling, persistence and WAN control.
// Require the match to cover the input: newer ucode may treat ^/$ as line anchors.
function whole(s, re) { let m = match(s, re); return m && m[0] === '' + s ? m : null; }

import * as fs from 'fs';
import * as uci from 'uci';
import * as uloop from 'uloop';
import * as core from './traffic-core.uc';
import * as policy from './traffic-policy.uc';

function amount(v) { return type(v) in ['int','double'] && v>=0 && v<=1e17; }

export function project(s,quota,runtime,wan,slot,now) {
    if (!(slot in [0,1]) || s?.slot!==slot || s.clock_ok!==true || s.mapping_error ||
        !amount(s.cycle_used) || !amount(s.monthly_limit) || !amount(s.today_used) ||
        !amount(s.daily_limit) || !whole(s.cycle_start || '',/^\d{4}-\d{2}-\d{2}$/) ||
        !whole(s.cycle_end || '',/^\d{4}-\d{2}-\d{2}$/)) return {available:false};
    let enabled=quota?.enabled===true && amount(quota.limit_gb) && quota.limit_gb>0;
    let cutoff=enabled && policy.exceeded(quota,s)===true;
    let blocked=cutoff && !runtime?.error && runtime?.active_slot===slot && runtime.blocked===true &&
        wan?.up===false && wan.pending===false && wan.autostart===false;
    let cycle=s.monthly_limit>0 && s.cycle_used>=s.monthly_limit;
    let daily=s.daily_limit>0 && s.today_used>=s.daily_limit;
    let kind=cutoff ? (blocked?'cutoff':'pending') : cycle || daily ? 'notice' : null;
    let key=kind ? join(':',[slot,cutoff?'cutoff':cycle?'cycle':'day',
        !cutoff && !cycle ? core.day_key(now) : s.cycle_start,
        int(cutoff?quota.limit_gb*1e9:cycle?s.monthly_limit:s.daily_limit),kind,
        enabled?int(quota.limit_gb*1e9):0]) : null;
    return {available:true,slot,notice:kind ? {key,kind,slot,daily:!cutoff && !cycle && daily,
        used:int(!cutoff && !cycle && daily?s.today_used:s.cycle_used),
        limit:int(cutoff?quota.limit_gb*1e9:cycle?s.monthly_limit:s.daily_limit),
        plan:s.plan_name || '',cycle_start:s.cycle_start,cycle_end:s.cycle_end,
        cutoff_enabled:enabled,cutoff_limit:enabled?int(quota.limit_gb*1e9):0} : null};
};

export function active_slot() {
    const WAN_JSON=getenv('MU300_WAN_JSON') || '/tmp/unisoc-modem/wan.json';
    try {
        let wan=json(fs.readfile(WAN_JSON) || '{}') || {};
        if (wan.active_slot==0 || wan.active_slot==1) return int(wan.active_slot);
    } catch(e) {}
    for (let path in ['/run/mu300-data-sim-actual', getenv('MU300_TRAFFIC_CARD') || '/sys/module/sipc_wwan/parameters/card']) {
        let value=trim(fs.readfile(path) || '');
        if (value in ['0','1']) return int(value);
    }
    let value=uci.cursor().get('unisoc_modem','main','data_sim');
    return value in ['0','1']?int(value):null;
};

function parse_flags(fl) {
    if (!fl) return null;
    if (whole(fl, /^0[xX][0-9a-fA-F]+$/)) return int(fl, 16);
    if (whole(fl, /^[0-9]+$/)) return int(fl, 10);
    return null;
}

function wan_status(iface,slot) {
    const NET=getenv('MU300_TRAFFIC_SYS') || '/sys/class/net';
    const WAN_JSON=getenv('MU300_WAN_JSON') || '/tmp/unisoc-modem/wan.json';
    let wan={};
    try { wan=json(fs.readfile(WAN_JSON) || '{}') || {}; } catch(e) {}
    let cfg=uci.cursor(), dev='', devslot=slot in [0,1] ? ''+slot : '0';
    let def_rmnet=(type(wan.default_iface)=='string' && match(wan.default_iface,/^rmnet_data/))?wan.default_iface:null;
    for (let cand in [wan.iface, def_rmnet, cfg.get('unisoc_modem','main','sim'+devslot+'_device'), cfg.get('unisoc_modem','main','data_device'), 'rmnet_data'+devslot]) {
        if (type(cand)=='string' && cand && cand!='wan' && whole(cand,/^[a-zA-Z0-9_.:-]{1,15}$/) && fs.stat(NET+'/'+cand)) { dev=cand; break; }
    }
    let link_up=false;
    if (dev) {
        let v=parse_flags(trim(fs.readfile(NET+'/'+dev+'/flags') || ''));
        if (v!=null) link_up=(v & 1)!=0;
        if (!link_up) {
            let oper=trim(fs.readfile(NET+'/'+dev+'/operstate') || '');
            let carrier=trim(fs.readfile(NET+'/'+dev+'/carrier') || '');
            link_up=(oper=='up' || oper=='unknown' || carrier=='1');
        }
    }
    if (wan.data_enabled===false || wan.data_state=='disabled') link_up=false;
    else if (wan.data_state=='connected' || wan.up===true) link_up=true;
    let up=!!link_up && wan.data_enabled!==false;
    let autostart=(wan.data_enabled!==false && wan.data_state!='disabled');
    return {up:up, pending:false, autostart:autostart, l3_device:dev, device:dev};
}

export function attach(bus,name,status,active) {
    const base=getenv('MU300_TRAFFIC_DIR') || '/etc/unisoc-modem/traffic';
    const run=getenv('MU300_TRAFFIC_RUN') || '/run/unisoc-modem-traffic';
    const boot=trim(fs.readfile('/proc/sys/kernel/random/boot_id') || '');
    const event_id=trim(fs.readfile('/proc/sys/kernel/random/uuid') || '') || boot+':'+time();
    let object, revision=0, lease_active=false, lease;
    function read(path) { let text=fs.readfile(path); if (text==null) return {}; try { return json(text); } catch(e) { return {}; } }
    function snapshot() {
        let generation=revision, slot=active(), state;
        try {
            if (fs.stat('/run/unisoc-data-sim-switch')) return {available:false,boot,event_id,revision};
            let s=status(slot), settings=read(base+'/policy.json'), runtime=read(run+'/policy-status.json');
            let wan={};
            if (settings?.slots?.[''+slot]?.enabled && policy.exceeded(settings.slots[''+slot],s)===true) {
                let cfg=uci.cursor(), iface=cfg.get('unisoc_modem','main','data_interface') || 'wan';
                wan=wan_status(iface,slot);
            }
            state=project(s,settings?.slots?.[''+slot],runtime,wan,slot,time());
            if (generation!=revision || active()!==slot) state={available:false};
        } catch(e) { state={available:false}; }
        state.boot=boot;
        state.event_id=event_id;state.revision=revision;
        return state;
    }
    const notify=uloop.timer(-1,()=>{
        if (object?.subscribed()) object.notify('update',snapshot());
    });
    function changed() { revision++; if (object?.subscribed())notify.set(1); }
    function subscriptions() {
        if (object.subscribed()) {
            if (!lease_active) {lease.set(30000);lease_active=true;}
            changed();
        } else {notify.cancel();lease.cancel();lease_active=false;}
    }
    function publish() { object=bus.publish(name+'-alerts',{get:{call:snapshot}},subscriptions); }
    lease=uloop.timer(-1,()=>{
        object.remove();lease_active=false;publish();
    });
    publish();
    const events=bus.listener(name,changed);
    const network=bus.listener('network.interface',changed);
    const sim=bus.listener('mu300.sim-state',()=>{
        revision++;
        if(object?.subscribed())object.notify('update',{available:false,boot,event_id,revision});
        changed();
    });
    return {changed,object,events,network,sim,notify,lease};
};
