#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MOD="$ROOT/module"
STAGE="$ROOT/.stage_overlay"
DIST="$ROOT/dist"
VERSION="$(grep -E '^version=' "$MOD/module.prop" | head -n1 | cut -d= -f2- | tr -d '\r\n')"
OUT_ZIP="$DIST/openwrt-ksu-${VERSION}.zip"

mkdir -p "$DIST"

echo "==> 1. Running Go vet/tests & cross-compiling ARM64 static bixi-owrtd..."
(
  cd "$ROOT/cmd/bixi-owrtd"
  go vet ./...
  go test -v -race ./...
  mkdir -p "$MOD/bin"
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o "$MOD/bin/bixi-owrtd" .
)

echo "==> 2. Staging self-contained luci-app-mu300 + bixi-overlay..."
rm -rf "$STAGE"
mkdir -p "$STAGE/www" "$STAGE/usr/lib/lua/luci/i18n"

cp -a "$ROOT/overlay/luci-app-mu300/htdocs/." "$STAGE/www/"
cp -a "$ROOT/overlay/luci-app-mu300/root/." "$STAGE/"
cp -a "$ROOT/overlay/luci-app-mu300/lmo/." "$STAGE/usr/lib/lua/luci/i18n/"

# Preserve pristine upstream device-usb before applying bixi wrapper
install -Dm0755 "$ROOT/overlay/luci-app-mu300/root/usr/libexec/unisoc-modem/device-usb" \
  "$STAGE/usr/libexec/unisoc-modem/device-usb.upstream"

# Apply complete bixi-overlay
cp -a "$ROOT/overlay/bixi-overlay/." "$STAGE/"

echo "==> 3. Applying Android KernelSU/SukiSU container enhancements..."
python3 - "$STAGE" <<'PY'
import pathlib, sys

stage = pathlib.Path(sys.argv[1])

# (A) bixi-container-init: support BIXI_OWRT_PORT, BIXI_OWRT_LAN_IP, rmnet_data0..3, higher uhttpd concurrency, and safe cleanup without PID_NS
init_p = stage / "usr/libexec/bixi-container-init"
txt = init_p.read_text(encoding="utf-8")

old_cleanup = """cleanup() {
    STOP=1
    for p in $PIDS; do
        kill "$p" 2>/dev/null || true
    done
    killall -TERM uhttpd rpcd ubusd ucode 2>/dev/null || true
    exit 0
}"""
new_cleanup = """cleanup() {
    STOP=1
    for p in $PIDS; do
        kill "$p" 2>/dev/null || true
    done
    if [ "${BIXI_OWRT_ANDROID_HOST:-0}" != "1" ]; then
        killall -TERM uhttpd rpcd ubusd ucode 2>/dev/null || true
    fi
    exit 0
}"""
assert old_cleanup in txt, "cleanup block mismatch"
txt = txt.replace(old_cleanup, new_cleanup, 1)

old_tr = """supervise traffic /usr/bin/env MU300_TRAFFIC_DEVICES='["rmnet_data0","rmnet_data1"]' /usr/bin/ucode -g 1000 /usr/libexec/unisoc-modem/traffic"""
new_tr = """supervise traffic /usr/bin/env MU300_TRAFFIC_DEVICES='["rmnet_data0","rmnet_data1","rmnet_data2","rmnet_data3"]' /usr/bin/ucode -g 1000 /usr/libexec/unisoc-modem/traffic"""
assert old_tr in txt, "traffic line mismatch"
txt = txt.replace(old_tr, new_tr, 1)

