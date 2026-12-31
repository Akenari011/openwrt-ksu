package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultBaseDir   = "/data/adb/bixi_openwrt"
	defaultModuleDir = "/data/adb/modules/bixi_openwrt"
	defaultPort      = 8080
	maxDaemonLogSize = 2 * 1024 * 1024
)

type RuntimeConfig struct {
	Port       int    `json:"port"`
	ListenLAN  bool   `json:"listen_lan"`
	AutoStart  bool   `json:"auto_start"`
	FixedLanIP string `json:"fixed_lan_ip"`
}

func defaultRuntimeConfig() RuntimeConfig {
	return RuntimeConfig{
		Port:       defaultPort,
		ListenLAN:  true,
		AutoStart:  true,
		FixedLanIP: defaultFixedLanIP,
	}
}

func loadRuntimeConfig(baseDir string) RuntimeConfig {
	cfg := defaultRuntimeConfig()
	p := filepath.Join(baseDir, "state", "config.json")
	b, err := os.ReadFile(p)
	if err != nil {
		return cfg
	}
	_ = json.Unmarshal(b, &cfg)
	if cfg.Port < 1024 || cfg.Port > 65535 {
		cfg.Port = defaultPort
	}
	if cleanIP, err := validateFixedLanIP(cfg.FixedLanIP); err == nil {
		cfg.FixedLanIP = cleanIP
	} else {
		cfg.FixedLanIP = defaultFixedLanIP
	}
	return cfg
}

func saveRuntimeConfig(baseDir string, cfg RuntimeConfig) error {
	if cfg.Port < 1024 || cfg.Port > 65535 {
		return fmt.Errorf("port must be in 1024..65535")
	}
	cleanIP, err := validateFixedLanIP(cfg.FixedLanIP)
	if err != nil {
		return err
	}
	cfg.FixedLanIP = cleanIP
	return writeJSONAtomic(filepath.Join(baseDir, "state", "config.json"), cfg)
}

func acquireFileLock(lockPath string, nonBlocking bool) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o750); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if nonBlocking {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func isLockHeld(lockPath string) bool {
	f, err := os.OpenFile(lockPath, os.O_RDWR, 0o640)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func isRootPasswordEmpty(rootfs string) bool {
	raw, err := os.ReadFile(filepath.Join(rootfs, "etc", "shadow"))
	if err != nil {
		return true
	}
	for _, ln := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(ln, "root:") {
			parts := strings.Split(ln, ":")
			if len(parts) < 2 {
				return true
			}
			hash := strings.TrimSpace(parts[1])
			return hash == "" || hash == "!" || hash == "*" || hash == "x"
		}
	}
	return true
}

func rotateLogIfLarge(path string, maxBytes int64) {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() < maxBytes {
		return
	}
	_ = os.Rename(path, path+".1")
}

// initAndroidNet fixes CGO_ENABLED=0 DNS resolution (Android lacks /etc/resolv.conf)
// and TLS root CA loading (Android 14/15/16 APEX Conscrypt cacerts).
func initAndroidNet() {
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{Timeout: 4 * time.Second}
			servers := detectAndroidDNS()
			servers = append(servers, "223.5.5.5", "119.29.29.29", "8.8.8.8")
			var lastErr error
			for _, s := range servers {
				if strings.Contains(s, ":") && !strings.HasPrefix(s, "[") {
					s = "[" + s + "]"
				}
				conn, err := d.DialContext(ctx, "udp", s+":53")
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}

	caDirs := []string{
		"/apex/com.android.conscrypt/cacerts",
		"/system/etc/security/cacerts",
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	loaded := 0
	for _, dir := range caDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err == nil && pool.AppendCertsFromPEM(raw) {
				loaded++
			}
		}
		if loaded > 0 {
			break
		}
	}
	if loaded > 0 {
		if tr, ok := http.DefaultTransport.(*http.Transport); ok {
			tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		}
	}
}

