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
	seen := map[string]bool{}
	merged := make([]string, 0, len(dnsList)+3)
	for _, d := range dnsList {
		d = strings.TrimSpace(d)
		if d != "" && !seen[d] {
			seen[d] = true
			merged = append(merged, d)
		}
	}
	for _, fb := range []string{"223.5.5.5", "119.29.29.29", "8.8.8.8"} {
		if !seen[fb] {
			seen[fb] = true
			merged = append(merged, fb)
		}
	}
	var b strings.Builder
	for _, d := range merged {
		b.WriteString("nameserver ")
		b.WriteString(d)
		b.WriteByte('\n')
	}
	content := b.String()

	writeIfChanged := func(dst string, dirPerm os.FileMode) {
		_ = os.MkdirAll(filepath.Dir(dst), dirPerm)
		if fi, err := os.Lstat(dst); err == nil && (fi.Mode()&os.ModeSymlink != 0) {
			_ = os.Remove(dst)
		} else if cur, err := os.ReadFile(dst); err == nil && string(cur) == content {
			return
		}
		tmp := dst + ".tmp"
		if err := os.WriteFile(tmp, []byte(content), 0o644); err == nil {
			_ = os.Rename(tmp, dst)
		}
	}
	writeIfChanged(filepath.Join(rootfs, "etc", "resolv.conf"), 0o755)
	writeIfChanged(filepath.Join(rootfs, "tmp", "resolv.conf"), 0o777)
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

// enterRootfs tries a clean private pivot_root so /proc/mounts only exposes container mounts,
// and falls back seamlessly to chroot if Android's rootfs mount type disallows pivot_root.
func enterRootfs(rootfs string) error {
	putOld := filepath.Join(rootfs, ".pivot_old")
	if err := syscall.Mount(rootfs, rootfs, "", syscall.MS_BIND|syscall.MS_REC, ""); err == nil {
		if err := os.MkdirAll(putOld, 0o700); err == nil {
			if err := syscall.PivotRoot(rootfs, putOld); err == nil {
				if err := os.Chdir("/"); err == nil {
					_ = syscall.Unmount("/.pivot_old", syscall.MNT_DETACH)
					_ = os.Remove("/.pivot_old")
					return nil
				}
			}
			_ = os.Remove(putOld)
		}
	}
	if err := syscall.Chroot(rootfs); err != nil {
		return fmt.Errorf("chroot %s: %w", rootfs, err)
	}
	if err := os.Chdir("/"); err != nil {
		return fmt.Errorf("chdir /: %w", err)
	}
	return nil
}

func resolveContainerExe(exe string) string {
	if strings.Contains(exe, "/") {
		return exe
	}
	for _, dir := range []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"} {
		cand := filepath.Join(dir, exe)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	return exe
}

// runContainerInit runs inside a fresh CLONE_NEWNS|CLONE_NEWUTS namespace via re-exec.
// It makes the mount tree rslave (zero leakage to host Android global mount namespace),
// bind-mounts kernel/runtime directories, enters rootfs, and execs target argv.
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

	// NOTE: Never touch rootfs/var/* before entering rootfs because OpenWrt's /var is an absolute symlink -> /tmp!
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

	if err := enterRootfs(rootfs); err != nil {
		return err
	}

	if len(cmdArgs) == 0 {
		cmdArgs = []string{"/usr/libexec/bixi-container-init"}
	}
	exe := resolveContainerExe(cmdArgs[0])
	env := []string{
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"TZ=CST-8",
		"TERM=" + getenvDefault("TERM", "xterm-256color"),
		"BIXI_OWRT_BRIDGE_SOCK=/run/bixi-owrt/bridge.sock",
		"BIXI_OWRT_ANDROID_HOST=1",
	}
	for _, k := range []string{"BIXI_OWRT_PORT", "BIXI_OWRT_LISTEN_LAN", "BIXI_OWRT_LAN_IP", "BIXI_OWRT_FIXED_IP", "BIXI_HOST_MODEL", "BIXI_HOST_SOC"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return syscall.Exec(exe, cmdArgs, env)
}

