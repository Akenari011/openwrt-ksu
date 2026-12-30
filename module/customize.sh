#!/system/bin/sh
# SukiSU / KernelSU / Magisk installer for OpenWrt-KSU (Qualcomm Android Containerized OpenWrt)
SKIPUNZIP=0

if [ "$ARCH" != "arm64" ]; then
    abort "! OpenWrt-KSU requires an arm64 (aarch64) device."
fi

BASE="/data/adb/bixi_openwrt"
ui_print "- Installing OpenWrt-KSU (OpenWrt 25.12.7 + Aurora 1.4.0 + QMI Native Bridge)"
ui_print "- Staging runtime binary and bundled assets into $BASE ..."

# Stop running instance cleanly before updating binary/assets
if [ -x "$BASE/bin/bixi-owrtd" ]; then
    ui_print "- Stopping existing bixi-owrtd before upgrade..."
    "$BASE/bin/bixi-owrtd" stop >/dev/null 2>&1 || true
fi

mkdir -p "$BASE/bin" "$BASE/assets/apks" "$BASE/state" "$BASE/run/hotspot" "$BASE/cache"
chmod 0750 "$BASE" "$BASE/run" "$BASE/state"

# Remove existing binaries before copying to avoid ETXTBSY if an old instance lingered
rm -f "$BASE/bin/bixi-owrtd" "$BASE/bin/bixi-lpac" 2>/dev/null || true
cp -f "$MODPATH/bin/bixi-owrtd" "$BASE/bin/bixi-owrtd"
chmod 0755 "$BASE/bin/bixi-owrtd"
if [ -f "$MODPATH/bin/bixi-lpac" ]; then
    cp -f "$MODPATH/bin/bixi-lpac" "$BASE/bin/bixi-lpac"
    chmod 0755 "$BASE/bin/bixi-lpac"
fi

cp -f "$MODPATH/assets/overlay.tar.gz" "$BASE/assets/overlay.tar.gz"
chmod 0644 "$BASE/assets/overlay.tar.gz"

rm -f "$BASE/assets/apks/"*.apk 2>/dev/null || true
cp -f "$MODPATH/assets/apks/"*.apk "$BASE/assets/apks/"
chmod 0644 "$BASE/assets/apks/"*.apk

# Keep module directory clean (zero system/ files!)
set_perm_recursive "$MODPATH" 0 0 0755 0644
set_perm "$MODPATH/service.sh" 0 0 0755
set_perm "$MODPATH/action.sh" 0 0 0755
set_perm "$MODPATH/uninstall.sh" 0 0 0755
set_perm "$MODPATH/bin/bixi-owrtd" 0 0 0755
[ -f "$MODPATH/bin/bixi-lpac" ] && set_perm "$MODPATH/bin/bixi-lpac" 0 0 0755

if [ -x "$BASE/rootfs/bin/busybox" ] && [ -x "$BASE/rootfs/usr/sbin/uhttpd" ] && [ -x "$BASE/rootfs/usr/libexec/bixi-container-init" ] && [ -d "$BASE/rootfs/www/luci-static/aurora" ]; then
    ui_print "- Existing OpenWrt rootfs detected; refreshing overlay offline in-place (configs preserved)..."
    "$BASE/bin/bixi-owrtd" bootstrap --no-start --offline || ui_print "! Overlay refresh deferred; run bootstrap after reboot."
else
    ui_print "- Base assets staged! After reboot:"
    ui_print "  1. Tap 'Open' on OpenWrt-KSU in SukiSU/KernelSU -> tap 'One-Click Initialize'"
    ui_print "  2. Or run in root shell: $BASE/bin/bixi-owrtd bootstrap"
fi

ui_print "- Done! Zero system/ files modified; hardware GREEN/Locked untouched."
