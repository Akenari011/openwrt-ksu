#!/system/bin/sh
BASE="/data/adb/bixi_openwrt"
if [ -x "$BASE/bin/bixi-owrtd" ]; then
    "$BASE/bin/bixi-owrtd" stop >/dev/null 2>&1 || true
fi

# Clean up any host TTL mangle rules and nft flowtable created by bixi-owrtd
for ipt in /system/bin/iptables /system/bin/ip6tables iptables ip6tables; do
    if [ -x "$ipt" ] || command -v "$ipt" >/dev/null 2>&1; then
        "$ipt" -w 3 -t mangle -D POSTROUTING -j BIXI_OWRT_TTL >/dev/null 2>&1 || true
        "$ipt" -w 3 -t mangle -F BIXI_OWRT_TTL >/dev/null 2>&1 || true
        "$ipt" -w 3 -t mangle -X BIXI_OWRT_TTL >/dev/null 2>&1 || true
    fi
done
if [ -x /system/bin/settings ]; then
    if [ -f "$BASE/state/ttl.json" ] && grep -q '"enabled": *true' "$BASE/state/ttl.json" 2>/dev/null; then
        /system/bin/settings put global tether_offload_disabled 0 >/dev/null 2>&1 || true
    fi
fi
if command -v nft >/dev/null 2>&1; then
    nft delete table inet bixi_accel >/dev/null 2>&1 || true
fi

rm -rf "$BASE/run" "$BASE/bin" "$BASE/assets" "$BASE/cache" 2>/dev/null || true