func detectHostIdentity() (model, soc string) {
	model = nonEmpty(getprop("ro.product.marketname"), getprop("ro.product.model"))
	if model == "" {
		model = nonEmpty(getprop("ro.product.vendor.marketname"), getprop("ro.product.vendor.model"))
	}
	soc = nonEmpty(getprop("ro.soc.model"), getprop("ro.board.platform"))
	return strings.TrimSpace(model), strings.TrimSpace(soc)
}

func startContainerCmd(baseDir string, extraEnv []string, cmdArgs []string, setpgid bool) *exec.Cmd {
	self, err := os.Executable()
	if err != nil {
		self = filepath.Join(baseDir, "bin", "bixi-owrtd")
	}
	args := []string{"--base", baseDir, "_container-init", "--"}
	args = append(args, cmdArgs...)
	cmd := exec.Command(self, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Unshareflags: syscall.CLONE_NEWNS | syscall.CLONE_NEWUTS,
		Setpgid:      setpgid,
	}
	env := []string{
		"PATH=/system/bin:/vendor/bin:/data/adb/ksu/bin",
		"HOME=/root",
		"TZ=CST-8",
		"TERM=" + getenvDefault("TERM", "xterm-256color"),
	}
	if model, soc := detectHostIdentity(); model != "" || soc != "" {
		if model != "" {
			env = append(env, "BIXI_HOST_MODEL="+model)
		}
		if soc != "" {
			env = append(env, "BIXI_HOST_SOC="+soc)
		}
	}
	env = append(env, extraEnv...)
	cmd.Env = env
	return cmd
}

func runInContainer(baseDir string, cmdArgs []string, stdout, stderr io.Writer, stdin io.Reader) error {
	// setpgid=false so interactive `shell`/`exec` keeps the caller's controlling TTY foreground pgrp
	cmd := startContainerCmd(baseDir, nil, cmdArgs, false)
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

// extractTarGz safely extracts a tar.gz archive strictly inside dstDir, preserving modes & symlinks,
// and returns the list of extracted regular/symlink relative paths for manifest tracking.
func extractTarGzWithManifest(tarPath, dstDir string) ([]string, error) {
	f, err := os.Open(tarPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	cleanRoot := filepath.Clean(dstDir)
	var files []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		name := filepath.Clean(hdr.Name)
		name = strings.TrimPrefix(name, "/")
		if name == "." || name == "" {
			continue
		}
		if name == ".." || strings.HasPrefix(name, "../") {
			return nil, fmt.Errorf("unsafe tar path: %s", hdr.Name)
		}
		target := filepath.Join(cleanRoot, name)
		if !strings.HasPrefix(target, cleanRoot+string(os.PathSeparator)) && target != cleanRoot {
			return nil, fmt.Errorf("tar path escapes root: %s", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if fi, lerr := os.Lstat(target); lerr == nil && !fi.IsDir() {
				_ = os.RemoveAll(target)
			}
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)&0o7777); err != nil {
				return nil, err
			}
			_ = os.Chmod(target, os.FileMode(hdr.Mode)&0o7777)
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return nil, err
			}
			_ = os.RemoveAll(target)
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o7777)
			if err != nil {
				return nil, err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return nil, err
			}
			if err := out.Close(); err != nil {
				return nil, err
			}
			_ = os.Chmod(target, os.FileMode(hdr.Mode)&0o7777)
			files = append(files, name)
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return nil, err
			}
			_ = os.RemoveAll(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return nil, err
			}
			files = append(files, name)
		case tar.TypeLink:
			cleanLink := strings.TrimPrefix(filepath.Clean(hdr.Linkname), "/")
			if cleanLink == ".." || strings.HasPrefix(cleanLink, "../") {
				return nil, fmt.Errorf("unsafe tar hardlink: %s", hdr.Linkname)
			}
			linkTarget := filepath.Join(cleanRoot, cleanLink)
			if !strings.HasPrefix(linkTarget, cleanRoot+string(os.PathSeparator)) {
				return nil, fmt.Errorf("tar hardlink escapes root: %s", hdr.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return nil, err
			}
			_ = os.RemoveAll(target)
			if err := os.Link(linkTarget, target); err != nil {
				return nil, err
			}
			files = append(files, name)
		}
	}
	return files, nil
}

