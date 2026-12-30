package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	owrtVersion = "25.12.7"
	owrtTarball = "openwrt-25.12.7-armsr-armv8-rootfs.tar.gz"
	owrtSHA256  = "ed4cf6fe00c0984c58f589e7f9588fcd91deff4dd354fb91610c19e962755472"
)

var owrtMirrors = []string{
	"https://mirrors.tuna.tsinghua.edu.cn/openwrt/releases/25.12.7/targets/armsr/armv8/" + owrtTarball,
	"https://mirrors.ustc.edu.cn/openwrt/releases/25.12.7/targets/armsr/armv8/" + owrtTarball,
	"https://mirror.sjtu.edu.cn/openwrt/releases/25.12.7/targets/armsr/armv8/" + owrtTarball,
	"https://downloads.openwrt.org/releases/25.12.7/targets/armsr/armv8/" + owrtTarball,
}

func isRootfsInstalled(rootfs string) bool {
	st1, err1 := os.Stat(filepath.Join(rootfs, "usr", "libexec", "bixi-container-init"))
	st2, err2 := os.Stat(filepath.Join(rootfs, "usr", "sbin", "uhttpd"))
	st3, err3 := os.Stat(filepath.Join(rootfs, "www", "luci-static", "aurora"))
	return err1 == nil && !st1.IsDir() && err2 == nil && !st2.IsDir() && err3 == nil && st3.IsDir()
}

func syncResolvConf(rootfs string) {
	dnsList := detectAndroidDNS()
	if len(dnsList) == 0 {
		dnsList = []string{"223.5.5.5", "119.29.29.29", "8.8.8.8"}
	}
	var b strings.Builder
	for _, d := range dnsList {
		b.WriteString("nameserver ")
		b.WriteString(d)
		b.WriteByte('\n')
	}
	dst := filepath.Join(rootfs, "etc", "resolv.conf")
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	// Remove if symlink (OpenWrt defaults /etc/resolv.conf -> /tmp/resolv.conf)
	if fi, err := os.Lstat(dst); err == nil && (fi.Mode()&os.ModeSymlink != 0) {
		_ = os.Remove(dst)
	}
	_ = os.WriteFile(dst, []byte(b.String()), 0o644)
	tmpDst := filepath.Join(rootfs, "tmp", "resolv.conf")
	_ = os.MkdirAll(filepath.Dir(tmpDst), 0o777)
	_ = os.WriteFile(tmpDst, []byte(b.String()), 0o644)
}

func bindMount(src, dst string, rec, ro bool) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dst, err)
	}
	flags := uintptr(syscall.MS_BIND)
	if rec {
		flags |= syscall.MS_REC
	}
	if err := syscall.Mount(src, dst, "", flags, ""); err != nil {
		if rec {
			// Fallback to non-recursive bind if a sub-mount is unbindable on Android
			if err2 := syscall.Mount(src, dst, "", syscall.MS_BIND, ""); err2 != nil {
				return fmt.Errorf("bind %s -> %s: %w", src, dst, err2)
			}
		} else {
			return fmt.Errorf("bind %s -> %s: %w", src, dst, err)
		}
	}
	if ro {
		remountFlags := uintptr(syscall.MS_BIND | syscall.MS_REMOUNT | syscall.MS_RDONLY)
		if rec {
			remountFlags |= syscall.MS_REC
		}
		_ = syscall.Mount("", dst, "", remountFlags, "")
	}
	return nil
}