old_listen = """UHTTPD_LISTEN="-p 127.0.0.1:80"
if [ "${BIXI_OWRT_LISTEN_LAN:-0}" = "1" ] || [ "${BIXI_OWRT_LISTEN_LAN:-0}" = "10.42.0.1:80" ]; then
    has_lan_ip=0
    if command -v ip >/dev/null 2>&1; then
        if ip -4 -o addr show 2>/dev/null | grep -qE '^[0-9]+:[[:space:]]+(wlan|ap|uap)[^[:space:]]*[[:space:]]+inet 10\\.42\\.0\\.1/'; then
            has_lan_ip=1
        fi
    elif [ -r /proc/net/fib_trie ]; then
        if awk '/^Local:/{in_local=1; next} /^[A-Za-z]/{in_local=0} in_local && /\\|-- 10\\.42\\.0\\.1[[:space:]]*$/{hit=1; next} hit && /\\/32 host LOCAL/{found=1; exit 0} {hit=0} END{exit(found?0:1)}' /proc/net/fib_trie 2>/dev/null; then
            has_lan_ip=1
        fi
    fi
    if [ "$has_lan_ip" = "1" ]; then
        UHTTPD_LISTEN="$UHTTPD_LISTEN -p 10.42.0.1:80"
    fi
fi"""
new_listen = """OWRT_PORT="${BIXI_OWRT_PORT:-80}"
UHTTPD_LISTEN="-p 127.0.0.1:${OWRT_PORT}"
if [ "${BIXI_OWRT_LISTEN_LAN:-0}" = "1" ] && [ -n "${BIXI_OWRT_LAN_IP:-}" ]; then
    case "${BIXI_OWRT_LAN_IP}" in
        10.*|192.168.*|172.1[6-9].*|172.2[0-9].*|172.3[0-1].*)
            UHTTPD_LISTEN="$UHTTPD_LISTEN -p ${BIXI_OWRT_LAN_IP}:${OWRT_PORT}"
            ;;
    esac
elif [ "${BIXI_OWRT_LISTEN_LAN:-0}" = "1" ] || [ "${BIXI_OWRT_LISTEN_LAN:-0}" = "10.42.0.1:80" ]; then
    has_lan_ip=0
    if command -v ip >/dev/null 2>&1; then
        if ip -4 -o addr show 2>/dev/null | grep -qE '^[0-9]+:[[:space:]]+(wlan|ap|uap)[^[:space:]]*[[:space:]]+inet 10\\.42\\.0\\.1/'; then
            has_lan_ip=1
        fi
    elif [ -r /proc/net/fib_trie ]; then
        if awk '/^Local:/{in_local=1; next} /^[A-Za-z]/{in_local=0} in_local && /\\|-- 10\\.42\\.0\\.1[[:space:]]*$/{hit=1; next} hit && /\\/32 host LOCAL/{found=1; exit 0} {hit=0} END{exit(found?0:1)}' /proc/net/fib_trie 2>/dev/null; then
            has_lan_ip=1
        fi
    fi
    if [ "$has_lan_ip" = "1" ]; then
        UHTTPD_LISTEN="$UHTTPD_LISTEN -p 10.42.0.1:${OWRT_PORT}"
    fi
fi"""
assert old_listen in txt, "listen block mismatch"
txt = txt.replace(old_listen, new_listen, 1)
assert "-n 3 -N 100" in txt, "uhttpd concurrency flag mismatch"
txt = txt.replace("-n 3 -N 100", "-n 16 -N 100", 1)
init_p.write_text(txt, encoding="utf-8", newline="\n")

# (B) dash.uc: recognize Android bixi host, normalize Android battery discharge sign,
# prefer live bixi_wan.iface, and never scan STA wlan0 for hotspot clients when AP is inactive
dash_p = stage / "usr/share/ucode/mu300/dash.uc"
dtxt = dash_p.read_text(encoding="utf-8")

old_board = """    if(match(compat,/(^| )xiaomi,bixi( |$)/) ||
       exists('/sys/class/power_supply/bq27z561-0') ||
       exists('/sys/class/power_supply/xiaomi-mca-usb'))return 'bixi';"""
new_board = """    if(getenv('BIXI_OWRT_ANDROID_HOST')=='1' ||
       match(compat,/(^| )xiaomi,bixi( |$)/) ||
       exists('/sys/class/power_supply/bq27z561-0') ||
       exists('/sys/class/power_supply/xiaomi-mca-usb'))return 'bixi';"""
assert old_board in dtxt, "dash.uc board() mismatch"
dtxt = dtxt.replace(old_board, new_board, 1)

