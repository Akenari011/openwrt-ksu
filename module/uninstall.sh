#!/system/bin/sh
# Clean uninstaller for OpenWrt-KSU (runs only on explicit module removal, never on upgrade).
BASE="/data/adb/bixi_openwrt"
if [ -x "$BASE/bin/bixi-owrtd" ]; then
    "$BASE/bin/bixi-owrtd" stop >/dev/null 2>&1 || true
fi

# Fallback: remove any lingering fixed hotspot /32 alias if daemon died abnormally before uninstall
IP_BIN=""
for cand in /system/bin/ip ip; do
    if [ -x "$cand" ] || command -v "$cand" >/dev/null 2>&1; then
        IP_BIN="$cand"
        break
    fi
done
if [ -n "$IP_BIN" ] && [ -f "$BASE/state/config.json" ]; then
    FIXED_IP=$(sed -n 's/.*"fixed_lan_ip"[[:space:]]*:[[:space:]]*"\([0-9.]*\)".*/\1/p' "$BASE/state/config.json" 2>/dev/null | head -n1)
    if [ -n "$FIXED_IP" ]; then
        for dev in wlan2 swlan0 ap0; do
            "$IP_BIN" addr del "${FIXED_IP}/32" dev "$dev" >/dev/null 2>&1 || true
        done
    fi
fi

# Clean up any host TTL mangle rules and nft flowtable created by bixi-owrtd
for tool in iptables ip6tables; do
    bin="/system/bin/$tool"
    [ -x "$bin" ] || bin="$(command -v "$tool" 2>/dev/null || true)"
    if [ -n "$bin" ]; then
        "$bin" -w 3 -t mangle -D POSTROUTING -j BIXI_OWRT_TTL >/dev/null 2>&1 || true
        "$bin" -w 3 -t mangle -F BIXI_OWRT_TTL >/dev/null 2>&1 || true
        "$bin" -w 3 -t mangle -X BIXI_OWRT_TTL >/dev/null 2>&1 || true
    fi
done
if [ -x /system/bin/settings ]; then
    if [ -f "$BASE/state/ttl.json" ] && grep -q '"enabled":[[:space:]]*true' "$BASE/state/ttl.json" 2>/dev/null; then
        /system/bin/settings put global tether_offload_disabled 0 >/dev/null 2>&1 || true
    fi
fi
for nft_bin in /system/bin/nft /vendor/bin/nft nft; do
    if [ -x "$nft_bin" ] || command -v "$nft_bin" >/dev/null 2>&1; then
        "$nft_bin" delete table inet bixi_accel >/dev/null 2>&1 || true
        break
    fi
done

# Container ran inside an isolated mount namespace (MS_SLAVE), so $BASE has zero host mounts.
rm -rf "$BASE" 2>/dev/null || true