func updateModulePropDesc(status string) {
	propPath := filepath.Join(defaultModuleDir, "module.prop")
	raw, err := os.ReadFile(propPath)
	if err != nil {
		return
	}
	fallbackDesc := "OpenWrt-KSU (OpenWrt 25.12.7 + Aurora 1.4.0 + Qualcomm 5G-A dashboard, zero-leak container, preserves hardware GREEN/Locked)."
	lines := strings.Split(string(raw), "\n")
	replaced := false
	for i, ln := range lines {
		if strings.HasPrefix(ln, "description=") {
			cur := strings.TrimSpace(strings.TrimPrefix(ln, "description="))
			if idx := strings.LastIndex(cur, " ["); idx > 0 && strings.HasSuffix(cur, "]") {
				cur = strings.TrimSpace(cur[:idx])
			}
			if cur == "" {
				cur = fallbackDesc
			}
			lines[i] = fmt.Sprintf("description=%s [%s]", cur, status)
			replaced = true
			break
		}
	}
	if !replaced {
		lines = append(lines, fmt.Sprintf("description=%s [%s]", fallbackDesc, status))
	}
	tmp := propPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")), 0o644); err == nil {
		_ = os.Rename(tmp, propPath)
	}
}

type daemonSupervisor struct {
	baseDir    string
	bridge     *BridgeServer
	mu         sync.Mutex
	cmd        *exec.Cmd
	curLanIP   string
	curFixedIP string
	curPort    int
	stopping   bool
	reloadCh   chan struct{}
}

// detachPidFromAppCgroup moves a daemon or container PID out of any caller App's
// frozen/background cgroup (e.g., SukiSU WebUI ksu.exec) so HyperOS cached-app freezer
// ("tombstone") never freezes bixi-owrtd or OpenWrt uhttpd when SukiSU goes to background.
func detachPidFromAppCgroup(pid int) {
	if pid <= 1 {
		return
	}
	pidStr := strconv.Itoa(pid) + "\n"
	for _, p := range []string{
		"/sys/fs/cgroup/cgroup.procs",
		"/sys/fs/cgroup/system/cgroup.procs",
		"/sys/fs/cgroup/uid_0/cgroup.procs",
	} {
		if err := os.WriteFile(p, []byte(pidStr), 0o644); err == nil {
			break
		}
	}
	for _, p := range []string{
		"/dev/freezer/cgroup.procs",
		"/dev/cpuctl/cgroup.procs",
		"/dev/cpuset/cgroup.procs",
		"/dev/stune/cgroup.procs",
		"/dev/memcg/cgroup.procs",
		"/sys/fs/cgroup/memory/cgroup.procs",
	} {
		_ = os.WriteFile(p, []byte(pidStr), 0o644)
	}
	_ = os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", pid), []byte("-500\n"), 0o644)
}