old_pwr = """    let volts=battery?num(rd(battery+'/voltage_now')):null;
    return {present:battery?1:0,capacity:battery?num(rd(battery+'/capacity')):null,
        status:battery?text(rd(battery+'/status')):null,
        volt:volts!=null && volts>0?+sprintf('%.2f',volts/1000000.0):null,
        ua:battery?num(rd(battery+'/current_now')):null,usb};"""
new_pwr = """    let volts=battery?num(rd(battery+'/voltage_now')):null;
    let pst=battery?text(rd(battery+'/status')):null;
    let pua=battery?num(rd(battery+'/current_now')):null;
    if(getenv('BIXI_OWRT_ANDROID_HOST')=='1' && pua!=null) {
        if(pst=='Discharging' && pua>0)pua=-pua;
        else if(pst=='Charging' && pua<0)pua=-pua;
    }
    return {present:battery?1:0,capacity:battery?num(rd(battery+'/capacity')):null,
        status:pst,
        volt:volts!=null && volts>0?+sprintf('%.2f',volts/1000000.0):null,
        ua:pua,usb};"""
assert old_pwr in dtxt, "dash.uc power() mismatch"
dtxt = dtxt.replace(old_pwr, new_pwr, 1)

old_bixi_wifi_dev = """        device:device(hs.iface ?? hsc.iface ?? cfg_dev),hostapd_active:active"""
new_bixi_wifi_dev = """        device:active?device(hs.iface ?? hsc.iface ?? cfg_dev):null,hostapd_active:active"""
assert old_bixi_wifi_dev in dtxt, "dash.uc bixi_wifi_status device mismatch"
dtxt = dtxt.replace(old_bixi_wifi_dev, new_bixi_wifi_dev, 1)

old_mob = """    let mobile=device(wan.l3_device || wan.device || cfg('data_device','rmnet_data0'));"""
new_mob = """    let bixi_wan_early=obj('/tmp/unisoc-modem/wan.json') || {};
    let mobile=device(wan.l3_device || wan.device || bixi_wan_early.iface || cfg('data_device','rmnet_data0'));"""
assert old_mob in dtxt, "dash.uc mobile mismatch"
dtxt = dtxt.replace(old_mob, new_mob, 1)

old_wd = """    let wd=device(wifi.device || cfg('wifi_device','wlan0'));"""
new_wd = """    let wd=bixi_wifi?(bixi_wifi.hostapd_active?device(bixi_wifi.device):null):device(wifi.device || cfg('wifi_device','wlan0'));"""
assert old_wd in dtxt, "dash.uc wd mismatch"
dtxt = dtxt.replace(old_wd, new_wd, 1)

old_sta = """    let stations=clients(wd,bus,bymac), hapd=bixi_wifi?{status:bixi_wifi.hostapd_active?'ENABLED':'DISABLED'}:(wd?call(bus,'hostapd.'+wd,'get_status'):{});"""
new_sta = """    let stations=(bixi_wifi && !bixi_wifi.hostapd_active)?{rows:[],count:0}:clients(wd,bus,bymac), hapd=bixi_wifi?{status:bixi_wifi.hostapd_active?'ENABLED':'DISABLED'}:(wd?call(bus,'hostapd.'+wd,'get_status'):{});"""
assert old_sta in dtxt, "dash.uc stations mismatch"
dtxt = dtxt.replace(old_sta, new_sta, 1)

dash_p.write_text(dtxt, encoding="utf-8", newline="\n")

# (C) battery-history.uc: normalize Android stock mca_business_battery discharge current sign
bh_p = stage / "usr/share/ucode/mu300/battery-history.uc"
btxt = bh_p.read_text(encoding="utf-8")
old_bh = """        let uv = int_of(path + '/voltage_now'), ua = int_of(path + '/current_now'), t = int_of(path + '/temp');
        if (uv != null && uv > 0) { vsum += uv; vn++; }"""