func extractTarGz(tarPath, dstDir string) error {
	_, err := extractTarGzWithManifest(tarPath, dstDir)
	return err
}

func isProtectedUserRelPath(rel string) bool {
	rel = strings.TrimPrefix(filepath.Clean(rel), "/")
	for _, pref := range []string{
		"etc/config/",
		"etc/shadow",
		"etc/crontabs/",
		"etc/mu300/",
		"etc/unisoc-modem/",
	} {
		if rel == strings.TrimSuffix(pref, "/") || strings.HasPrefix(rel, pref) {
			return true
		}
	}
	return false
}

func cleanupObsoleteOverlayFiles(baseDir, rootfs string, newFiles []string) {
	manifestPath := filepath.Join(baseDir, "state", "overlay.manifest")
	newSet := make(map[string]bool, len(newFiles))
	for _, f := range newFiles {
		newSet[filepath.Clean(f)] = true
	}
	if oldRaw, err := os.ReadFile(manifestPath); err == nil {
		for _, ln := range strings.Split(string(oldRaw), "\n") {
			rel := strings.TrimSpace(ln)
			if rel == "" || newSet[rel] || isProtectedUserRelPath(rel) {
				continue
			}
			clean := filepath.Clean(rel)
			if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
				continue
			}
			target := filepath.Join(rootfs, clean)
			if strings.HasPrefix(target, filepath.Clean(rootfs)+string(os.PathSeparator)) {
				_ = os.Remove(target)
			}
		}
	}
	_ = os.MkdirAll(filepath.Dir(manifestPath), 0o750)
	_ = os.WriteFile(manifestPath+".tmp", []byte(strings.Join(newFiles, "\n")+"\n"), 0o644)
	_ = os.Rename(manifestPath+".tmp", manifestPath)
}

func writeBootstrapStatus(baseDir, state, phase, errMsg string, startedAt int64) {
	runDir := filepath.Join(baseDir, "run")
	_ = os.MkdirAll(runDir, 0o750)
	now := time.Now().Unix()
	if startedAt <= 0 {
		startedAt = now
	}
	obj := map[string]any{
		"state":      state,
		"phase":      phase,
		"started_at": startedAt,
		"updated_at": now,
		"pid":        os.Getpid(),
	}
	if state == "ok" || state == "error" {
		obj["finished_at"] = now
	}
	if errMsg != "" {
		obj["error"] = errMsg
	}
	_ = writeJSONAtomic(filepath.Join(runDir, "bootstrap.status"), obj)
	// Maintain legacy bootstrap.done compatibility (cleared on start, written on finish)
	donePath := filepath.Join(runDir, "bootstrap.done")
	switch state {
	case "running":
		_ = os.Remove(donePath)
	case "ok":
		_ = os.WriteFile(donePath, []byte("0\n"), 0o644)
	case "error":
		_ = os.WriteFile(donePath, []byte("1\n"), 0o644)
	}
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
		_ = os.RemoveAll(dst)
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
	_ = os.RemoveAll(dst)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, lfi.Mode().Perm())
	if err != nil {
		return err
	}
	_, cerr := io.Copy(out, in)
	if err := out.Close(); err != nil && cerr == nil {
		cerr = err
	}
	if cerr == nil {
		_ = os.Chmod(dst, lfi.Mode().Perm())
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

func stageBundledApks(apksDir, rootfs string) int {
	stageDir := filepath.Join(rootfs, "root", "bixi-apks")
	_ = os.RemoveAll(stageDir)
	_ = os.MkdirAll(stageDir, 0o755)
	count := 0
	if entries, err := os.ReadDir(apksDir); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".apk") {
				if err := copyTree(filepath.Join(apksDir, e.Name()), filepath.Join(stageDir, e.Name())); err == nil {
					count++
				}
			}
		}
	}
	return count
}

