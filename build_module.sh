#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MOD="$ROOT/module"
STAGE="$ROOT/.stage_overlay"
DIST="$ROOT/dist"
LPAC_SHA_FILE="$ROOT/assets/bin/bixi-lpac.src.sha256"
REBUILD_LPAC="${REBUILD_LPAC:-0}"

for arg in "$@"; do
  case "$arg" in
    --rebuild-lpac)
      REBUILD_LPAC=1
      ;;
    -h|--help)
      cat <<'USAGE'
Usage: ./build_module.sh [--rebuild-lpac]

Environment variables:
  REBUILD_LPAC=1   Force rebuilding assets/bin/bixi-lpac from source
USAGE
      exit 0
      ;;
    *)
      echo "ERROR: unknown argument: $arg" >&2
      exit 2
      ;;
  esac
done

VERSION="$(grep -E '^version=' "$MOD/module.prop" | head -n1 | cut -d= -f2- | tr -d '\r\n')"
OUT_ZIP="$DIST/openwrt-ksu-${VERSION}.zip"

mkdir -p "$DIST"

echo "==> 0. Checking build scripts & Go formatting..."
bash -n "$ROOT/build_module.sh" "$ROOT/scripts/build_bixi_lpac.sh"
unformatted="$(gofmt -l "$ROOT/cmd/bixi-owrtd")"
if [ -n "$unformatted" ]; then
  echo "ERROR: unformatted Go source files (run 'gofmt -w cmd/bixi-owrtd/'):" >&2
  printf '  %s\n' "$unformatted" >&2
  exit 1
fi

echo "==> 1. Running Go vet/tests & cross-compiling ARM64 static bixi-owrtd..."
(
  cd "$ROOT/cmd/bixi-owrtd"
  go vet ./...
  go test -count=1 -v -race ./...
  mkdir -p "$MOD/bin"
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o "$MOD/bin/bixi-owrtd" .
)

echo "==> 1b. Syncing & verifying static ARM64 bixi-lpac (QMI-QRTR + HTTP-stdio)..."
need_lpac_rebuild=0
if [ "$REBUILD_LPAC" = "1" ] || [ ! -x "$ROOT/assets/bin/bixi-lpac" ]; then
  need_lpac_rebuild=1
elif [ ! -f "$LPAC_SHA_FILE" ] || ! (cd "$ROOT" && sha256sum -c "$LPAC_SHA_FILE" >/dev/null 2>&1); then
  if command -v aarch64-linux-gnu-gcc >/dev/null 2>&1 && command -v cmake >/dev/null 2>&1; then
    need_lpac_rebuild=1
  else
    echo "ERROR: bixi-lpac sources changed (or $LPAC_SHA_FILE mismatch), but aarch64-linux-gnu-gcc/cmake is unavailable." >&2
    echo "       Rebuild on a machine with aarch64-linux-gnu-gcc via: REBUILD_LPAC=1 ./build_module.sh" >&2
    exit 1
  fi
fi

if [ "$need_lpac_rebuild" = "1" ]; then
  "$ROOT/scripts/build_bixi_lpac.sh" "$ROOT/assets/bin/bixi-lpac"
  (
    cd "$ROOT"
    sha256sum \
      third_party/bixi-euicc/bixi-lpac-qmi-qrtr.c \
      third_party/bixi-euicc/lpac-stdio.patch \
      scripts/build_bixi_lpac.sh > "$LPAC_SHA_FILE"
  )
fi

readelf -h "$ROOT/assets/bin/bixi-lpac" | grep -q "AArch64"
if readelf -l "$ROOT/assets/bin/bixi-lpac" | grep -q "INTERP"; then
  echo "ERROR: assets/bin/bixi-lpac must be statically linked!" >&2
  exit 1
fi
install -Dm0755 "$ROOT/assets/bin/bixi-lpac" "$MOD/bin/bixi-lpac"

echo "==> 2. Staging self-contained luci-app-mu300 + bixi-overlay (clean source-of-truth)..."
rm -rf "$STAGE"
mkdir -p "$STAGE/www" "$STAGE/usr/lib/lua/luci/i18n"

