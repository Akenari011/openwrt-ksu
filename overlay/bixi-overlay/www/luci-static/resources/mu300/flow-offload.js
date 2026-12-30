'use strict';
'require baseclass';
'require rpc';
'require mu300.common as M';

const getAccel=rpc.declare({object:'unisoc-network-performance',method:'get_accel',nobatch:true,expect:{}});
const applyAccel=rpc.declare({object:'unisoc-network-performance',method:'apply_accel',params:['key','value'],nobatch:true,expect:{}});
const getOffload=rpc.declare({object:'unisoc-network-performance',method:'get_offload',nobatch:true,expect:{}});
const applyOffload=rpc.declare({object:'unisoc-network-performance',method:'apply_offload',params:['enabled'],nobatch:true,expect:{}});

const words={
 '5G-A & Wi-Fi 7 硬件多核加速':['5G-A & Wi-Fi 7 Hardware Multi-Core Acceleration','5G-A ve Wi-Fi 7 Donanım Çok Çekirdekli Hızlandırma'],
 '刷新':['Refresh','Yenile'],
 '正在读取…':['Loading…','Yükleniyor…'],
 '正在应用…':['Applying…','Uygulanıyor…'],
 '转发加速运行中':['Flow acceleration active','Akış hızlandırma etkin'],
 'mihomo 避让暂停中':['Paused for mihomo proxy','mihomo için duraklatıldı'],
 '多核调优已启用':['Multi-core tuning enabled','Çok çekirdekli ayar etkin'],
 '未开启':['Disabled','Kapalı'],
 '已开启':['Enabled','Açık'],
 '已关闭':['Disabled','Kapalı'],
 '运行中':['Running','Çalışıyor'],
 '未运行':['Not running','Çalışmıyor'],
 '已因代理避让暂停':['Paused for proxy','Proxy için duraklatıldı'],
 '已应用并保存':['Applied and saved','Uygulandı ve kaydedildi'],
 'Oryon 中断与 RPS 分流':['Oryon IRQ & RPS steering','Oryon IRQ ve RPS yönlendirme'],
 'mihomo 超大核绑定（CPU6/7）':['mihomo prime-core pinning (CPU6/7)','mihomo büyük çekirdek bağlama (CPU6/7)'],
 '软件流量卸载（bixi_accel）':['Software flow offloading (bixi_accel)','Yazılımsal akış hızlandırma (bixi_accel)'],
 '检测到 mihomo 进程 / Meta TUN 接口，已自动暂停 bixi_accel 流量卸载以防绕过代理；代理退出后自动恢复。':['mihomo / Meta TUN detected: bixi_accel flow offloading is automatically paused to avoid bypassing proxy; resumes when proxy exits.','mihomo / Meta TUN algılandı: proxy atlamasını önlemek için bixi_accel otomatik duraklatıldı; proxy kapandığında devam eder.'],
 '当前检测到代理运行中；如开启软件流量卸载，将自动保持避让。':['Proxy is currently running; enabling software flow offloading will stay paused automatically until proxy exits.','Proxy şu anda çalışıyor; yazılımsal akış hızlandırma açıldığında proxy çıkana kadar otomatik bekler.'],
 '当前系统不提供流量卸载设置':['Flow offloading settings are unavailable on this system','Bu sistem akış hızlandırma ayarlarını sağlamıyor'],
 '无法读取流量卸载设置，请刷新重试':['Unable to read flow offloading settings; refresh to retry','Akış hızlandırma ayarları okunamadı; yenileyip tekrar deneyin'],
 '流量卸载设置无效':['Invalid flow offloading setting','Geçersiz akış hızlandırma ayarı'],
 '网络设置正在应用，请稍后重试':['Network settings are being applied; retry shortly','Ağ ayarları uygulanıyor; kısa süre sonra tekrar deneyin'],
 '无法保存流量卸载设置':['Unable to save flow offloading settings','Akış hızlandırma ayarları kaydedilemedi'],
 '防火墙重载失败，流量卸载未应用':['Firewall reload failed; flow offloading was not applied','Güvenlik duvarı yeniden yüklenemedi; akış hızlandırma uygulanmadı'],
 '恢复原设置未完成，请刷新核对实际状态':['Restoring the original settings was incomplete; refresh to check the actual state','Önceki ayarlara dönüş tamamlanamadı; gerçek durumu denetlemek için yenileyin'],
 '（降级模式：仅显示基础软件流量卸载）':['(Fallback mode: showing basic software flow offloading only)','(Yedek mod: yalnızca temel yazılımsal akış hızlandırma gösteriliyor)']
};