func bootstrapOpenWrt(baseDir string, fresh bool, customURL string, offline bool, logw io.Writer) error {
	startedAt := time.Now().Unix()
	writeBootstrapStatus(baseDir, "running", "preparing", "", startedAt)
	fail := func(err error) error {
		writeBootstrapStatus(baseDir, "error", "failed", err.Error(), startedAt)
		return err
	}

	rootfs := filepath.Join(baseDir, "rootfs")
	runDir := filepath.Join(baseDir, "run")
	cacheDir := filepath.Join(baseDir, "cache")
	assetsDir := filepath.Join(baseDir, "assets")
	overlayTar := filepath.Join(assetsDir, "overlay.tar.gz")
	apksDir := filepath.Join(assetsDir, "apks")

	if _, err := os.Stat(overlayTar); err != nil {
		return fail(fmt.Errorf("missing bundled overlay archive: %s", overlayTar))
	}
	if err := os.MkdirAll(runDir, 0o750); err != nil {
		return fail(err)
	}

	upgrade := !fresh && isRootfsInstalled(rootfs)
	var keepDir string
	if upgrade {
		writeBootstrapStatus(baseDir, "running", "backup", "", startedAt)
		fmt.Fprintln(logw, "==> Existing OpenWrt rootfs detected: performing in-place upgrade (preserving user configs, SMS pool, battery/traffic history, crontabs)")
		var err error
		keepDir, err = os.MkdirTemp(runDir, "keep-*")
		if err != nil {
			return fail(err)
		}
		defer os.RemoveAll(keepDir)
		preserve := []string{
			"etc/config",
			"etc/shadow",
			"etc/crontabs",
			"etc/mu300/sms",
			"etc/mu300/battery",
			"etc/unisoc-modem/forward",
			"etc/unisoc-modem/lock-state.d",
			"etc/unisoc-modem/traffic",
		}
		for _, p := range preserve {
			src := filepath.Join(rootfs, p)
			if _, err := os.Stat(src); err == nil {
				_ = copyTree(src, filepath.Join(keepDir, p))
			}
		}
	} else {
		if offline {
			return fail(fmt.Errorf("离线模式不支持首次安装或重装 rootfs（请联网后重新初始化）"))
		}
		writeBootstrapStatus(baseDir, "running", "downloading", "", startedAt)
		urls := append([]string{}, owrtMirrors...)
		if customURL != "" {
			urls = append([]string{customURL}, urls...)
		}
		tarPath := filepath.Join(cacheDir, owrtTarball)
		if err := downloadVerified(urls, tarPath, owrtSHA256, logw); err != nil {
			return fail(err)
		}
		writeBootstrapStatus(baseDir, "running", "extracting", "", startedAt)
		fmt.Fprintf(logw, "==> Extracting OpenWrt %s ARM64 rootfs to %s\n", owrtVersion, rootfs)
		if err := os.RemoveAll(rootfs); err != nil {
			return fail(err)
		}
		if err := os.MkdirAll(rootfs, 0o755); err != nil {
			return fail(err)
		}
		if err := extractTarGz(tarPath, rootfs); err != nil {
			return fail(fmt.Errorf("extract rootfs: %w", err))
		}
		seedTempCABundle(rootfs)
		stageBundledApks(apksDir, rootfs)
		writeBootstrapStatus(baseDir, "running", "installing_packages", "", startedAt)
		fmt.Fprintln(logw, "==> Installing LuCI, ucode, Aurora 1.4.0, ip-full, conntrack, curl, msmtp, sqlite3-cli inside container...")
		installScript := `
set -e
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
mkdir -p /var/cache/apk
FEED_FILE="/etc/apk/repositories.d/distfeeds.list"
if [ -f "$FEED_FILE" ]; then
    cp "$FEED_FILE" /tmp/distfeeds.list.orig
fi

PKGS="luci luci-i18n-base-zh-cn ucode ucode-mod-fs ucode-mod-ubus ucode-mod-uci ucode-mod-uloop ucode-mod-nl80211 ucode-mod-rtnl ucode-mod-socket rpcd-mod-ucode jsonfilter flock curl ca-bundle openssl-util msmtp sqlite3-cli ip-full conntrack"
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
			return fail(fmt.Errorf("apk install failed: %w", err))
		}
	}

	// Overlay luci-app-mu300 + bixi/overlay + Android adapters
	writeBootstrapStatus(baseDir, "running", "applying_overlay", "", startedAt)
	fmt.Fprintln(logw, "==> Applying luci-app-mu300 + openwrt-ksu overlay...")
	overlayFiles, err := extractTarGzWithManifest(overlayTar, rootfs)
	if err != nil {
		return fail(fmt.Errorf("extract overlay: %w", err))
	}
	cleanupObsoleteOverlayFiles(baseDir, rootfs, overlayFiles)

	if upgrade && keepDir != "" {
		_ = copyTree(keepDir, rootfs)
	}

	// On upgrade: sync bundled offline APKs (Aurora theme) and optionally fill missing online packages
	if upgrade {
		apkCnt := stageBundledApks(apksDir, rootfs)
		offlineVal := "0"
		if offline {
			offlineVal = "1"
		}
		checkScript := fmt.Sprintf(`
set -e
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
if [ "%d" -gt 0 ] && ls /root/bixi-apks/*.apk >/dev/null 2>&1; then
    apk add --allow-untrusted --no-network /root/bixi-apks/*.apk || true
fi
rm -rf /root/bixi-apks
if [ "%s" = "1" ]; then
    exit 0
fi
missing=""
for p in openssl-util msmtp sqlite3-cli ip-full conntrack; do
    apk info -e "$p" >/dev/null 2>&1 || missing="$missing $p"
done
if [ -n "$missing" ]; then
    echo "==> Installing missing upgrade packages:$missing"
    FEED_FILE="/etc/apk/repositories.d/distfeeds.list"
    [ -f "$FEED_FILE" ] && cp "$FEED_FILE" /tmp/distfeeds.list.orig
    MIRRORS="https://mirrors.tuna.tsinghua.edu.cn/openwrt https://mirrors.ustc.edu.cn/openwrt https://mirror.sjtu.edu.cn/openwrt https://downloads.openwrt.org"
    ok=0
    for m in $MIRRORS; do
        if [ -f /tmp/distfeeds.list.orig ]; then
            sed "s|https://downloads.openwrt.org|$m|g" /tmp/distfeeds.list.orig > "$FEED_FILE"
        fi
        apk update || true
        if apk add $missing; then
            ok=1
            break
        fi
    done
    rm -f /tmp/distfeeds.list.orig /var/cache/apk/*.apk 2>/dev/null || true
    if [ "$ok" != "1" ]; then
        echo "WARN: unable to fetch optional upgrade packages ($missing); continuing with existing rootfs" >&2
    fi
fi
`, apkCnt, offlineVal)
		_ = runInContainer(baseDir, []string{"/bin/sh", "-c", checkScript}, logw, logw, nil)
	}

	// Configure uhttpd, default Aurora theme/zh_cn (preserving user customizations), CST-8, trimmed menus, storage skip list
	writeBootstrapStatus(baseDir, "running", "finalizing", "", startedAt)
	cfg := loadRuntimeConfig(baseDir)
	fmt.Fprintf(logw, "==> Finalizing UCI config (port %d)...\n", cfg.Port)
	cfgScript := fmt.Sprintf(`
set -e
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
mkdir -p /etc/mu300/sms/msg /etc/mu300/sms/sim1/msg /etc/mu300/battery /etc/unisoc-modem/forward /etc/config /etc/rc.d /etc/crontabs
printf "CST-8\n" > /etc/TZ
if [ -f /etc/config/unisoc_modem ]; then
    # Force-align Android bridge core invariants across upgrades (prevents stale sim_slots=1 or old AT paths)
    uci set unisoc_modem.main.sms_command="/usr/libexec/bixi-sms"
    uci set unisoc_modem.main.sim_slots="2"
    uci set unisoc_modem.main.at_backend="none"
    [ -n "$(uci -q get unisoc_modem.main.sms_pool 2>/dev/null || true)" ] || uci set unisoc_modem.main.sms_pool="/etc/mu300/sms"
    uci commit unisoc_modem
fi
[ -f /etc/config/uhttpd ] || printf "config uhttpd main\n" > /etc/config/uhttpd
uci -q delete uhttpd.main.listen_http || true
uci add_list uhttpd.main.listen_http="127.0.0.1:%d"
uci -q delete uhttpd.main.listen_https || true
uci set uhttpd.main.redirect_https="0"
uci commit uhttpd
[ -f /etc/config/luci ] || printf "config core main\nconfig internal themes\n" > /etc/config/luci
[ -n "$(uci -q get luci.main.mediaurlbase 2>/dev/null || true)" ] || uci set luci.main.mediaurlbase="/luci-static/aurora"
[ -n "$(uci -q get luci.main.lang 2>/dev/null || true)" ] || uci set luci.main.lang="zh_cn"
uci set luci.themes.Aurora="/luci-static/aurora"
uci commit luci
if [ ! -f /etc/config/system ] || ! uci -q get system.@system[0] >/dev/null 2>&1; then
    printf "config system\n\toption hostname 'bixi-openwrt'\n\toption timezone 'CST-8'\n\toption zonename 'Asia/Shanghai'\n" > /etc/config/system
else
    [ -n "$(uci -q get system.@system[0].hostname 2>/dev/null || true)" ] || uci set system.@system[0].hostname="bixi-openwrt"
    [ -n "$(uci -q get system.@system[0].timezone 2>/dev/null || true)" ] || uci set system.@system[0].timezone="CST-8"
    [ -n "$(uci -q get system.@system[0].zonename 2>/dev/null || true)" ] || uci set system.@system[0].zonename="Asia/Shanghai"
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
    rm -f /usr/share/luci/menu.d/luci-app-firewall.json /usr/share/luci/menu.d/luci-app-attendedsysupgrade.json /usr/share/luci/menu.d/luci-app-uhttpd.json 2>/dev/null || true
    if command -v ucode >/dev/null 2>&1; then
        ucode -e '
            import * as fs from "fs";
            function trimMenu(p, keys) {
                if (!fs.stat(p)) return;
                let d = json(fs.readfile(p) || "{}");
                for (let k in keys) delete d[k];
                fs.writefile(p, sprintf("%%.2J\n", d));
            }
            trimMenu("/usr/share/luci/menu.d/luci-mod-system.json", [
                "admin/system/reboot",
                "admin/system/startup",
                "admin/system/mounts",
                "admin/system/leds",
                "admin/system/flash",
                "admin/system/admin/dropbear",
                "admin/system/admin/sshkeys"
            ]);
            trimMenu("/usr/share/luci/menu.d/luci-mod-status.json", [
                "admin/status/nftables"
            ]);
        ' 2>/dev/null || true
    fi
fi
if [ -f /www/luci-static/resources/view/status/include/25_storage.js ] && command -v ucode >/dev/null 2>&1; then
    ucode -e '
        import * as fs from "fs";
        let p = "/www/luci-static/resources/view/status/include/25_storage.js";
        let s = fs.readfile(p) || "";
        if (s && index(s, "/run/bixi-owrt") < 0 && index(s, "MountSkipList") >= 0) {
            let n = replace(s, "MountSkipList = [", "MountSkipList = [\x27/run/bixi-owrt\x27, \x27/run/bixi-hotspot\x27, ");
            if (n != s) fs.writefile(p, n);
        }
    ' 2>/dev/null || true
fi
rm -rf /tmp/luci-indexcache* /tmp/luci-modulecache/* /var/luci-indexcache* /var/luci-modulecache/* 2>/dev/null || true
`, cfg.Port)
	if err := runInContainer(baseDir, []string{"/bin/sh", "-c", cfgScript}, logw, logw, nil); err != nil {
		return fail(fmt.Errorf("uci finalize failed: %w", err))
	}

	writeBootstrapStatus(baseDir, "ok", "done", "", startedAt)
	fmt.Fprintln(logw, "==> Bootstrap COMPLETE! OpenWrt 25.12.7 + Aurora 1.4.0 + openwrt-ksu is ready.")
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