new_bh = """        let uv = int_of(path + '/voltage_now'), ua = int_of(path + '/current_now'), t = int_of(path + '/temp');
        if (getenv('BIXI_OWRT_ANDROID_HOST') == '1' && ua != null) {
            let bst = text(path + '/status');
            if (bst == 'Discharging' && ua > 0) ua = -ua;
            else if (bst == 'Charging' && ua < 0) ua = -ua;
        }
        if (uv != null && uv > 0) { vsum += uv; vn++; }"""
assert old_bh in btxt, "battery-history.uc read_cells mismatch"
btxt = btxt.replace(old_bh, new_bh, 1)
bh_p.write_text(btxt, encoding="utf-8", newline="\n")

# (D) bixi-modemd: honor explicit snap.is_5ga hint from host QMI/telephony in addition to NR-CA >= 2CC
md_p = stage / "usr/libexec/bixi-modemd"
mtxt = md_p.read_text(encoding="utf-8")
old_5ga = """        is_5ga: !!(nr && nr_ca),"""
new_5ga = """        is_5ga: !!(nr && (nr_ca || snap.is_5ga === true)),"""
assert old_5ga in mtxt, "bixi-modemd is_5ga mismatch"
mtxt = mtxt.replace(old_5ga, new_5ga, 1)
md_p.write_text(mtxt, encoding="utf-8", newline="\n")

# (E) unisoc-modem/lock: accept off-lte / off-nr cell unlock values from locks.js
lk_sh = stage / "usr/libexec/unisoc-modem/lock"
lktxt = lk_sh.read_text(encoding="utf-8")
old_lk_val = '""|auto|off|all|lte|nr) return 0 ;;'
new_lk_val = '""|auto|off|all|lte|nr|off-lte|off-nr) return 0 ;;'
assert old_lk_val in lktxt, "lock script cell validate mismatch"
lktxt = lktxt.replace(old_lk_val, new_lk_val, 1)
lk_sh.write_text(lktxt, encoding="utf-8", newline="\n")

# (F) locks.js: render active cell locks (#mud-lockedcells) with one-click unlock,
# add manual NR/LTE cell lock inputs, re-enable neighbor lock buttons, and fix 5G-A + CA display
ljs_p = stage / "www/luci-static/resources/view/mu300/locks.js"
ljtxt = ljs_p.read_text(encoding="utf-8")

old_lc_html = """  <div id="mud-lockedcells"></div>"""
new_lc_html = """  <div id="mud-lockedcells"></div>
  <div class="mud-ctl" style="margin:8px 0;display:flex;flex-wrap:wrap;gap:6px;align-items:center">
    <select class="mud-btn" id="mud-cell-rat" style="flex:0 0 88px;padding:6px 8px">
      <option value="nr">5G NR</option>
      <option value="lte">4G LTE</option>
    </select>
    <input class="mud-btn" id="mud-cell-arfcn" type="number" inputmode="numeric" placeholder="频点 ARFCN" style="flex:1 1 120px;min-width:110px;text-align:left;padding:6px 8px" />
    <input class="mud-btn" id="mud-cell-pci" type="number" inputmode="numeric" placeholder="PCI (NR可空)" style="flex:1 1 110px;min-width:100px;text-align:left;padding:6px 8px" />
    <button class="mud-btn" id="mud-cell-apply" style="flex:0 0 auto">锁定小区</button>
  </div>"""
assert old_lc_html in ljtxt, "locks.js lockedcells placeholder mismatch"
ljtxt = ljtxt.replace(old_lc_html, new_lc_html, 1)

old_reset_wire = """		this.Q('lock-reset').onclick = function() {
			apply('reset', 'auto', '清除当前 SIM 全部锁定', {
				btn: this, okText: '确认清除',
				title: M.translate('清除 SIM %s 的全部锁定？').replace('%s', Number(M.selectedSlot()) + 1),
				message: '恢复自动网络模式和全部支持频段并开启 EN-DC，仅清除当前卡的已保存锁定项。'
			});
		};"""
