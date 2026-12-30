#!/system/bin/sh
# Late-start boot service for Bixi OpenWrt container & Android host bridge.
BASE="/data/adb/bixi_openwrt"
BIN="$BASE/bin/bixi-owrtd"

# Wait for Android boot completion & /data decrypted
i=0
while [ "$(getprop sys.boot_completed)" != "1" ] && [ "$i" -lt 120 ]; do
    sleep 1
    i=$((i + 1))
done
sleep 3

[ -x "$BIN" ] || exit 0

# Respect auto_start=false if user disabled auto-start
if [ -f "$BASE/state/config.json" ] && grep -q '"auto_start":[[:space:]]*false' "$BASE/state/config.json" 2>/dev/null; then
    exit 0
fi

"$BIN" start >/dev/null 2>&1 || true