// runContainerInit runs inside a fresh CLONE_NEWNS|CLONE_NEWUTS namespace via re-exec.
// It makes the mount tree rslave (zero leakage to host Android global mount namespace),
// bind-mounts kernel/runtime directories, chroots into rootfs, and execs target argv.
func runContainerInit(baseDir string, cmdArgs []string) error {
	detachPidFromAppCgroup(os.Getpid())

	rootfs := filepath.Join(baseDir, "rootfs")
	runDir := filepath.Join(baseDir, "run")
	hsDir := filepath.Join(runDir, "hotspot")
	if err := os.MkdirAll(runDir, 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(hsDir, 0o755); err != nil {
		return err
	}

	// Critical: prevent ANY mount inside this container from propagating back to Android host!
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_SLAVE, ""); err != nil {
		return fmt.Errorf("mount rslave /: %w", err)
	}

	_ = syscall.Sethostname([]byte("bixi-openwrt"))
	syncResolvConf(rootfs)

	// NOTE: Never touch rootfs/var/* before chroot because OpenWrt's /var is an absolute symlink -> /tmp!
	for _, d := range []string{"proc", "sys", "dev", "dev/pts", "tmp", "run", "run/bixi-owrt", "run/bixi-hotspot"} {
		_ = os.MkdirAll(filepath.Join(rootfs, d), 0o755)
	}
	_ = os.Chmod(filepath.Join(rootfs, "tmp"), 0o1777)

	// Bind-mount proc/sys/dev into container rootfs. Use non-recursive bind for /dev to avoid
	// Android private sub-mounts (binderfs/usb-ffs/etc.), then bind /dev/pts separately.
	mounts := []struct {
		src, rel string
		rec, ro  bool
	}{
		{"/proc", "proc", true, false},
		{"/sys", "sys", true, false},
		{"/dev", "dev", false, false},
		{runDir, "run/bixi-owrt", false, false},
		{hsDir, "run/bixi-hotspot", false, true},
	}
	for _, m := range mounts {
		if err := bindMount(m.src, filepath.Join(rootfs, m.rel), m.rec, m.ro); err != nil {
			return err
		}
	}
	if _, err := os.Stat("/dev/pts"); err == nil {
		_ = bindMount("/dev/pts", filepath.Join(rootfs, "dev", "pts"), false, false)
	}

	if err := syscall.Chroot(rootfs); err != nil {
		return fmt.Errorf("chroot %s: %w", rootfs, err)
	}
	if err := os.Chdir("/"); err != nil {
		return fmt.Errorf("chdir /: %w", err)
	}

	if len(cmdArgs) == 0 {
		cmdArgs = []string{"/usr/libexec/bixi-container-init"}
	}
	exe := cmdArgs[0]
	env := []string{
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"TERM=" + getenvDefault("TERM", "xterm-256color"),
		"BIXI_OWRT_BRIDGE_SOCK=/run/bixi-owrt/bridge.sock",
		"BIXI_OWRT_ANDROID_HOST=1",
	}
	for _, k := range []string{"BIXI_OWRT_PORT", "BIXI_OWRT_LISTEN_LAN", "BIXI_OWRT_LAN_IP"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return syscall.Exec(exe, cmdArgs, env)
}

func startContainerCmd(baseDir string, extraEnv []string, cmdArgs []string) *exec.Cmd {
	self, err := os.Executable()
	if err != nil {
		self = filepath.Join(baseDir, "bin", "bixi-owrtd")
	}
	args := []string{"--base", baseDir, "_container-init", "--"}
	args = append(args, cmdArgs...)
	cmd := exec.Command(self, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Unshareflags: syscall.CLONE_NEWNS | syscall.CLONE_NEWUTS,
		Setpgid:      true,
	}
	env := []string{
		"PATH=/system/bin:/vendor/bin:/data/adb/ksu/bin",
		"HOME=/root",
		"TERM=" + getenvDefault("TERM", "xterm-256color"),
	}
	env = append(env, extraEnv...)
	cmd.Env = env
	return cmd
}

func runInContainer(baseDir string, cmdArgs []string, stdout, stderr io.Writer, stdin io.Reader) error {
	cmd := startContainerCmd(baseDir, nil, cmdArgs)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Stdin = stdin
	return cmd.Run()
}

func killProcessGroup(pid int, wait time.Duration) {
	if pid <= 1 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

func readPidFile(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n <= 1 {
		return 0
	}
	return n
}

func pidAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func downloadVerified(urls []string, dst, wantSHA string, logw io.Writer) error {
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 0 {
		if got, err := sha256File(dst); err == nil && got == wantSHA {
			fmt.Fprintf(logw, "==> Using verified cache: %s\n", filepath.Base(dst))
			return nil
		}
		_ = os.Remove(dst)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	client := &http.Client{Timeout: 90 * time.Second}
	var lastErr error
	for _, u := range urls {
		fmt.Fprintf(logw, "==> Downloading %s\n", u)
		part := dst + ".part"
		_ = os.Remove(part)
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", "bixi-owrtd/1.0")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			fmt.Fprintf(logw, "    failed: %v\n", err)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			fmt.Fprintf(logw, "    failed: HTTP %d\n", resp.StatusCode)
			continue
		}
		f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			resp.Body.Close()
			return err
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(f, h), resp.Body)
		resp.Body.Close()
		closeErr := f.Close()
		if copyErr != nil {
			_ = os.Remove(part)
			lastErr = copyErr
			continue
		}
		if closeErr != nil {
			_ = os.Remove(part)
			return closeErr
		}
		got := hex.EncodeToString(h.Sum(nil))
		if wantSHA != "" && got != wantSHA {
			_ = os.Remove(part)
			lastErr = fmt.Errorf("SHA-256 mismatch (got %s want %s)", got, wantSHA)
			fmt.Fprintf(logw, "    %v\n", lastErr)
			continue
		}
		if err := os.Rename(part, dst); err != nil {
			return err
		}
		fmt.Fprintf(logw, "    verified OK (%d bytes, sha256=%.16s...)\n", n, got)
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("no download URLs configured")
	}
	return fmt.Errorf("download %s failed: %w", filepath.Base(dst), lastErr)
}

// extractTarGz safely extracts a tar.gz archive strictly inside dstDir, preserving modes & symlinks.
func extractTarGz(tarPath, dstDir string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	cleanRoot := filepath.Clean(dstDir)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(hdr.Name)
		name = strings.TrimPrefix(name, "/")
		if name == "." || name == "" {
			continue
		}
		if name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("unsafe tar path: %s", hdr.Name)
		}
		target := filepath.Join(cleanRoot, name)
		if !strings.HasPrefix(target, cleanRoot+string(os.PathSeparator)) && target != cleanRoot {
			return fmt.Errorf("tar path escapes root: %s", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)&0o7777); err != nil {
				return err
			}
			_ = os.Chmod(target, os.FileMode(hdr.Mode)&0o7777)
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o7777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			_ = os.Chmod(target, os.FileMode(hdr.Mode)&0o7777)
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			linkTarget := filepath.Join(cleanRoot, strings.TrimPrefix(filepath.Clean(hdr.Linkname), "/"))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Link(linkTarget, target); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyFileOrSymlink(src, dst string, lfi os.FileInfo) error {
	if lfi.Mode()&os.ModeSymlink != 0 {
		ln, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		_ = os.Remove(dst)
		return os.Symlink(ln, dst)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, lfi.Mode().Perm())
	if err != nil {
		return err
	}
	_, cerr := io.Copy(out, in)
	if err := out.Close(); err != nil && cerr == nil {
		cerr = err
	}
	return cerr
}

func copyTree(src, dst string) error {
	rootInfo, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !rootInfo.IsDir() {
		return copyFileOrSymlink(src, dst, rootInfo)
	}
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		target := filepath.Join(dst, rel)
		lfi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if lfi.IsDir() {
			return os.MkdirAll(target, lfi.Mode().Perm())
		}
		return copyFileOrSymlink(path, target, lfi)
	})
}