new_reset_wire = """		this.Q('lock-reset').onclick = function() {
			apply('reset', 'auto', '清除当前 SIM 全部锁定', {
				btn: this, noSfun: true, okText: '确认清除',
				title: M.translate('清除 SIM %s 的全部锁定？').replace('%s', Number(M.selectedSlot()) + 1),
				message: '恢复自动网络模式和全部支持频段、解除小区锁定并开启 EN-DC，仅清除当前卡的已保存锁定项。'
			});
		};

		/* 已锁定小区表的解锁按钮（委托） */
		var lcBox = this.Q('lockedcells');
		if (lcBox) lcBox.addEventListener('click', function(ev) {
			var btn = ev.target && ev.target.closest ? ev.target.closest('[data-unlock]') : ev.target;
			if (!btn || !btn.getAttribute || !btn.getAttribute('data-unlock')) return;
			var rat = btn.getAttribute('data-unlock');
			apply('cell', 'off-' + rat, '解除 ' + rat.toUpperCase() + ' 小区锁定', {
				btn: btn, noSfun: true, okText: '确认解锁',
				message: '将通过 QMI NAS 解除 ' + rat.toUpperCase() + ' 小区锁定，网络可能短暂重选。'
			});
		});

		/* 手动锁定 NR/LTE 小区或频点 */
		var cellApplyBtn = this.Q('cell-apply');
		if (cellApplyBtn) cellApplyBtn.onclick = function() {
			var rat = (self.Q('cell-rat') && self.Q('cell-rat').value) || 'nr';
			var arfcn = String((self.Q('cell-arfcn') && self.Q('cell-arfcn').value) || '').trim();
			var pci = String((self.Q('cell-pci') && self.Q('cell-pci').value) || '').trim();
			if (!/^[1-9][0-9]*$/.test(arfcn)) { self.note('请输入有效的频点 (ARFCN / EARFCN)', 'error'); return; }
			if (rat === 'lte' && !/^[0-9]+$/.test(pci)) { self.note('LTE 锁小区必须填写 PCI (0..503)', 'error'); return; }
			var key = rat === 'nr'
				? (pci !== '' ? ('nr:' + arfcn + ',' + pci) : ('nr:' + arfcn + ',any'))
				: ('lte:' + arfcn + ',' + pci);
			var desc = (rat === 'nr' ? 'NR ' : 'LTE ') + '频点 ' + arfcn + (pci !== '' ? (' · PCI ' + pci) : '（仅锁频点）');
			apply('cell', key, '小区锁定：' + desc, { btn: this, noSfun: true });
		};

		/* 邻区表逐行一键锁定（委托） */
		var nbBox = this.Q('neigh');
		if (nbBox) nbBox.addEventListener('click', function(ev) {
			var btn = ev.target && ev.target.closest ? ev.target.closest('[data-lock]') : ev.target;
			if (!btn || !btn.getAttribute || !btn.getAttribute('data-lock')) return;
			var key = btn.getAttribute('data-lock');
			apply('cell', key, '锁定小区 ' + key.replace(':', ' '), { btn: btn, noSfun: true });
		});"""
assert old_reset_wire in ljtxt, "locks.js lock-reset wire mismatch"
ljtxt = ljtxt.replace(old_reset_wire, new_reset_wire, 1)

old_nb_loading = """			self.loading('neighbor', !st.cell || !!st.cell.neigh_pending || !!st.refreshing,
				!!(st.cell && st.cell.error));"""
new_nb_loading = """			self.loading('neighbor', !st.cell || !st.cell.ts || !!st.cell.neigh_pending,
				!!(st.cell && st.cell.error));"""
assert old_nb_loading in ljtxt, "locks.js neighbor loading mismatch"
ljtxt = ljtxt.replace(old_nb_loading, new_nb_loading, 1)