func (d *daemonSupervisor) run() int {
	detachPidFromAppCgroup(os.Getpid())

	runDir := filepath.Join(d.baseDir, "run")
	_ = os.MkdirAll(runDir, 0o750)
	daemonPidPath := filepath.Join(runDir, "daemon.pid")
	containerPidPath := filepath.Join(runDir, "container.pid")
	daemonLockPath := filepath.Join(runDir, "daemon.lock")

	// Gracefully stop any stale daemon and wait until it actually exits before binding the socket
	if old := readPidFile(daemonPidPath); old > 1 && old != os.Getpid() && pidAlive(old) {
		_ = syscall.Kill(old, syscall.SIGTERM)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && pidAlive(old) {
			time.Sleep(100 * time.Millisecond)
		}
		if pidAlive(old) {
			_ = syscall.Kill(old, syscall.SIGKILL)
			time.Sleep(150 * time.Millisecond)
		}
	}

	lockFile, err := acquireFileLock(daemonLockPath, false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bixi-owrtd: failed to lock daemon.lock: %v\n", err)
		return 1
	}
	defer func() {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		lockFile.Close()
	}()

	myPid := os.Getpid()
	_ = os.WriteFile(daemonPidPath, []byte(strconv.Itoa(myPid)+"\n"), 0o644)
	cleanupPid := func() {
		if readPidFile(daemonPidPath) == myPid {
			_ = os.Remove(daemonPidPath)
		}
	}
	defer cleanupPid()

	d.reloadCh = make(chan struct{}, 4)
	d.bridge = NewBridgeServer(d.baseDir)
	d.bridge.onReload = func() {
		select {
		case d.reloadCh <- struct{}{}:
		default:
		}
	}
	if err := d.bridge.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "bixi-owrtd: bridge start failed: %v\n", err)
		return 1
	}
	defer d.bridge.Close()
	defer cleanupFixedHotspotIP()

	d.bridge.replayPersistedHostState()

	stopWatchCh := make(chan struct{})
	var stopWatchOnce sync.Once
	closeStopWatch := func() {
		stopWatchOnce.Do(func() { close(stopWatchCh) })
	}
	netlinkCh := make(chan struct{}, 2)
	startNetlinkAddrWatcher(stopWatchCh, netlinkCh)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)

	go func() {
		for sig := range sigCh {
			if sig == syscall.SIGHUP {
				select {
				case d.reloadCh <- struct{}{}:
				default:
				}
				continue
			}
			closeStopWatch()
			d.mu.Lock()
			d.stopping = true
			if d.cmd != nil && d.cmd.Process != nil {
				killProcessGroup(d.cmd.Process.Pid, 4*time.Second)
			}
			d.mu.Unlock()
			cleanupFixedHotspotIP()
			_ = os.Remove(containerPidPath)
			updateModulePropDesc("Stopped")
			d.bridge.Close()
			cleanupPid()
			_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
			lockFile.Close()
			os.Exit(0)
			return
		}
	}()

	rootfs := filepath.Join(d.baseDir, "rootfs")

	// Event-driven (AF_NETLINK <1s) + adaptive low-power background watcher:
	// 12s when hotspot or active host accel is running; 30s when idle to minimize standby wakeups.
	go func() {
		interval := 12 * time.Second
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			fromNetlink := false
			select {
			case <-stopWatchCh:
				return
			case <-netlinkCh:
				fromNetlink = true
				invalidateHotspotCache()
			case <-timer.C:
			}
			d.mu.Lock()
			stopping := d.stopping
			d.mu.Unlock()
			if stopping {
				return
			}
			if !isRootfsInstalled(rootfs) {
				if !fromNetlink {
					timer.Reset(30 * time.Second)
				}
				continue
			}
			if !fromNetlink {
				syncResolvConf(rootfs)
			}
			hasAccel := d.bridge.hasActiveAccelFeatures()
			if !fromNetlink && hasAccel {
				d.bridge.syncAccelRuntime()
			}
			rt, _, _ := d.bridge.syncHotspotFiles()
			if !fromNetlink && rt.Active {
				d.bridge.tickHotspotIdle()
			}
			cfg := loadRuntimeConfig(d.baseDir)
			wantIP := ""
			wantFixed := ""
			if cfg.ListenLAN && rt.Active {
				if rt.IP != "" {
					wantIP = rt.IP
				}
				if rt.FixedIP != "" {
					wantFixed = rt.FixedIP
				}
			}
			d.mu.Lock()
			changed := (d.cmd != nil && (wantIP != d.curLanIP || wantFixed != d.curFixedIP || cfg.Port != d.curPort))
			d.mu.Unlock()
			if changed {
				select {
				case d.reloadCh <- struct{}{}:
				default:
				}
			}
			if !fromNetlink {
				if rt.Active || hasAccel {
					interval = 12 * time.Second
				} else {
					interval = 30 * time.Second
				}
				timer.Reset(interval)
			}
		}
	}()

	backoff := 2 * time.Second
	for {
		d.mu.Lock()
		if d.stopping {
			d.mu.Unlock()
			return 0
		}
		d.mu.Unlock()

		if !isRootfsInstalled(rootfs) {
			updateModulePropDesc("Not Initialized — tap Open to bootstrap")
			select {
			case <-d.reloadCh:
			case <-time.After(15 * time.Second):
			}
			continue
		}

		cfg := loadRuntimeConfig(d.baseDir)
		invalidateHotspotCache()
		rt, _, _ := d.bridge.syncHotspotFiles()
		lanIP := ""
		fixedIP := ""
		if cfg.ListenLAN && rt.Active {
			if rt.IP != "" {
				lanIP = rt.IP
			}
			if rt.FixedIP != "" {
				fixedIP = rt.FixedIP
			}
		}
		extraEnv := []string{
			fmt.Sprintf("BIXI_OWRT_PORT=%d", cfg.Port),
			"BIXI_OWRT_LISTEN_LAN=" + boolTo01(cfg.ListenLAN && (lanIP != "" || fixedIP != "")),
			"BIXI_OWRT_LAN_IP=" + lanIP,
			"BIXI_OWRT_FIXED_IP=" + fixedIP,
		}
		logPath := filepath.Join(runDir, "container.log")
		rotateLogIfLarge(logPath, maxDaemonLogSize)
		logFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if logFile != nil {
			_, _ = fmt.Fprintf(logFile, "=== container start %s (port=%d lan=%s fixed=%s) ===\n",
				time.Now().Format("2006-01-02 15:04:05"), cfg.Port, lanIP, fixedIP)
		}

		startedAt := time.Now()
		cmd := startContainerCmd(d.baseDir, extraEnv, []string{"/usr/libexec/bixi-container-init"}, true)
		if logFile != nil {
			cmd.Stdout = logFile
			cmd.Stderr = logFile
		}
		if err := cmd.Start(); err != nil {
			if logFile != nil {
				logFile.Close()
			}
			fmt.Fprintf(os.Stderr, "bixi-owrtd: container start failed: %v\n", err)
			updateModulePropDesc("Error starting container")
			time.Sleep(backoff)
			if backoff < 15*time.Second {
				backoff *= 2
			}
			continue
		}

		d.mu.Lock()
		d.cmd = cmd
		d.curLanIP = lanIP
		d.curFixedIP = fixedIP
		d.curPort = cfg.Port
		d.mu.Unlock()

		_ = os.WriteFile(containerPidPath, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o644)
		displayLanIP := nonEmpty(fixedIP, lanIP)
		if displayLanIP != "" {
			updateModulePropDesc(fmt.Sprintf("Running :%d | LAN %s:%d", cfg.Port, displayLanIP, cfg.Port))
		} else {
			updateModulePropDesc(fmt.Sprintf("Running 127.0.0.1:%d | LAN %s", cfg.Port, onOff(cfg.ListenLAN)))
		}

		doneCh := make(chan error, 1)
		go func() {
			doneCh <- cmd.Wait()
		}()

		select {
		case <-doneCh:
			if logFile != nil {
				logFile.Close()
			}
			d.mu.Lock()
			d.cmd = nil
			stopping := d.stopping
			d.mu.Unlock()
			_ = os.Remove(containerPidPath)
			if stopping {
				return 0
			}
			if time.Since(startedAt) >= 30*time.Second {
				backoff = 2 * time.Second
			}
			time.Sleep(backoff)
			if backoff < 15*time.Second {
				backoff *= 2
			}
		case <-d.reloadCh:
			// Coalesce back-to-back reload triggers (e.g., RPC + Netlink) into a single restart.
			drainTimer := time.NewTimer(250 * time.Millisecond)
		drainLoop:
			for {
				select {
				case <-d.reloadCh:
				case <-drainTimer.C:
					break drainLoop
				}
			}
			drainTimer.Stop()
			backoff = 2 * time.Second
			killProcessGroup(cmd.Process.Pid, 4*time.Second)
			<-doneCh
			if logFile != nil {
				logFile.Close()
			}
			d.mu.Lock()
			d.cmd = nil
			d.mu.Unlock()
			_ = os.Remove(containerPidPath)
		}
	}
}