cp -a "$ROOT/overlay/luci-app-mu300/htdocs/." "$STAGE/www/"
cp -a "$ROOT/overlay/luci-app-mu300/root/." "$STAGE/"
cp -a "$ROOT/overlay/luci-app-mu300/lmo/." "$STAGE/usr/lib/lua/luci/i18n/"

# Preserve pristine upstream device-usb before applying bixi wrapper
install -Dm0755 "$ROOT/overlay/luci-app-mu300/root/usr/libexec/unisoc-modem/device-usb" \
  "$STAGE/usr/libexec/unisoc-modem/device-usb.upstream"

# Apply complete bixi-overlay (all Android KernelSU/SukiSU enhancements live directly in overlay/bixi-overlay/)
cp -a "$ROOT/overlay/bixi-overlay/." "$STAGE/"

echo "==> 3. Setting exact permissions & running static syntax checks..."
chmod 0755 \
  "$MOD/customize.sh" "$MOD/service.sh" "$MOD/action.sh" "$MOD/uninstall.sh" \
  "$STAGE"/etc/init.d/* \
  "$STAGE"/usr/libexec/rpcd/* \
  "$STAGE"/opt/mu300/bin/* \
  2>/dev/null || true

# Executable entrypoints under unisoc-modem (exclude sourced/imported .uc & .sh libraries)
for f in "$STAGE"/usr/libexec/unisoc-modem/*; do
  [ -f "$f" ] || continue
  case "$f" in
    *.uc|*.sh) chmod 0644 "$f" ;;
    *)         chmod 0755 "$f" ;;
  esac
done

chmod 0755 \
  "$STAGE/sbin/logread" \
  "$STAGE/usr/libexec/bixi-container-init" \
  "$STAGE/usr/libexec/bixi-modemd" \
  "$STAGE/usr/libexec/bixi-bridge-call" \
  "$STAGE/usr/libexec/bixi-sms" \
  "$STAGE/usr/libexec/bixi-usb-role"
chmod 0644 \
  "$STAGE"/opt/mu300/lib/*.sh \
  "$STAGE"/usr/share/rpcd/ucode/*.uc \
  "$STAGE"/usr/share/ucode/mu300/*.uc \
  "$STAGE"/usr/share/luci/menu.d/*.json \
  "$STAGE"/usr/share/rpcd/acl.d/*.json \
  2>/dev/null || true
chmod 0600 "$STAGE/etc/config/unisoc_apn" "$STAGE/etc/config/mu300-charge" 2>/dev/null || true

# Validate all POSIX shell scripts (#!/bin/sh, #!/bin/sh /etc/rc.common, or #!/system/bin/sh)
for f in \
  "$STAGE"/etc/init.d/* \
  "$STAGE/sbin/logread" \
  "$STAGE"/opt/mu300/bin/* \
  "$STAGE"/opt/mu300/lib/* \
  "$STAGE"/usr/libexec/bixi-* \
  "$STAGE"/usr/libexec/rpcd/* \
  "$STAGE"/usr/libexec/unisoc-modem/* \
  "$MOD/customize.sh" "$MOD/service.sh" "$MOD/action.sh" "$MOD/uninstall.sh"; do
  [ -f "$f" ] || continue
  first_line="$(head -n1 "$f" 2>/dev/null || true)"
  case "$first_line" in
    '#!/bin/sh'*|'#!/system/bin/sh'*)
      sh -n "$f"
      ;;
  esac
done

# Validate JSON files, menu views, rpcd schemas, staged ucode guards, metadata consistency & WebUI inline JS
python3 - "$STAGE" "$ROOT" <<'PY'
import json, pathlib, re, subprocess, sys, tempfile

stage = pathlib.Path(sys.argv[1])
root = pathlib.Path(sys.argv[2])

# 1. Validate menu.d & acl.d JSON and ensure every declared LuCI view JS exists
for sub in ("usr/share/luci/menu.d", "usr/share/rpcd/acl.d"):
    for p in sorted((stage / sub).glob("*.json")):
        data = json.loads(p.read_text(encoding="utf-8"))
        if sub.endswith("menu.d"):
            for key, entry in data.items():
                act = entry.get("action") if isinstance(entry, dict) else None
                if isinstance(act, dict) and act.get("type") == "view":
                    view_path = act.get("path", "")
                    js_file = stage / "www/luci-static/resources/view" / f"{view_path}.js"
                    if not js_file.is_file():
                        raise SystemExit(f"MISSING LuCI view JS for menu '{key}' ({p.name}): {js_file}")

# 2. Scan ENTIRE staged overlay for forbidden /dev/stdin or decimal int(fl) in ucode scripts
for p in sorted(stage.rglob("*")):
    if not p.is_file():
        continue
    try:
        text = p.read_text(encoding="utf-8", errors="ignore")
    except Exception:
        continue
    if text.startswith("#!/usr/bin/ucode") or p.suffix == ".uc":
        if "/dev/stdin" in text:
            raise SystemExit(f"FORBIDDEN /dev/stdin in staged ucode script: {p.relative_to(stage)}")
        if re.search(r'\bint\s*\(\s*fl\s*\)', text):
            raise SystemExit(f"FORBIDDEN non-hex int(fl) in staged ucode script: {p.relative_to(stage)}")

# 3. Guard against string-typed Boolean/Number/Array in rpcd list schemas
for p in sorted((stage / "usr/libexec/rpcd").glob("*")):
    if not p.is_file():
        continue
    txt = p.read_text(encoding="utf-8", errors="ignore")
    if re.search(r':\s*"(?:Boolean|Number|Array)"', txt):
        raise SystemExit(f"FORBIDDEN rpcd schema literal type in {p.relative_to(stage)}")

# 4. Validate module.prop <-> update.json <-> CHANGELOG.md version consistency
props = {}
for line in (root / "module/module.prop").read_text(encoding="utf-8").splitlines():
    if "=" in line and not line.lstrip().startswith("#"):
        k, v = line.split("=", 1)
        props[k.strip()] = v.strip()
upd = json.loads((root / "update.json").read_text(encoding="utf-8"))
if upd.get("version") != props.get("version"):
    raise SystemExit(f"VERSION MISMATCH: module.prop={props.get('version')} update.json={upd.get('version')}")
if str(upd.get("versionCode")) != str(props.get("versionCode")):
    raise SystemExit(f"VERSIONCODE MISMATCH: module.prop={props.get('versionCode')} update.json={upd.get('versionCode')}")
expected_suffix = f"/releases/download/{props['version']}/openwrt-ksu-{props['version']}.zip"
if not str(upd.get("zipUrl", "")).endswith(expected_suffix):
    raise SystemExit(f"ZIPURL MISMATCH: {upd.get('zipUrl')} does not end with {expected_suffix}")
changelog = (root / "CHANGELOG.md").read_text(encoding="utf-8")
if f"## {props['version']}\n" not in changelog and not changelog.endswith(f"## {props['version']}"):
    raise SystemExit(f"CHANGELOG.md missing heading '## {props['version']}'")

# 5. Syntax-check inline <script> blocks in KSU WebUI module/webroot/index.html
html = (root / "module/webroot/index.html").read_text(encoding="utf-8")
scripts = re.findall(r'<script(?:\s[^>]*)?>(.*?)</script>', html, flags=re.S | re.I)
if not scripts:
    raise SystemExit("No inline <script> found in module/webroot/index.html")
for idx, body in enumerate(scripts):
    with tempfile.NamedTemporaryFile("w", suffix=f"_webui_{idx}.js", encoding="utf-8", delete=False) as tf:
        tf.write(body)
        tmp_path = pathlib.Path(tf.name)
    try:
        subprocess.run(["node", "--check", str(tmp_path)], check=True)
    finally:
        tmp_path.unlink(missing_ok=True)

print("All menu/view/acl JSON, full-stage ucode/rpcd guards, metadata & WebUI JS checks passed.")
PY

# Validate all JS files in staged www (excluding vendor/) with node --check
while IFS= read -r -d '' jsf; do
  node --check "$jsf"
done < <(find "$STAGE/www" -type f -name '*.js' ! -path '*/vendor/*' -print0)

echo "==> 4. Packing overlay.tar.gz & syncing bundled APKs..."
mkdir -p "$MOD/assets/apks"
tar --owner=0 --group=0 -C "$STAGE" -czf "$MOD/assets/overlay.tar.gz" .
rm -f "$MOD/assets/apks/"*.apk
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
