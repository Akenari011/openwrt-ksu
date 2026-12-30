#!/system/bin/sh
BASE="/data/adb/bixi_openwrt"
if [ -x "$BASE/bin/bixi-owrtd" ]; then
    "$BASE/bin/bixi-owrtd" stop >/dev/null 2>&1 || true
fi
rm -rf "$BASE/run" "$BASE/bin" "$BASE/assets" "$BASE/cache" 2>/dev/null || true