function t(text) {const lang=M.uiLanguage();return lang==='zh'?text:(words[text] || [text,text])[lang==='tr'?1:0];}
function node(tag,text,cls) {const e=document.createElement(tag);if(text!=null)e.textContent=t(text);if(cls)e.className=cls;return e;}

function failure(state) {
 const keys={
  offload_invalid:'流量卸载设置无效',
  network_invalid:'网络加速参数无效',
  offload_unsupported:'当前系统不提供流量卸载设置',
  network_unsupported:'当前内核不支持所选加速项',
  offload_busy:'网络设置正在应用，请稍后重试',
  network_busy:'网络设置正在应用，请稍后重试',
  offload_read_failed:'无法读取流量卸载设置，请刷新重试',
  offload_save_failed:'无法保存流量卸载设置',
  offload_apply_failed:'防火墙重载失败，流量卸载未应用',
  network_apply_failed:'内核未接受网络加速设置'
 };
 const base=t(keys[state && state.error] || (state && state.error) || '无法读取流量卸载设置，请刷新重试');
 const detail=state && state.detail ? (' ('+String(state.detail)+')') : '';
 return base+detail+(state && state.rollback===false?' · '+t('恢复原设置未完成，请刷新核对实际状态'):'');
}

function makeSwitchRow(labelId, labelText, switchId, detailId) {
 const wrap=node('div',null,'mud-accel-item');
 wrap.style.cssText='margin-top:10px;padding:10px 12px;border:1px solid var(--hairline,var(--border,#ddd));border-radius:10px';
 const row=node('div',null,'mud-r');
 row.style.cssText='margin:0;padding:0;border:0';
 const label=node('span',labelText,'mud-k');label.id=labelId;
 const toggle=node('button',null,'mud-btn mud-voice-switch');
 toggle.type='button';toggle.id=switchId;
 toggle.setAttribute('role','switch');
 toggle.setAttribute('aria-labelledby',labelId);
 toggle.setAttribute('aria-checked','false');
 const track=node('span',null,'mud-voice-track');track.setAttribute('aria-hidden','true');
 toggle.append(track);
 row.append(label,toggle);
 const detail=node('div',null,'mud-note');
 detail.id=detailId;
 detail.style.marginTop='6px';
 wrap.append(row,detail);
 return {wrap,label,toggle,detail};
}