func bootstrapOpenWrt(baseDir string, fresh bool, customURL string, logw io.Writer) error {
	rootfs := filepath.Join(baseDir, "rootfs")
	cacheDir := filepath.Join(baseDir, "cache")
	assetsDir := filepath.Join(baseDir, "assets")
	overlayTar := filepath.Join(assetsDir, "overlay.tar.gz")
	apksDir := filepath.Join(assetsDir, "apks")

	if _, err := os.Stat(overlayTar); err != nil {
		return fmt.Errorf("missing bundled overlay archive: %s", overlayTar)
	}

	upgrade := !fresh && isRootfsInstalled(rootfs)
	var keepDir string
	if upgrade {
		fmt.Fprintln(logw, "==> Existing OpenWrt rootfs detected: performing in-place upgrade (preserving user configs, SMS pool, traffic history)")
		var err error
		keepDir, err = os.MkdirTemp(filepath.Join(baseDir, "run"), "keep-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(keepDir)
		preserve := []string{
			"etc/config",
			"etc/shadow",
			"etc/mu300/sms",
			"etc/unisoc-modem/forward",
			"etc/unisoc-modem/lock-state.d",
			"etc/unisoc-modem/traffic",
			"var/lib/unisoc-traffic",
		}
		for _, p := range preserve {
			src := filepath.Join(rootfs, p)
			if _, err := os.Stat(src); err == nil {
				_ = copyTree(src, filepath.Join(keepDir, p))
			}
		}
	} else {
		urls := append([]string{}, owrtMirrors...)
		if customURL != "" {
			urls = append([]string{customURL}, urls...)
		}
		tarPath := filepath.Join(cacheDir, owrtTarball)
		if err := downloadVerified(urls, tarPath, owrtSHA256, logw); err != nil {
			return err
		}
		fmt.Fprintf(logw, "==> Extracting OpenWrt %s ARM64 rootfs to %s\n", owrtVersion, rootfs)
		if err := os.RemoveAll(rootfs); err != nil {
			return err
		}
		if err := os.MkdirAll(rootfs, 0o755); err != nil {
			return err
		}
		if err := extractTarGz(tarPath, rootfs); err != nil {
			return fmt.Errorf("extract rootfs: %w", err)
		}
		seedTempCABundle(rootfs)
		// Copy pre-verified Aurora APKs into container staging dir
		stageDir := filepath.Join(rootfs, "root", "bixi-apks")
		_ = os.MkdirAll(stageDir, 0o755)
		if entries, err := os.ReadDir(apksDir); err == nil {
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".apk") {
					_ = copyTree(filepath.Join(apksDir, e.Name()), filepath.Join(stageDir, e.Name()))
				}
			}
		}
		// Use fast domestic mirrors with automatic fallback & retry; avoid --no-cache on apk add
		// because re-fetching all 6 packages.adb concurrently via uclient-fetch easily hits EOF.
		fmt.Fprintln(logw, "==> Installing LuCI, ucode, Aurora 1.4.0, curl, msmtp, sqlite3-cli inside container...")
		installScript := `
set -e
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
mkdir -p /var/cache/apk
FEED_FILE="/etc/apk/repositories.d/distfeeds.list"
if [ -f "$FEED_FILE" ]; then
    cp "$FEED_FILE" /tmp/distfeeds.list.orig
fi

PKGS="luci luci-i18n-base-zh-cn ucode ucode-mod-fs ucode-mod-ubus ucode-mod-uci ucode-mod-uloop ucode-mod-nl80211 ucode-mod-rtnl ucode-mod-socket rpcd-mod-ucode jsonfilter flock curl ca-bundle openssl-util msmtp sqlite3-cli"
MIRRORS="https://mirrors.tuna.tsinghua.edu.cn/openwrt https://mirrors.ustc.edu.cn/openwrt https://mirror.sjtu.edu.cn/openwrt https://downloads.openwrt.org"

installed=0
for m in $MIRRORS; do
    echo "==> Trying OpenWrt apk mirror: $m"
    if [ -f /tmp/distfeeds.list.orig ]; then
        sed "s|https://downloads.openwrt.org|$m|g" /tmp/distfeeds.list.orig > "$FEED_FILE"
    fi
    for attempt in 1 2; do
        echo "  -> apk update (attempt $attempt)..."
        apk update || true
        if ! apk add --simulate $PKGS >/dev/null 2>&1; then
            echo "  -> Index incomplete on $m (attempt $attempt), retrying..."
            sleep 1
            continue
        fi
        echo "  -> Index verified complete, installing core packages..."
        if apk add $PKGS; then
            installed=1
            break 2
        fi
        echo "  -> apk add interrupted on $m (attempt $attempt), retrying..."
        sleep 1
    done
done
rm -f /tmp/distfeeds.list.orig
if [ "$installed" != "1" ]; then
    echo "ERROR: all mirrors failed to install core OpenWrt packages" >&2
    exit 1
fi
if ls /root/bixi-apks/*.apk >/dev/null 2>&1; then
    apk add --allow-untrusted /root/bixi-apks/*.apk
fi
apk del procd-ujail procd-seccomp >/dev/null 2>&1 || true
rm -rf /root/bixi-apks
rm -f /var/cache/apk/*.apk 2>/dev/null || true
`
		if err := runInContainer(baseDir, []string{"/bin/sh", "-c", installScript}, logw, logw, nil); err != nil {
			return fmt.Errorf("apk install failed: %w", err)
		}
	}

	// Overlay luci-app-mu300 + bixi/overlay + Android adapters
	fmt.Fprintln(logw, "==> Applying luci-app-mu300 + bixi/overlay (all stage5-r6 fixes preserved)...")
	if err := extractTarGz(overlayTar, rootfs); err != nil {
		return fmt.Errorf("extract overlay: %w", err)
	}

	if upgrade && keepDir != "" {
		_ = copyTree(keepDir, rootfs)
	}

	// Ensure sqlite3-cli / openssl-util / msmtp exist on upgrade too
	if upgrade {
		checkScript := `
set -e
missing=""
for p in openssl-util msmtp sqlite3-cli; do
    apk info -e "$p" >/dev/null 2>&1 || missing="$missing $p"
done
if [ -n "$missing" ]; then
    apk update || true
    apk add $missing || apk add $missing || true
    rm -f /var/cache/apk/*.apk 2>/dev/null || true
fi
`
		_ = runInContainer(baseDir, []string{"/bin/sh", "-c", checkScript}, logw, logw, nil)
	}

	// Configure uhttpd, Aurora theme, zh_cn, CST-8, trimmed stock menus (preserving user settings)
	cfg := loadRuntimeConfig(baseDir)
	fmt.Fprintf(logw, "==> Finalizing UCI config (Aurora theme, zh_cn, port %d)...\n", cfg.Port)
	cfgScript := fmt.Sprintf(`
set -e
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
mkdir -p /etc/mu300/sms/msg /etc/mu300/sms/sim1/msg /etc/unisoc-modem/forward /etc/config /etc/rc.d
if [ -f /etc/config/unisoc_modem ]; then
    [ -n "$(uci -q get unisoc_modem.main.sms_command 2>/dev/null || true)" ] || uci set unisoc_modem.main.sms_command="/usr/libexec/bixi-sms"
    [ -n "$(uci -q get unisoc_modem.main.sms_pool 2>/dev/null || true)" ] || uci set unisoc_modem.main.sms_pool="/etc/mu300/sms"
    [ -n "$(uci -q get unisoc_modem.main.sim_slots 2>/dev/null || true)" ] || uci set unisoc_modem.main.sim_slots="2"
    uci commit unisoc_modem
fi
[ -f /etc/config/uhttpd ] || printf "config uhttpd main\n" > /etc/config/uhttpd
uci -q delete uhttpd.main.listen_http || true
uci add_list uhttpd.main.listen_http="127.0.0.1:%d"
uci -q delete uhttpd.main.listen_https || true
uci set uhttpd.main.redirect_https="0"
uci commit uhttpd
[ -f /etc/config/luci ] || printf "config core main\nconfig internal themes\n" > /etc/config/luci
uci set luci.main.mediaurlbase="/luci-static/aurora"
uci set luci.main.lang="zh_cn"
uci set luci.themes.Aurora="/luci-static/aurora"
uci commit luci
if [ ! -f /etc/config/system ] || ! uci -q get system.@system[0] >/dev/null 2>&1; then
    printf "config system\n\toption hostname 'bixi-openwrt'\n\toption timezone 'CST-8'\n\toption zonename 'Asia/Shanghai'\n" > /etc/config/system
else
    uci set system.@system[0].hostname="bixi-openwrt"
    uci commit system
fi
if [ -d /usr/share/luci/menu.d ]; then
    cat > /usr/share/luci/menu.d/luci-mod-network.json <<'JSON'
{
  "admin/network": {
    "title": "Network",
    "order": 40,
    "action": { "type": "firstchild" }
  }
}
JSON
    rm -f /usr/share/luci/menu.d/luci-app-firewall.json 2>/dev/null || true
    if [ -f /usr/share/luci/menu.d/luci-mod-system.json ] && command -v ucode >/dev/null 2>&1; then
        ucode -e '
            import * as fs from "fs";
            let p = "/usr/share/luci/menu.d/luci-mod-system.json";
            let d = json(fs.readfile(p) || "{}");
            for (let k in ["admin/system/reboot", "admin/system/startup", "admin/system/mounts", "admin/system/leds"])
                delete d[k];
            fs.writefile(p, sprintf("%%.2J\n", d));
        ' 2>/dev/null || true
    fi
fi
rm -f /tmp/luci-indexcache* /tmp/luci-modulecache/* 2>/dev/null || true
`, cfg.Port)
	if err := runInContainer(baseDir, []string{"/bin/sh", "-c", cfgScript}, logw, logw, nil); err != nil {
		return fmt.Errorf("uci finalize failed: %w", err)
	}

	fmt.Fprintln(logw, "==> Bootstrap COMPLETE! OpenWrt 25.12.7 + Aurora 1.4.0 + bixi-openwrt is ready.")
	return nil
}

func seedTempCABundle(rootfs string) {
	dst := filepath.Join(rootfs, "etc", "ssl", "certs", "ca-certificates.crt")
	if fi, err := os.Stat(dst); err == nil && fi.Size() > 1024 {
		return
	}
	var buf strings.Builder
	for _, dir := range []string{"/apex/com.android.conscrypt/cacerts", "/system/etc/security/cacerts"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			s := string(raw)
			if i := strings.Index(s, "-----BEGIN CERTIFICATE-----"); i >= 0 {
				if j := strings.Index(s[i:], "-----END CERTIFICATE-----"); j > 0 {
					buf.WriteString(s[i : i+j+len("-----END CERTIFICATE-----")])
					buf.WriteByte('\n')
				}
			}
		}
		if buf.Len() > 1024 {
			break
		}
	}
	if buf.Len() > 1024 {
		_ = os.MkdirAll(filepath.Dir(dst), 0o755)
		_ = os.WriteFile(dst, []byte(buf.String()), 0o644)
	}
}

func getenvDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
