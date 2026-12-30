#!/system/bin/sh
# Quick action button in SukiSU manager: bootstrap if uninitialized, else print status / restart.
BASE="/data/adb/bixi_openwrt"
BIN="$BASE/bin/bixi-owrtd"

[ -x "$BIN" ] || { echo "ERROR: $BIN missing"; exit 1; }

if [ ! -x "$BASE/rootfs/usr/libexec/bixi-container-init" ] || [ ! -d "$BASE/rootfs/www/luci-static/aurora" ]; then
    echo "=== Initializing OpenWrt 25.12.7 + Aurora 1.4.0 + bixi-openwrt ==="
    "$BIN" bootstrap
else
    echo "=== Restarting Bixi OpenWrt ==="
    "$BIN" restart
    "$BIN" status
fi
