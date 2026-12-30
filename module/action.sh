#!/system/bin/sh
# Quick action button in SukiSU/KernelSU manager: bootstrap if uninitialized, else restart & show status.
BASE="/data/adb/bixi_openwrt"
BIN="$BASE/bin/bixi-owrtd"

[ -x "$BIN" ] || { echo "ERROR: $BIN missing"; exit 1; }

if [ ! -x "$BASE/rootfs/bin/busybox" ] || [ ! -x "$BASE/rootfs/usr/sbin/uhttpd" ] || [ ! -x "$BASE/rootfs/usr/libexec/bixi-container-init" ] || [ ! -d "$BASE/rootfs/www/luci-static/aurora" ]; then
    echo "=== Initializing OpenWrt 25.12.7 + Aurora 1.4.0 + OpenWrt-KSU ==="
    "$BIN" bootstrap
else
    echo "=== Restarting OpenWrt-KSU ==="
    "$BIN" restart
    "$BIN" status
fi