old_paint_srv = """		var ratTxt = (c.nr && c.nr.band) ? ((c.lte && c.lte.band) ? (c['5ga'] ? '5G-A NSA' : '5G NSA') : (c['5ga'] ? '5G-A SA' : '5G SA')) : 'LTE';
		var sig = c.sig || {}, label = M.qLabel(sig.rsrp, sig.rsrq, sig.sinr);
		var operName = M.carrierName(c.operator);
		if (operName === '--' && c.ident && c.ident.imsi)
			operName = M.translate(M.PLMN_CN[c.ident.imsi.substring(0, 5)] || c.ident.imsi.substring(0, 5));
		this.Q('srv-rat').textContent = ratTxt + ' · ' + operName;
		this.Q('srv-rat').style.color = M.qCol(label);
		var rsrpEl = this.Q('srv-rsrp');
		rsrpEl.textContent = '--';
		if (sig.rsrp != null) { rsrpEl.innerHTML = sig.rsrp.toFixed(1) + '<small> dBm</small>'; rsrpEl.style.color = M.qCol(label); }
		this.Q('srv-chips').innerHTML =
			(sig.rsrq != null ? '<span class="mud-tag">RSRQ ' + sig.rsrq.toFixed(1) + '</span>' : '') +
			(sig.sinr != null ? '<span class="mud-tag">SINR ' + sig.sinr.toFixed(1) + '</span>' : '');
		var rows = [];
		if (c.nr && c.nr.band) rows.push([ 'NR 服务小区', 'n' + c.nr.band + ' · PCI ' + c.nr.pci + ' · ARFCN ' + c.nr.arfcn + (c.nr.bw_mhz ? ' · ' + c.nr.bw_mhz + ' MHz' : '') ]);
		if (c.lte && c.lte.band) rows.push([ 'LTE 锚点', 'B' + c.lte.band + ' · PCI ' + c.lte.pci + ' · EARFCN ' + c.lte.earfcn ]);
		e.innerHTML = rows.map(function(x) {
			return '<div class="mud-srvline"><span class="k">' + M.esc(M.translate(x[0])) + '</span><span class="v">' + M.esc(x[1]) + '</span></div>';
		}).join('');
		var nb = this.Q('neigh');
		if (nb) nb.innerHTML = M.neighborRows(this.neighborCell || c, []);
		/* Hide per-row cell lock buttons since QMI NAS cell locking is not supported on X80 */
		if (nb) Array.prototype.forEach.call(nb.querySelectorAll('[data-lock]'), function(btn) { btn.style.display = 'none'; });"""
new_paint_srv = """		var nr5g = (c.nr5g && typeof c.nr5g === 'object') ? c.nr5g : {};
		var is5ga = !!(c.nr && c.nr.band && (c['5ga'] || nr5g.is_5ga === true || nr5g.nr_ca === true || Number(nr5g.ca_count) >= 2));
		var ratTxt = (c.nr && c.nr.band) ? ((c.lte && c.lte.band) ? (is5ga ? '5G-A NSA' : '5G NSA') : (is5ga ? '5G-A SA' : '5G SA')) : 'LTE';
		var sig = c.sig || {}, label = M.qLabel(sig.rsrp, sig.rsrq, sig.sinr);
		var operName = M.carrierName(c.operator);
		if (operName === '--' && c.ident && c.ident.imsi)
			operName = M.translate(M.PLMN_CN[c.ident.imsi.substring(0, 5)] || c.ident.imsi.substring(0, 5));
		this.Q('srv-rat').textContent = ratTxt + (nr5g.ca_count >= 2 ? (' · ' + nr5g.ca_count + 'CC') : '') + ' · ' + operName;
		this.Q('srv-rat').style.color = M.qCol(label);
		var rsrpEl = this.Q('srv-rsrp');
		rsrpEl.textContent = '--';
		if (sig.rsrp != null) { rsrpEl.innerHTML = sig.rsrp.toFixed(1) + '<small> dBm</small>'; rsrpEl.style.color = M.qCol(label); }
		this.Q('srv-chips').innerHTML =
			(sig.rsrq != null ? '<span class="mud-tag">RSRQ ' + sig.rsrq.toFixed(1) + '</span>' : '') +
			(sig.sinr != null ? '<span class="mud-tag">SINR ' + sig.sinr.toFixed(1) + '</span>' : '') +
			(nr5g.ca_summary ? '<span class="mud-tag">' + M.esc(nr5g.ca_summary) + '</span>' : '');
		var rows = [];
		var nrCarriers = Array.isArray(nr5g.carriers) ? nr5g.carriers.filter(function(item) { return item && item.band; }) : [];
		if (nrCarriers.length > 0) {
			nrCarriers.forEach(function(item) {
				var segs = [ (item.band_name || ('n' + item.band)) ];
				if (item.bw_mhz != null) segs.push(item.bw_mhz + ' MHz');
				if (item.pci != null) segs.push('PCI ' + item.pci);
				if (item.arfcn != null) segs.push('ARFCN ' + item.arfcn);
				rows.push([ 'NR ' + (item.role || '载波'), segs.join(' · ') ]);
			});
		} else if (c.nr && c.nr.band) {
			rows.push([ 'NR 服务小区', 'n' + c.nr.band + (c.nr.pci != null ? ' · PCI ' + c.nr.pci : '') + (c.nr.arfcn != null ? ' · ARFCN ' + c.nr.arfcn : '') + (c.nr.bw_mhz ? ' · ' + c.nr.bw_mhz + ' MHz' : '') ]);
		}
		if (c.lte && c.lte.band) rows.push([ 'LTE 锚点', 'B' + c.lte.band + (c.lte.pci != null ? ' · PCI ' + c.lte.pci : '') + (c.lte.earfcn != null ? ' · EARFCN ' + c.lte.earfcn : '') + (c.lte.ca ? ' · ' + c.lte.ca : '') ]);
		e.innerHTML = rows.map(function(x) {
			return '<div class="mud-srvline"><span class="k">' + M.esc(M.translate(x[0])) + '</span><span class="v">' + M.esc(x[1]) + '</span></div>';
		}).join('');
		var nb = this.Q('neigh');
		if (nb) nb.innerHTML = M.neighborRows(this.neighborCell || c, (this.lastLock || {}).cells || []);"""
