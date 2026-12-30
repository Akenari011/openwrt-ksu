#!/system/bin/sh
BASE="/data/adb/bixi_openwrt"
if [ -x "$BASE/bin/bixi-owrtd" ]; then
    "$BASE/bin/bixi-owrtd" stop >/dev/null 2>&1 || true
fi

# Clean up any host TTL mangle rules and nft flowtable created by bixi-owrtd
for ipt in iptables ip6tables; do
    if command -v "$ipt" >/dev/null 2>&1; then
        "$ipt" -t mangle -D POSTROUTING -j BIXI_OWRT_TTL >/dev/null 2>&1 || true
        "$ipt" -t mangle -F BIXI_OWRT_TTL >/dev/null 2>&1 || true
        "$ipt" -t mangle -X BIXI_OWRT_TTL >/dev/null 2>&1 || true
    fi
done
if command -v nft >/dev/null 2>&1; then
    nft delete table inet bixi_accel >/dev/null 2>&1 || true
fi

rm -rf "$BASE/run" "$BASE/bin" "$BASE/assets" "$BASE/cache" 2>/dev/null || true