return baseclass.extend({mount:function(root) {
 const section=node('div',null,'mud-flow-offload');
 section.style.cssText='margin-top:18px;padding-top:16px;border-top:1px solid var(--hairline,var(--border,#ddd))';

 const head=node('div',null,'mud-device-head');
 const titleWrap=node('div',null,null);
 titleWrap.style.cssText='display:flex;align-items:center;gap:8px;flex-wrap:wrap';
 const heading=node('h3','5G-A & Wi-Fi 7 硬件多核加速');
 heading.style.margin='0';
 const badge=node('span','--','mud-tag');badge.id='mud-accel-status-badge';
 titleWrap.append(heading,badge);
 const refresh=node('button','刷新','mud-btn');refresh.type='button';
 head.append(titleWrap,refresh);

 const devicesNote=node('div',null,'mud-note');
 devicesNote.id='mud-accel-devices';
 devicesNote.style.marginTop='6px';

 const banner=node('div',null,'mud-note');
 banner.id='mud-accel-mihomo-banner';
 banner.hidden=true;
 banner.style.cssText='margin-top:10px;padding:10px 12px;border-radius:8px;border:1px solid #d99b26;background:rgba(217,155,38,0.12)';

 const irqItem=makeSwitchRow('mud-accel-irq-label','Oryon 中断与 RPS 分流','mud-accel-irq-switch','mud-accel-irq-detail');
 const bigcoreItem=makeSwitchRow('mud-accel-bigcore-label','mihomo 超大核绑定（CPU6/7）','mud-accel-bigcore-switch','mud-accel-bigcore-detail');
 const flowItem=makeSwitchRow('mud-flow-offload-label','软件流量卸载（bixi_accel）','mud-flow-offload-switch','mud-flow-offload-detail');

 const result=node('div',null,'mud-note');
 result.style.marginTop='10px';
 result.setAttribute('role','status');
 result.setAttribute('aria-live','polite');
 const spinner=node('i',null,'mud-spin'), current=node('span','正在读取…');
 result.append(spinner,current);

 section.append(head,devicesNote,irqItem.wrap,bigcoreItem.wrap,banner,flowItem.wrap,result);
 root.append(section);

 let state=null,busy=false,disposed=false,accelMode=true;
 const writable=typeof L.hasViewPermission!=='function' || L.hasViewPermission();

 function setSwitch(btn, on) {
  btn.classList.toggle('on',!!on);
  btn.setAttribute('aria-checked',String(!!on));
 }

 function disable() {
  const locked=busy || !writable || !state || !state.supported;
  const flowUnsupported=state && state.flow_offload_supported===false;
  flowItem.toggle.disabled=locked || flowUnsupported;
  irqItem.toggle.disabled=locked || !accelMode;
  bigcoreItem.toggle.disabled=locked || !accelMode;
  refresh.disabled=busy;
  spinner.hidden=!busy;
  spinner.style.display=busy?'inline-block':'none';
  section.setAttribute('aria-busy',String(busy));
 }

 function paint(value) {
  if(!value || !value.ok || typeof value.supported!=='boolean') throw Error('invalid accel reply');
  state=value;
  const flowSupported=value.flow_offload_supported!==false;
  const flowOn=flowSupported && (typeof value.flow_offload==='boolean'?value.flow_offload:!!value.enabled);
  const irqOn=!!value.irq_rps;
  const bigOn=!!value.mihomo_bigcore;
  const flowActive=flowSupported && !!value.flow_active;
  const flowPaused=flowSupported && !!value.flow_paused_for_mihomo;
  const mihomoOn=!!value.mihomo_active;
  const metaOn=!!value.meta_present;

  irqItem.wrap.hidden=!accelMode;
  bigcoreItem.wrap.hidden=!accelMode;

  setSwitch(irqItem.toggle, irqOn);
  setSwitch(bigcoreItem.toggle, bigOn);
  setSwitch(flowItem.toggle, flowOn);

  // Status badge
  if(flowPaused) {
   badge.textContent=t('多核加速可用 · 流卸载避让暂停');
  } else if(flowActive) {
   badge.textContent=t('转发加速运行中');
  } else if(accelMode && (irqOn || bigOn)) {
   badge.textContent=t('多核调优已启用');
  } else if(!flowSupported) {
   badge.textContent=t('高通 IPA 硬件通道');
  } else {
   badge.textContent=t('未开启');
  }

  const devs=Array.isArray(value.flow_devices) && value.flow_devices.length ? value.flow_devices.join(' · ') : 'rmnet_data0 · rmnet_data1 · wlan0';
  devicesNote.textContent='加速接口：'+devs+(accelMode?'（前两项可随时与代理同开提速）':' '+t('（降级模式：仅显示基础软件流量卸载）'));

  // Mihomo avoidance banner (only shown when nft flowtable is supported)
  if(flowSupported && flowPaused) {
   banner.hidden=false;
   banner.style.borderColor='#d99b26';
   banner.style.background='rgba(217,155,38,0.14)';
   banner.textContent=t('检测到 mihomo 进程 / Meta TUN 接口：上方「中断分流」与「超大核绑定」正常加速代理；仅下方 bixi_accel 软件流量卸载自动暂停以防绕过代理（代理退出后自动恢复）。');
  } else if(flowSupported && (mihomoOn || metaOn)) {
   banner.hidden=false;
   banner.style.borderColor='var(--hairline,var(--border,#888))';
   banner.style.background='rgba(127,127,127,0.08)';
   banner.textContent=t('当前代理运行中：上方「中断与 RPS 分流」与「mihomo 超大核绑定」可正常开启为代理加速；仅下方「软件流量卸载」开启后会自动避让代理。');
  } else {
   banner.hidden=true;
   banner.textContent='';
  }

  // IRQ/RPS detail
  const masks=value.irq_masks || {};
  let irqText='多核 RPS 接收分流 ('+(masks.rps||'0x3f')+') · 热点队列 XPS 发送亲和 ('+(masks.xps_wlan||'0x10')+')';
  if(value.irq_rps_status && typeof value.irq_rps_status==='object') {
   const st=value.irq_rps_status;
   const rpsDevs=Array.isArray(st.rps_devices)?st.rps_devices.length:0;
   irqText+=' ｜ 实测: RPS '+rpsDevs+' 接口 · XPS '+(st.xps_queues??0)+' 队列';
   if(Array.isArray(st.errors) && st.errors.length) irqText+=' · 告警: '+st.errors.join('; ');
  }
  irqText+=irqOn?'。已启用；关闭后将于下次重启恢复系统默认调度。':'。当前未启用；开启后将自动为蜂窝与热点接口分配多核软中断。';
  irqItem.detail.textContent=irqText;

  // mihomo bigcore detail
  let bigText='代理进程状态：'+t(mihomoOn?'运行中':'未运行');
  if(value.mihomo_pids!=null || value.mihomo_affinity_applied!=null) {
   bigText+=' · 已绑定 '+(value.mihomo_affinity_applied??0)+'/'+(value.mihomo_pids??0)+' PID (CPU6/7)';
  }
  bigText+='。后台巡检会自动捕获重启后的 mihomo 进程并绑定至超大核。';
  bigcoreItem.detail.textContent=bigText;

  // flow offload detail
  if(!flowSupported) {
   flowItem.detail.textContent='当前 Android GKI 内核未启用 nftables flowtable 模块，蜂窝与 Wi-Fi 转发默认由高通 IPA / eBPF 硬件通道自动加速，无需软件流卸载。';
  } else {
   const flowStateText=flowPaused?t('已因代理避让暂停'):(flowActive?t('运行中'):(flowOn?t('已开启'):t('已关闭')));
   let flowText='当前运行态：'+flowStateText+'（仅加速物理网卡，永不旁路 Meta TUN）。';
   if(value.flow_error) flowText+=' 错误：'+String(value.flow_error);
   flowItem.detail.textContent=flowText;
  }

  current.textContent=!value.supported?t('当前系统不提供流量卸载设置'):badge.textContent;
  disable();
 }

 async function fetchState() {
  if(accelMode) {
   try {
    const v=await getAccel();
    if(v && v.ok) return v;
    if(v && v.error==='network_invalid') accelMode=false;
    else return v;
   } catch(_) {
    accelMode=false;
   }
  }
  return await getOffload();
 }

 async function reload() {
  if(disposed || busy)return;busy=true;disable();current.textContent=t('正在读取…');
  try {
   const value=await fetchState();if(disposed)return;
   if(!value || !value.ok)throw Object.assign(Error(failure(value)),{localized:true});
   paint(value);
  } catch(e) {
   if(!disposed){state=null;current.textContent=e.localized?e.message:t('无法读取流量卸载设置，请刷新重试');}
  } finally {busy=false;if(!disposed)disable();}
 }

 async function toggleKey(key, wanted, offNotice) {
  if(disposed || busy || !writable || !state || !state.supported)return;
  busy=true;disable();current.textContent=t('正在应用…');
  try {
   const value=(accelMode)?await applyAccel(key, wanted):await applyOffload(wanted);
   if(disposed)return;
   if(!value || !value.ok)throw Object.assign(Error(failure(value)),{localized:true});
   paint(value);
   current.textContent=(!wanted && offNotice)?(t('已应用并保存')+' · '+offNotice):t('已应用并保存');
  } catch(e) {
   if(disposed)return;
   const text=e.localized?e.message:t('无法读取流量卸载设置，请刷新重试');
   state=null;
   try {const value=await fetchState();if(!disposed && value && value.ok)paint(value);}catch(_){}
   if(!disposed)current.textContent=text;
  } finally {busy=false;if(!disposed)disable();}
 }

 irqItem.toggle.onclick=()=>toggleKey('irq_rps', !(state && state.irq_rps), '关闭后将于下次重启恢复系统默认调度');
 bigcoreItem.toggle.onclick=()=>toggleKey('mihomo_bigcore', !(state && state.mihomo_bigcore), '关闭后将在重启 mihomo 或设备后恢复默认核心调度');
 flowItem.toggle.onclick=()=>{
  const curFlow=state ? (typeof state.flow_offload==='boolean'?state.flow_offload:!!state.enabled) : false;
  return toggleKey('flow_offload', !curFlow, '');
 };
 refresh.onclick=reload;
 reload();
 return {dispose:()=>{disposed=true;}};
}});