assert old_paint_srv in ljtxt, "locks.js paintServing mismatch"
ljtxt = ljtxt.replace(old_paint_srv, new_paint_srv, 1)

old_paint_caps = """		var caps = l.caps || {};
		[ 'nr', 'lte' ].forEach(function(rat) {"""
new_paint_caps = """		var caps = l.caps || {};
		/* 已锁定小区表：实时展示 QMI 读出的 NR / LTE 锁定小区与一键解锁 */
		var lc = self.Q('lockedcells');
		if (lc) {
			var cells = Array.isArray(l.cells) ? l.cells : [];
			var inferBand = function(rat, ch) {
				var n = Number(ch);
				if (!isFinite(n) || n <= 0) return '';
				if (rat === 'nr') {
					if (n >= 620000 && n <= 653333) return 'n78';
					if (n >= 499200 && n <= 537999) return 'n41';
					if (n >= 151600 && n <= 160600) return 'n28';
					if (n >= 422000 && n <= 434000) return 'n1';
					if (n >= 361000 && n <= 376000) return 'n3';
					if (n >= 173800 && n <= 178800) return 'n5';
					if (n >= 185000 && n <= 192000) return 'n8';
					if (n >= 693334 && n <= 733333) return 'n79';
				}
				return '';
			};
			lc.innerHTML = cells.length
				? '<div class="mud-note" style="margin:0 0 6px;color:var(--brand,var(--primary,#2f7bf6));font-weight:600">当前已锁定小区（QMI 实测生效中）</div>' +
					'<table class="mud-table" style="margin-bottom:8px"><thead><tr><th>制式/频段</th><th>频点</th><th>PCI</th><th></th></tr></thead><tbody>' +
					cells.map(function(k) {
						var parts = String(k).split(':'), rat = parts[0], fp = (parts[1] || '').split(',');
						var btag = inferBand(rat, fp[0]);
						var ratLabel = (rat === 'nr' ? '5G NR' : '4G LTE') + (btag ? ' · ' + btag : '');
						return '<tr><td>' + M.esc(ratLabel) + '</td><td>' + M.esc(fp[0] || '?') + '</td>' +
							'<td>' + M.esc((fp[1] === 'any' || fp[1] === '') ? '仅锁频点' : (fp[1] || '?')) + '</td>' +
							'<td><button type="button" class="mud-lockbtn on" data-unlock="' + M.esc(rat) + '">解锁 ' + (rat === 'nr' ? 'NR' : 'LTE') + '</button></td></tr>';
					}).join('') + '</tbody></table>'
				: '';
		}
		var nb2 = self.Q('neigh');
		if (nb2 && self.lastCell) nb2.innerHTML = M.neighborRows(self.neighborCell || self.lastCell, l.cells || []);
		[ 'nr', 'lte' ].forEach(function(rat) {"""