func boolTo01(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func onOff(b bool) string {
	if b {
		return "AUTO"
	}
	return "OFF"
}

func buildStatusObj(baseDir string) map[string]any {
	cfg := loadRuntimeConfig(baseDir)
	runDir := filepath.Join(baseDir, "run")
	rootfs := filepath.Join(baseDir, "rootfs")
	dpid := readPidFile(filepath.Join(runDir, "daemon.pid"))
	cpid := readPidFile(filepath.Join(runDir, "container.pid"))
	dAlive := pidAlive(dpid)
	cAlive := pidAlive(cpid)
	installed := isRootfsInstalled(rootfs)
	bootstrapping := isLockHeld(filepath.Join(runDir, "bootstrap.lock"))
	bsStatus := readJSONMap(filepath.Join(runDir, "bootstrap.status"))
	if bsStatus != nil && !bootstrapping && jsonStr(bsStatus["state"]) == "running" {
		bsStatus["state"] = "error"
		bsStatus["error"] = "bootstrap process exited unexpectedly"
	}
	pwdEmpty := installed && isRootPasswordEmpty(rootfs)
	sockReady := false
	if st, err := os.Stat(filepath.Join(runDir, "bridge.sock")); err == nil && (st.Mode()&os.ModeSocket != 0) {
		sockReady = true
	}
	rt := detectHotspotRuntime()
	hsStatus := readJSONMap(filepath.Join(runDir, "hotspot", "status.json"))
	fixedActive := rt.Active && cfg.FixedLanIP != "" && ifaceHasIPv4(rt.Iface, cfg.FixedLanIP)
	fixedConflict := ""
	if hsStatus != nil {
		fixedConflict = jsonStr(hsStatus["fixed_ip_conflict"])
	}
	dynURL := ""
	fixedURL := ""
	lanURL := ""
	if cfg.ListenLAN && rt.Active {
		if rt.IP != "" {
			dynURL = fmt.Sprintf("http://%s:%d", rt.IP, cfg.Port)
		}
		if fixedActive {
			fixedURL = fmt.Sprintf("http://%s:%d", cfg.FixedLanIP, cfg.Port)
			lanURL = fixedURL
		} else {
			lanURL = dynURL
		}
	}
	return map[string]any{
		"ok":                  true,
		"installed":           installed,
		"bootstrapping":       bootstrapping,
		"bootstrap_status":    bsStatus,
		"root_password_empty": pwdEmpty,
		"daemon_running":      dAlive,
		"daemon_pid":          dpid,
		"container_running":   cAlive,
		"container_pid":       cpid,
		"bridge_ready":        sockReady,
		"port":                cfg.Port,
		"listen_lan":          cfg.ListenLAN,
		"auto_start":          cfg.AutoStart,
		"fixed_lan_ip":        cfg.FixedLanIP,
		"fixed_lan_active":    fixedActive,
		"fixed_lan_url":       fixedURL,
		"fixed_lan_conflict":  fixedConflict,
		"dynamic_lan_url":     dynURL,
		"local_url":           fmt.Sprintf("http://127.0.0.1:%d", cfg.Port),
		"lan_url":             lanURL,
		"hotspot_active":      rt.Active,
		"hotspot_iface":       rt.Iface,
		"hotspot_ip":          rt.IP,
		"owrt_version":        owrtVersion,
	}
}

func stopDaemon(baseDir string) {
	runDir := filepath.Join(baseDir, "run")
	if cpid := readPidFile(filepath.Join(runDir, "container.pid")); cpid > 1 {
		killProcessGroup(cpid, 3*time.Second)
		_ = os.Remove(filepath.Join(runDir, "container.pid"))
	}
	if dpid := readPidFile(filepath.Join(runDir, "daemon.pid")); dpid > 1 && pidAlive(dpid) {
		_ = syscall.Kill(dpid, syscall.SIGTERM)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && pidAlive(dpid) {
			time.Sleep(100 * time.Millisecond)
		}
		if pidAlive(dpid) {
			_ = syscall.Kill(dpid, syscall.SIGKILL)
			time.Sleep(100 * time.Millisecond)
		}
		_ = os.Remove(filepath.Join(runDir, "daemon.pid"))
	}
	updateModulePropDesc("Stopped")
}

func startDaemonBg(baseDir string) error {
	runDir := filepath.Join(baseDir, "run")
	_ = os.MkdirAll(runDir, 0o750)
	if dpid := readPidFile(filepath.Join(runDir, "daemon.pid")); dpid > 1 && pidAlive(dpid) {
		detachPidFromAppCgroup(dpid)
		_ = syscall.Kill(dpid, syscall.SIGHUP)
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		self = filepath.Join(baseDir, "bin", "bixi-owrtd")
	}
	logPath := filepath.Join(runDir, "daemon.log")
	rotateLogIfLarge(logPath, maxDaemonLogSize)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	devNull, _ := os.Open(os.DevNull)
	cmd := exec.Command(self, "--base", baseDir, "daemon")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if devNull != nil {
		cmd.Stdin = devNull
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		if devNull != nil {
			devNull.Close()
		}
		return err
	}
	detachPidFromAppCgroup(cmd.Process.Pid)
	logFile.Close()
	if devNull != nil {
		devNull.Close()
	}
	return nil
}

func startBootstrapBg(baseDir string, fresh bool, mirror string, noStart bool, offline bool) error {
	runDir := filepath.Join(baseDir, "run")
	_ = os.MkdirAll(runDir, 0o750)
	if isLockHeld(filepath.Join(runDir, "bootstrap.lock")) {
		return fmt.Errorf("another bootstrap is already running")
	}
	self, err := os.Executable()
	if err != nil {
		self = filepath.Join(baseDir, "bin", "bixi-owrtd")
	}
	logPath := filepath.Join(runDir, "bootstrap.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	devNull, _ := os.Open(os.DevNull)
	args := []string{"--base", baseDir, "bootstrap"}
	if fresh {
		args = append(args, "--fresh")
	}
	if mirror != "" {
		args = append(args, "--mirror", mirror)
	}
	if noStart {
		args = append(args, "--no-start")
	}
	if offline {
		args = append(args, "--offline")
	}
	writeBootstrapStatus(baseDir, "running", "starting", "", time.Now().Unix())
	cmd := exec.Command(self, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if devNull != nil {
		cmd.Stdin = devNull
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		if devNull != nil {
			devNull.Close()
		}
		writeBootstrapStatus(baseDir, "error", "failed", err.Error(), time.Now().Unix())
		return err
	}
	detachPidFromAppCgroup(cmd.Process.Pid)
	logFile.Close()
	if devNull != nil {
		devNull.Close()
	}
	return nil
}

func main() {
	initAndroidNet()

	baseDir := flag.String("base", defaultBaseDir, "Base directory for OpenWrt runtime & rootfs")
	flag.Parse()
	args := flag.Args()
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: bixi-owrtd [--base DIR] <daemon|start|stop|restart|reload|status|status-json|bootstrap|config-set|qmi-probe|exec|shell>")
		os.Exit(2)
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "_container-init":
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
		if err := runContainerInit(*baseDir, rest); err != nil {
			fmt.Fprintf(os.Stderr, "bixi-owrtd _container-init: %v\n", err)
			os.Exit(1)
		}
	case "daemon":
		sup := &daemonSupervisor{baseDir: *baseDir}
		os.Exit(sup.run())
	case "start":
		if err := startDaemonBg(*baseDir); err != nil {
			fmt.Fprintf(os.Stderr, "start failed: %v\n", err)
			os.Exit(1)
		}
		time.Sleep(800 * time.Millisecond)
		fmt.Println("bixi-openwrt started")
	case "stop":
		stopDaemon(*baseDir)
		fmt.Println("bixi-openwrt stopped")
	case "restart":
		stopDaemon(*baseDir)
		if err := startDaemonBg(*baseDir); err != nil {
			fmt.Fprintf(os.Stderr, "restart failed: %v\n", err)
			os.Exit(1)
		}
		time.Sleep(800 * time.Millisecond)
		fmt.Println("bixi-openwrt restarted")
	case "reload":
		if dpid := readPidFile(filepath.Join(*baseDir, "run", "daemon.pid")); dpid > 1 && pidAlive(dpid) {
			detachPidFromAppCgroup(dpid)
			_ = syscall.Kill(dpid, syscall.SIGHUP)
			fmt.Println("reload signaled")
		} else {
			if err := startDaemonBg(*baseDir); err != nil {
				fmt.Fprintf(os.Stderr, "start failed: %v\n", err)
				os.Exit(1)
			}
			fmt.Println("daemon started")
		}
	case "status-json":
		raw, _ := json.MarshalIndent(buildStatusObj(*baseDir), "", "  ")
		fmt.Println(string(raw))
	case "status":
		st := buildStatusObj(*baseDir)
		fmt.Printf("Installed : %v (OpenWrt %s)\n", st["installed"], st["owrt_version"])
		fmt.Printf("Daemon    : running=%v pid=%v bridge=%v\n", st["daemon_running"], st["daemon_pid"], st["bridge_ready"])
		fmt.Printf("Container : running=%v pid=%v\n", st["container_running"], st["container_pid"])
		fmt.Printf("Local URL : %s\n", st["local_url"])
		if lu := jsonStr(st["lan_url"]); lu != "" {
			extra := fmt.Sprintf("iface=%s", st["hotspot_iface"])
			if st["fixed_lan_active"] == true {
				extra += ", fixed"
				if du := jsonStr(st["dynamic_lan_url"]); du != "" && du != lu {
					extra += ", dyn=" + du
				}
			}
			fmt.Printf("LAN URL   : %s (%s)\n", lu, extra)
		} else {
			fmt.Printf("LAN URL   : inactive (listen_lan=%v, fixed_ip=%q, hotspot_active=%v)\n", st["listen_lan"], st["fixed_lan_ip"], st["hotspot_active"])
		}
	case "qmi-probe":
		b := NewBridgeServer(*baseDir)
		imeis := readAndroidIMEIs()
		st0 := b.handleQmiStatus(0)
		st1 := b.handleQmiStatus(1)
		summarizeLive := func(st map[string]any) map[string]any {
			return map[string]any{
				"serving":      st["serving"],
				"signal":       st["signal"],
				"carriers":     st["carriers"],
				"nr_ca_count":  st["nr_ca_count"],
				"lte_ca_count": st["lte_ca_count"],
				"total_bw_mhz": st["total_bw_mhz"],
				"ca_summary":   st["ca_summary"],
				"is_5ga":       st["is_5ga"],
				"nr_rrc":       st["nr_rrc"],
				"lte_rrc":      st["lte_rrc"],
				"phy_channel":  st["phy_channel"],
				"ident":        st["ident"],
			}
		}
		rmnets := scanRmnetIfaces()
		dataIface, _, _, dataApn, defIface, dataDNS := detectActiveCellularWithDefault(rmnets)
		out := map[string]any{
			"imeis":         imeis,
			"data_iface":    dataIface,
			"default_iface": defIface,
			"data_apn":      dataApn,
			"data_dns":      dataDNS,
			"rmnets":        rmnets,
			"slot0":         b.handleLockGet(0),
			"slot1":         b.handleLockGet(1),
			"live0":         summarizeLive(st0),
			"live1":         summarizeLive(st1),
		}
		if dpid := readPidFile(filepath.Join(*baseDir, "run", "daemon.pid")); dpid > 1 {
			out["daemon_cgroup"] = readTrim(fmt.Sprintf("/proc/%d/cgroup", dpid))
		}
		raw, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(raw))
	case "config-set":
		fs := flag.NewFlagSet("config-set", flag.ExitOnError)
		port := fs.Int("port", -1, "HTTP listen port")
		lan := fs.String("listen-lan", "", "Listen on hotspot LAN IP (0 or 1)")
		auto := fs.String("auto-start", "", "Auto start on boot (0 or 1)")
		fixedIP := fs.String("fixed-ip", "", "Fixed hotspot host IPv4 (e.g. 192.168.43.1, or 'off' to disable)")
		_ = fs.Parse(rest)
		fixedSet := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "fixed-ip" {
				fixedSet = true
			}
		})
		cfg := loadRuntimeConfig(*baseDir)
		if *port > 0 {
			cfg.Port = *port
		}
		if *lan != "" {
			cfg.ListenLAN = (*lan == "1" || strings.EqualFold(*lan, "true"))
		}
		if *auto != "" {
			cfg.AutoStart = (*auto == "1" || strings.EqualFold(*auto, "true"))
		}
		if fixedSet {
			cleanIP, err := validateFixedLanIP(*fixedIP)
			if err != nil {
				fmt.Fprintf(os.Stderr, "config-set error: %v\n", err)
				os.Exit(1)
			}
			cfg.FixedLanIP = cleanIP
		}
		if err := saveRuntimeConfig(*baseDir, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "config-set error: %v\n", err)
			os.Exit(1)
		}
		if dpid := readPidFile(filepath.Join(*baseDir, "run", "daemon.pid")); dpid > 1 && pidAlive(dpid) {
			_ = syscall.Kill(dpid, syscall.SIGHUP)
		}
		raw, _ := json.Marshal(cfg)
		fmt.Printf("OK: %s\n", string(raw))
	case "bootstrap":
		detachPidFromAppCgroup(os.Getpid())
		fs := flag.NewFlagSet("bootstrap", flag.ExitOnError)
		fresh := fs.Bool("fresh", false, "Wipe and reinstall OpenWrt rootfs from scratch")
		mirror := fs.String("mirror", "", "Optional custom OpenWrt rootfs tarball URL")
		noStart := fs.Bool("no-start", false, "Do not auto-start daemon after bootstrap")
		offline := fs.Bool("offline", false, "Skip online apk package checks during in-place upgrade")
		bg := fs.Bool("bg", false, "Detach and run bootstrap in background (immune to Android app cgroup freezer)")
		_ = fs.Parse(rest)
		if *bg {
			if err := startBootstrapBg(*baseDir, *fresh, *mirror, *noStart, *offline); err != nil {
				fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
				os.Exit(1)
			}
			fmt.Println("bootstrap started in background")
			return
		}
		lockFile, err := acquireFileLock(filepath.Join(*baseDir, "run", "bootstrap.lock"), true)
		if err != nil {
			fmt.Fprintln(os.Stderr, "ERROR: another bootstrap is already running")
			os.Exit(1)
		}
		defer func() {
			_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
			lockFile.Close()
		}()
		stopDaemon(*baseDir)
		if err := bootstrapOpenWrt(*baseDir, *fresh, *mirror, *offline, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
			os.Exit(1)
		}
		if !*noStart {
			if err := startDaemonBg(*baseDir); err != nil {
				fmt.Fprintf(os.Stderr, "WARN: start daemon failed: %v\n", err)
			} else {
				time.Sleep(1200 * time.Millisecond)
				st := buildStatusObj(*baseDir)
				fmt.Printf("==> OpenWrt LuCI ready at %s\n", st["local_url"])
			}
		}
	case "exec":
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
		if len(rest) == 0 {
			fmt.Fprintln(os.Stderr, "Usage: bixi-owrtd exec -- <cmd> [args...]")
			os.Exit(2)
		}
		if err := runInContainer(*baseDir, rest, os.Stdout, os.Stderr, os.Stdin); err != nil {
			os.Exit(1)
		}
	case "shell":
		if err := runInContainer(*baseDir, []string{"/bin/ash", "-l"}, os.Stdout, os.Stderr, os.Stdin); err != nil {
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand: %s\n", sub)
		os.Exit(2)
	}
}