assert old_paint_caps in ljtxt, "locks.js paint caps mismatch"
ljtxt = ljtxt.replace(old_paint_caps, new_paint_caps, 1)

ljs_p.write_text(ljtxt, encoding="utf-8", newline="\n")

print("Android enhancements applied cleanly to bixi-container-init, dash.uc, battery-history.uc, bixi-modemd, lock, locks.js.")
PY

echo "==> 4. Setting exact permissions & packing overlay.tar.gz..."
chmod 0755 "$STAGE"/etc/init.d/* "$STAGE"/usr/libexec/rpcd/* "$STAGE"/usr/libexec/unisoc-modem/* 2>/dev/null || true
chmod 0755 \
  "$STAGE/usr/libexec/bixi-container-init" \
  "$STAGE/usr/libexec/bixi-modemd" \
  "$STAGE/usr/libexec/bixi-bridge-call" \
  "$STAGE/usr/libexec/bixi-sms" \
  "$STAGE/usr/libexec/bixi-usb-role" \
  "$STAGE/opt/mu300/bin/mu300-v50-sim" \
  "$STAGE/opt/mu300/bin/mu300-sim-radio" \
  "$STAGE/opt/mu300/bin/mu300-radio-allowed"
chmod 0644 "$STAGE"/usr/share/rpcd/ucode/*.uc "$STAGE"/usr/share/ucode/mu300/*.uc 2>/dev/null || true
chmod 0600 "$STAGE/etc/config/unisoc_apn" "$STAGE/etc/config/mu300-charge" 2>/dev/null || true

# Check shell & JS syntax on staged scripts
sh -n "$STAGE/usr/libexec/bixi-container-init"
sh -n "$STAGE/usr/libexec/unisoc-modem/lock"
node --check "$STAGE/www/luci-static/resources/view/mu300/locks.js"
for s in "$MOD/customize.sh" "$MOD/service.sh" "$MOD/action.sh" "$MOD/uninstall.sh"; do
  sh -n "$s"
done

mkdir -p "$MOD/assets/apks"
tar -C "$STAGE" -czf "$MOD/assets/overlay.tar.gz" .
cp -f "$ROOT/assets/apks/"*.apk "$MOD/assets/apks/"

echo "==> 5. Packing KernelSU/SukiSU module ZIP..."
rm -f "$OUT_ZIP"
python3 - "$MOD" "$OUT_ZIP" <<'PY'
import pathlib, sys, zipfile

mod = pathlib.Path(sys.argv[1])
out_zip = pathlib.Path(sys.argv[2])

with zipfile.ZipFile(out_zip, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=6) as zf:
    for p in sorted(mod.rglob("*")):
        if not p.is_file():
            continue
        rel = p.relative_to(mod).as_posix()
        assert not rel.startswith("system/"), f"FORBIDDEN system/ entry in module: {rel}"
        zi = zipfile.ZipInfo(rel)
        zi.compress_type = zipfile.ZIP_DEFLATED
        mode = p.stat().st_mode & 0o777
        zi.external_attr = (mode | 0o100000) << 16
        zf.writestr(zi, p.read_bytes())

print(f"Built {out_zip} ({out_zip.stat().st_size} bytes)")
with zipfile.ZipFile(out_zip, "r") as zf:
    for info in zf.infolist():
        print(f"  {info.filename:55s} {info.file_size:9d} B")
PY

sha256sum "$OUT_ZIP"
