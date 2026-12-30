package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed euicc_trust/*.pem
var euiccTrustFS embed.FS

const (
	euiccISDR      = "A0000005591010FFFFFFFF8900000100"
	euiccESTK      = "A06573746B6D65FFFFFFFFFFFF6D6774"
	euiccHTTPLimit = 16 * 1024 * 1024 // 16 MiB max SM-DP+ payload
	euiccMaxLine   = 32 * 1024 * 1024 // 32 MiB max stdout JSON line
)

var (
	euiccSEAIDs = []string{
		"A06573746B6D65FFFF4953442D522030",
		"A06573746B6D65FFFF4953442D522031",
	}
	euiccCompatAIDs = []string{
		"A0000005591010FFFFFFFF8900050500",
		"A0000005591010FFFFFFFF8900000177",
		"A0000005591010FFFFFFFF8900000188",
	}
	// Auto-probe ISD-R AID list: do NOT include euiccESTK management applet (...6D6774), which is not an ISD-R.
	euiccAllAIDs = []string{
		euiccISDR,
		"A06573746B6D65FFFF4953442D522030",
		"A06573746B6D65FFFF4953442D522031",
		"A0000005591010FFFFFFFF8900050500",
		"A0000005591010FFFFFFFF8900000177",
		"A0000005591010FFFFFFFF8900000188",
	}

	reEuiccEID        = regexp.MustCompile(`^[0-9]{32}$`)
	reEuiccICCID      = regexp.MustCompile(`^[0-9]{18,22}$`)
	reEuiccJobID      = regexp.MustCompile(`^[0-9a-f]{32}$`)
	reEuiccStage      = regexp.MustCompile(`^[a-z0-9_]{1,80}$`)
	reEuiccHost       = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9.-]{0,251}[a-zA-Z0-9])?$`)
	reEuiccHex        = regexp.MustCompile(`^[0-9a-fA-F]*$`)
	reEuiccLpaSecret  = regexp.MustCompile(`(?i)LPA:1\$\S+`)
	reEuiccLongHex    = regexp.MustCompile(`\b[0-9a-fA-F]{16,}\b`)
	reEuiccCtrlChars  = regexp.MustCompile(`[\x00-\x1f\x7f]+`)
	reEuiccSpaces     = regexp.MustCompile(`\s+`)
	euiccPublicJobKey = []string{
		"ok", "job", "slot", "action", "state", "stage", "preview", "metadata",
		"write", "result", "submitted", "error", "aid", "remove", "diagnostic", "warning",
	}
)

type euiccError struct {
	Code       string
	Diagnostic string
}

func (e *euiccError) Error() string {
	if e.Diagnostic != "" {
		return e.Code + ": " + e.Diagnostic
	}
	return e.Code
}

type euiccJobReq struct {
	Job          string
	Slot         int
	Action       string
	Transport    string
	AID          string
	ScanSE       bool
	EID          string
	ExpectedEID  string
	ICCID        string
	Nickname     string
	Activation   string
	Confirmation string
	Confirm      string
	Sequences    []int
	HasSequences bool
	Remove       bool
}

type euiccJobControl struct {
	mu           sync.Mutex
	cancelOnce   sync.Once
	cancelCh     chan struct{}
	previewCh    chan bool
	proc         *exec.Cmd
	autoConfirm  bool
	awaitPreview bool
}

func newEuiccJobControl(autoConfirm bool) *euiccJobControl {
	return &euiccJobControl{
		cancelCh:    make(chan struct{}),
		previewCh:   make(chan bool, 1),
		autoConfirm: autoConfirm,
	}
}

func (c *euiccJobControl) cancel() {
	c.cancelOnce.Do(func() {
		close(c.cancelCh)
	})
	c.mu.Lock()
	proc := c.proc
	c.mu.Unlock()
	if proc != nil && proc.Process != nil {
		_ = syscall.Kill(-proc.Process.Pid, syscall.SIGINT)
	}
}

func (c *euiccJobControl) isCancelled() bool {
	select {
	case <-c.cancelCh:
		return true
	default:
		return false
	}
}

func (c *euiccJobControl) setProc(cmd *exec.Cmd) {
	c.mu.Lock()
	c.proc = cmd
	c.mu.Unlock()
}

type lpacCapEntry struct {
	mtime int64
	size  int64
	ok    bool
}

var (
	euiccOpMu     sync.Mutex
	euiccJobsMu   sync.Mutex
	euiccJobsMem  = map[string]map[string]any{}
	euiccControls = map[string]*euiccJobControl{}

	lpacCapMu    sync.Mutex
	lpacCapCache = map[string]lpacCapEntry{}

	euiccCertOnce sync.Once
	euiccCerts    *x509.CertPool
)

// ---------- Trust Store & Android-Aware Public HTTPS Executor (LPAC_HTTP=stdio) ----------

func loadEuiccCertPool() *x509.CertPool {
	euiccCertOnce.Do(func() {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		// Load Android system CA certificates (both APEX conscrypt on Android 14-17 and legacy /system path).
		for _, dir := range []string{"/apex/com.android.conscrypt/cacerts", "/system/etc/security/cacerts"} {
			entries, derr := os.ReadDir(dir)
			if derr != nil {
				continue
			}
			for _, ent := range entries {
				if ent.IsDir() {
					continue
				}
				if raw, rerr := os.ReadFile(filepath.Join(dir, ent.Name())); rerr == nil {
					_ = pool.AppendCertsFromPEM(raw)
				}
			}
		}
		// Append embedded GSMA / China SM-DP+ / Entrust CI root certificates.
		if files, ferr := euiccTrustFS.ReadDir("euicc_trust"); ferr == nil {
			for _, f := range files {
				if f.IsDir() || !strings.HasSuffix(f.Name(), ".pem") {
					continue
				}
				if raw, rerr := euiccTrustFS.ReadFile("euicc_trust/" + f.Name()); rerr == nil {
					_ = pool.AppendCertsFromPEM(raw)
				}
			}
		}
		euiccCerts = pool
	})
	return euiccCerts
}

func isGlobalPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() ||
		ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		// Reject CGNAT 100.64.0.0/10, IETF 192.0.0.0/24, TEST-NETs, benchmark 198.18.0.0/15, 0.0.0.0/8, 240.0.0.0/4.
		if ip4[0] == 0 || ip4[0] >= 240 {
			return false
		}
		if ip4[0] == 100 && (ip4[1]&0xc0) == 64 {
			return false
		}
		if ip4[0] == 192 && ip4[1] == 0 && (ip4[2] == 0 || ip4[2] == 2) {
			return false
		}
		if ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19) {
			return false
		}
		if ip4[0] == 198 && ip4[1] == 51 && ip4[2] == 100 {
			return false
		}
		if ip4[0] == 203 && ip4[1] == 0 && ip4[2] == 113 {
			return false
		}
		return true
	}
	// IPv6: reject documentation 2001:db8::/32 and unique local fc00::/7 (already caught by IsPrivate)
	if len(ip) == net.IPv6len && ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0x0d && ip[3] == 0xb8 {
		return false
	}
	return true
}

// isAllowedEuiccDialIP allows globally routable IPs, and when dialing a verified hostname over TLS+SNI
// also allows transparent proxy Fake-IP ranges (Clash/Mihomo/sing-box 198.18.0.0/15, fc00::/18) and
// well-known NAT64 (64:ff9b::/96) while still blocking loopback/RFC1918/link-local/fd00::/8 LAN SSRF.
func isAllowedEuiccDialIP(ip net.IP, isHostname bool) bool {
	if ip == nil {
		return false
	}
	if isGlobalPublicIP(ip) {
		return true
	}
	if !isHostname {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		return ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19)
	}
	if len(ip) == net.IPv6len {
		// Clash/Mihomo IPv6 fake-ip pool (fc00::/18) — excludes fd00::/8 private LAN ULA
		if ip[0] == 0xfc && ip[1] == 0x00 && (ip[2]&0xc0) == 0x00 {
			return true
		}
		// RFC 6052 Well-Known NAT64 prefix 64:ff9b::/96 (embedded IPv4 must be public or Fake-IP)
		if ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b &&
			ip[4] == 0 && ip[5] == 0 && ip[6] == 0 && ip[7] == 0 &&
			ip[8] == 0 && ip[9] == 0 && ip[10] == 0 && ip[11] == 0 {
			embedded := net.IPv4(ip[12], ip[13], ip[14], ip[15])
			return isGlobalPublicIP(embedded) || (embedded[0] == 198 && (embedded[1] == 18 || embedded[1] == 19))
		}
	}
	return false
}

func resolveEuiccHost(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	dnsServers := detectAndroidDNS()
	// Always append reliable fallback DNS servers after Android's active DNS list.
	for _, fb := range []string{"223.5.5.5", "119.29.29.29", "8.8.8.8"} {
		found := false
		for _, s := range dnsServers {
			if s == fb {
				found = true
				break
			}
		}
		if !found {
			dnsServers = append(dnsServers, fb)
		}
	}

	var lastErr error
	// Try Android DNS resolvers directly first (Android has no /etc/resolv.conf).
	for _, srv := range dnsServers {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		srvAddr := net.JoinHostPort(srv, "53")
		r := &net.Resolver{
			PreferGo: true,
			Dial: func(dctx context.Context, network, _ string) (net.Conn, error) {
				d := net.Dialer{Timeout: 4 * time.Second}
				return d.DialContext(dctx, network, srvAddr)
			},
		}
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		addrs, err := r.LookupIPAddr(qctx, host)
		cancel()
		if err == nil && len(addrs) > 0 {
			out := make([]net.IP, 0, len(addrs))
			for _, a := range addrs {
				out = append(out, a.IP)
			}
			return out, nil
		}
		if err != nil {
			lastErr = err
		}
	}
	// Final fallback: default Go resolver (works on non-Android Linux / unit test hosts).
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err == nil && len(addrs) > 0 {
		out := make([]net.IP, 0, len(addrs))
		for _, a := range addrs {
			out = append(out, a.IP)
		}
		return out, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, err
}

func validateEuiccHTTPRequest(req map[string]any) (targetURL *url.URL, body []byte, hdrs http.Header, err *euiccError) {
	rawURL, ok := req["url"].(string)
	if !ok || rawURL == "" || len(rawURL) > 2048 {
		return nil, nil, nil, &euiccError{Code: "server_address"}
	}
	for i := 0; i < len(rawURL); i++ {
		if rawURL[i] < 32 || rawURL[i] == 127 {
			return nil, nil, nil, &euiccError{Code: "server_address"}
		}
	}
	u, perr := url.Parse(rawURL)
	if perr != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, nil, nil, &euiccError{Code: "server_address"}
	}
	if p := u.Port(); p != "" && p != "443" {
		return nil, nil, nil, &euiccError{Code: "server_address"}
	}

	txHex := ""
	if v, exists := req["tx"]; exists && v != nil {
		s, ok := v.(string)
		if !ok || len(s) > 2*euiccHTTPLimit || !reEuiccHex.MatchString(s) || len(s)%2 != 0 {
			return nil, nil, nil, &euiccError{Code: "server_request"}
		}
		txHex = s
	}
	if txHex != "" {
		b, herr := hex.DecodeString(txHex)
		if herr != nil {
			return nil, nil, nil, &euiccError{Code: "server_request"}
		}
		body = b
	}

	hdrs = make(http.Header)
	if rawH, exists := req["headers"]; exists && rawH != nil {
		arr, ok := rawH.([]any)
		if !ok || len(arr) > 16 {
			return nil, nil, nil, &euiccError{Code: "server_request"}
		}
		for _, item := range arr {
			h, ok := item.(string)
			if !ok || len(h) > 1024 || strings.ContainsAny(h, "\r\n") {
				return nil, nil, nil, &euiccError{Code: "server_request"}
			}
			idx := strings.IndexByte(h, ':')
			if idx <= 0 {
				return nil, nil, nil, &euiccError{Code: "server_request"}
			}
			k := strings.TrimSpace(h[:idx])
			v := strings.TrimSpace(h[idx+1:])
			switch strings.ToLower(k) {
			case "content-type", "user-agent", "x-admin-protocol", "accept", "accept-encoding":
				hdrs.Set(k, v)
			case "content-length", "host":
				// Managed safely by Go net/http based on target URL and body length
			default:
				return nil, nil, nil, &euiccError{Code: "server_request"}
			}
		}
	}
	return u, body, hdrs, nil
}

func classifyEuiccHTTPError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "server_timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "server_timeout"
	}
	var certInvalid x509.CertificateInvalidError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var recErr tls.RecordHeaderError
	if errors.As(err, &certInvalid) || errors.As(err, &unknownAuth) ||
		errors.As(err, &hostErr) || errors.As(err, &recErr) {
		return "server_tls"
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "x509:") || strings.Contains(low, "tls:") ||
		strings.Contains(low, "certificate") || strings.Contains(low, "handshake") {
		return "server_tls"
	}
	if strings.Contains(low, "timeout") || strings.Contains(low, "timed out") {
		return "server_timeout"
	}
	return "server_unavailable"
}

func euiccDoHTTP(ctx context.Context, req map[string]any) (map[string]any, *euiccError) {
	u, body, hdrs, verr := validateEuiccHTTPRequest(req)
	if verr != nil {
		return nil, verr
	}
	host := u.Hostname()
	isHostname := net.ParseIP(host) == nil
	ips, rerr := resolveEuiccHost(ctx, host)
	if rerr != nil {
		return nil, &euiccError{Code: classifyEuiccHTTPError(rerr), Diagnostic: sanitizeEuiccDiag([]string{rerr.Error()})}
	}
	if len(ips) == 0 {
		return nil, &euiccError{Code: "server_address"}
	}
	// Filter & verify resolved IPs; allow transparent proxy Fake-IP/NAT64 for hostnames with strict TLS+SNI.
	allowed := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if !isAllowedEuiccDialIP(ip, isHostname) {
			return nil, &euiccError{Code: "server_address"}
		}
		allowed = append(allowed, ip)
	}
	// Prefer IPv4 first to avoid slow IPv6 blackhole timeouts on mobile/proxy networks.
	sort.SliceStable(allowed, func(i, j int) bool {
		return (allowed[i].To4() != nil) && (allowed[j].To4() == nil)
	})

	pool := loadEuiccCertPool()
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(dctx context.Context, network, _ string) (net.Conn, error) {
			var dialErr error
			d := net.Dialer{Timeout: 12 * time.Second}
			for _, ip := range allowed {
				conn, err := d.DialContext(dctx, "tcp", net.JoinHostPort(ip.String(), "443"))
				if err == nil {
					return conn, nil
				}
				dialErr = err
			}
			if dialErr != nil {
				return nil, dialErr
			}
			return nil, errors.New("no reachable address")
		},
		TLSClientConfig: &tls.Config{
			ServerName: host,
			RootCAs:    pool,
			MinVersion: tls.VersionTLS12,
		},
		TLSHandshakeTimeout: 15 * time.Second,
		DisableKeepAlives:   true,
	}
	defer tr.CloseIdleConnections()

	timeout := 40 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < timeout {
			timeout = rem
		}
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, &euiccError{Code: "server_request"}
	}
	hreq.Header = hdrs

	resp, err := client.Do(hreq)
	if err != nil {
		return nil, &euiccError{Code: classifyEuiccHTTPError(err), Diagnostic: sanitizeEuiccDiag([]string{err.Error()})}
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, euiccHTTPLimit+1))
	if err != nil {
		return nil, &euiccError{Code: classifyEuiccHTTPError(err), Diagnostic: sanitizeEuiccDiag([]string{err.Error()})}
	}
	if len(respBytes) > euiccHTTPLimit {
		return nil, &euiccError{Code: "server_reply"}
	}

	return map[string]any{
		"rcode": resp.StatusCode,
		"rx":    strings.ToUpper(hex.EncodeToString(respBytes)),
	}, nil
}

// ---------- Binary Discovery, Validation & Cleaning ----------

func lpacSupportsQmiAndStdio(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || (st.Mode()&0o111) == 0 {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	mtime := st.ModTime().UnixNano()
	size := st.Size()

	lpacCapMu.Lock()
	if c, ok := lpacCapCache[absPath]; ok && c.mtime == mtime && c.size == size {
		lpacCapMu.Unlock()
		return c.ok
	}
	lpacCapMu.Unlock()

	ok := false
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, absPath, "driver", "list")
	cmd.Env = []string{
		"PATH=/system/bin:/system/xbin:/sbin:/usr/bin:/bin",
		"LPAC_APDU=stdio",
		"LPAC_HTTP=stdio",
	}
	out, err := cmd.Output()
	if err == nil {
		for _, ln := range strings.Split(string(out), "\n") {
			ln = strings.TrimSpace(ln)
			if ln == "" {
				continue
			}
			var obj map[string]any
			if json.Unmarshal([]byte(ln), &obj) != nil {
				continue
			}
			payload, _ := obj["payload"].(map[string]any)
			if payload == nil {
				continue
			}
			apduList, _ := payload["LPAC_APDU"].([]any)
			httpList, _ := payload["LPAC_HTTP"].([]any)
			hasQmi := false
			for _, v := range apduList {
				if s, _ := v.(string); s == "qmi_qrtr" {
					hasQmi = true
					break
				}
			}
			hasStdio := false
			for _, v := range httpList {
				if s, _ := v.(string); s == "stdio" {
					hasStdio = true
					break
				}
			}
			if hasQmi && hasStdio {
				ok = true
				break
			}
		}
	}

	lpacCapMu.Lock()
	lpacCapCache[absPath] = lpacCapEntry{mtime: mtime, size: size, ok: ok}
	lpacCapMu.Unlock()
	return ok
}

func findEuiccLpac(baseDir string) string {
	cands := []string{
		strings.TrimSpace(os.Getenv("BIXI_LPAC_BIN")),
		filepath.Join(baseDir, "bin", "bixi-lpac"),
		"/data/adb/bixi_openwrt/bin/bixi-lpac",
		"/usr/local/bin/bixi-lpac",
	}
	seen := map[string]bool{}
	for _, c := range cands {
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		if lpacSupportsQmiAndStdio(c) {
			return c
		}
	}
	return ""
}

func sanitizeEuiccDiag(lines []string) string {
	var nonEmptyLines []string
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln != "" {
			nonEmptyLines = append(nonEmptyLines, ln)
		}
	}
	if len(nonEmptyLines) == 0 {
		return ""
	}
	joined := strings.Join(nonEmptyLines, " | ")
	joined = reEuiccLpaSecret.ReplaceAllString(joined, "<REDACTED_LPA>")
	joined = reEuiccLongHex.ReplaceAllString(joined, "<HEX>")
	joined = reEuiccCtrlChars.ReplaceAllString(joined, " ")
	joined = strings.TrimSpace(reEuiccSpaces.ReplaceAllString(joined, " "))
	if len(joined) > 300 {
		joined = joined[:300]
	}
	return joined
}

func classifyLpacFailure(rc int, final map[string]any, errLines []string) string {
	errRaw := strings.Join(errLines, "\n")
	errLow := strings.ToLower(errRaw)
	lpaMsg := strings.ToLower(jsonStr(final["message"]))
	lpaData := strings.ToLower(fmt.Sprintf("%v", final["data"]))
	combined := errLow + "\n" + lpaMsg + "\n" + lpaData
	_ = rc

	if strings.Contains(errLow, "no apdu driver found") {
		return "lpac_missing"
	}
	if strings.Contains(errLow, "[err:qrtr_unavailable]") ||
		strings.Contains(errLow, "socket(af_qipcrtr)") ||
		strings.Contains(errLow, "uim service not found") ||
		strings.Contains(errLow, "getsockname failed") {
		return "qrtr_service_unavailable"
	}
	if strings.Contains(errLow, "[err:no_sim]") || strings.Contains(errLow, "qmi_err=0x0034") {
		return "no_sim"
	}
	if strings.Contains(errLow, "[err:aid_not_found]") ||
		strings.Contains(errLow, "sw=6a82") ||
		strings.Contains(errLow, "sw=6a88") ||
		strings.Contains(errLow, "sw=6999") ||
		strings.Contains(errLow, "qmi_err=0x0050") {
		return "not_euicc"
	}
	if strings.Contains(errLow, "[err:channel_range]") ||
		strings.Contains(errLow, "[err:channel_open]") ||
		strings.Contains(errLow, "qmi_err=0x0044") {
		return "channel_open_failed"
	}
	if strings.Contains(errLow, "[err:apdu_io]") ||
		strings.Contains(errLow, "send_apdu failed") ||
		strings.Contains(errLow, "response too short") {
		return "apdu_reply"
	}
	for _, tok := range []string{"ssl", "tls", "certificate", "cert verify", "cafile"} {
		if strings.Contains(combined, tok) {
			return "server_tls"
		}
	}
	for _, tok := range []string{"timed out", "operation timeout", "curl_timeout"} {
		if strings.Contains(combined, tok) {
			return "server_timeout"
		}
	}
	for _, tok := range []string{"es9p_", "could not resolve", "couldn't connect", "failed to connect", "http error"} {
		if strings.Contains(combined, tok) {
			return "server_unavailable"
		}
	}
	return "lpac_exec_failed"
}

func isAllowedEuiccAID(aid string) bool {
	if aid == "" || aid == euiccESTK {
		return true
	}
	for _, a := range euiccAllAIDs {
		if aid == a {
			return true
		}
	}
	return false
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 32 || s[i] == 127 {
			return true
		}
	}
	return false
}

func validateEuiccActivation(code string) (string, *euiccError) {
	code = strings.TrimSpace(code)
	parts := strings.Split(code, "$")
	if (len(parts) != 3 && len(parts) != 4 && len(parts) != 5) || parts[0] != "LPA:1" || len(code) > 2048 || !reEuiccHost.MatchString(parts[1]) {
		return "", &euiccError{Code: "activation_invalid"}
	}
	for i := 0; i < len(code); i++ {
		if code[i] < 33 || code[i] == 127 {
			return "", &euiccError{Code: "activation_invalid"}
		}
	}
	return code, nil
}

func validateEuiccJobReq(raw map[string]any) (*euiccJobReq, *euiccError) {
	if raw == nil {
		return nil, &euiccError{Code: "invalid_request"}
	}
	slot, ok := parseSlotArg(raw["slot"], -1)
	if !ok || (slot != 0 && slot != 1) {
		return nil, &euiccError{Code: "invalid_request"}
	}
	job := jsonStr(raw["job"])
	if !reEuiccJobID.MatchString(job) {
		return nil, &euiccError{Code: "invalid_request"}
	}
	// Container /usr/libexec/unisoc-modem/euicc sends eUICC sub-action in "op" because top-level "action" is "euicc_job_start".
	act := jsonStr(raw["op"])
	if act == "" {
		if a := jsonStr(raw["euicc_action"]); a != "" {
			act = a
		}
	}
	switch act {
	case "scan", "download", "enable", "disable", "delete", "nickname", "notifications":
	default:
		return nil, &euiccError{Code: "invalid_request"}
	}

	transport := jsonStr(raw["transport"])
	if transport == "" {
		transport = "csim"
	}
	if transport != "csim" && transport != "logical" {
		return nil, &euiccError{Code: "invalid_request"}
	}

	aid := jsonStr(raw["aid"])
	if !isAllowedEuiccAID(aid) {
		return nil, &euiccError{Code: "invalid_request"}
	}

	scanSE := false
	if v, exists := raw["scan_se"]; exists && v != nil {
		b, ok := v.(bool)
		if !ok {
			return nil, &euiccError{Code: "invalid_request"}
		}
		scanSE = b
	}
	remove := false
	if v, exists := raw["remove"]; exists && v != nil {
		b, ok := v.(bool)
		if !ok {
			return nil, &euiccError{Code: "invalid_request"}
		}
		remove = b
	}

	eid := jsonStr(raw["eid"])
	iccid := jsonStr(raw["iccid"])
	if act != "scan" && !reEuiccEID.MatchString(eid) {
		return nil, &euiccError{Code: "scan_required"}
	}
	if act == "scan" && eid != "" && !reEuiccEID.MatchString(eid) {
		return nil, &euiccError{Code: "invalid_request"}
	}
	confirm := jsonStr(raw["confirm"])
	if (act == "enable" || act == "disable" || act == "delete" || act == "download") && confirm != "yes" {
		return nil, &euiccError{Code: "confirmation_required"}
	}
	if (act == "enable" || act == "disable" || act == "delete" || act == "nickname") && !reEuiccICCID.MatchString(iccid) {
		return nil, &euiccError{Code: "invalid_request"}
	}

	nickname := ""
	if v, exists := raw["nickname"]; exists && v != nil {
		s, ok := v.(string)
		if !ok || len([]rune(s)) > 64 || len(s) > 192 || hasControlChar(s) {
			return nil, &euiccError{Code: "invalid_request"}
		}
		nickname = s
	}

	activation := ""
	if act == "download" {
		a, aerr := validateEuiccActivation(jsonStr(raw["activation"]))
		if aerr != nil {
			return nil, aerr
		}
		activation = a
	}

	confirmation := ""
	if v, exists := raw["confirmation"]; exists && v != nil {
		s, ok := v.(string)
		if !ok || len(s) > 128 || hasControlChar(s) {
			return nil, &euiccError{Code: "invalid_request"}
		}
		if act == "download" {
			confirmation = s
		}
	}

	var seqs []int
	hasSeqs := false
	if v, exists := raw["sequences"]; exists && v != nil {
		arr, ok := v.([]any)
		if !ok || len(arr) > 256 {
			return nil, &euiccError{Code: "invalid_request"}
		}
		hasSeqs = true
		seqs = make([]int, 0, len(arr))
		for _, item := range arr {
			f, ok := item.(float64)
			if !ok || f < 0 || f > float64(0xffffffff) || f != float64(int64(f)) {
				return nil, &euiccError{Code: "invalid_request"}
			}
			seqs = append(seqs, int(f))
		}
	}
	if remove && confirm != "yes" {
		return nil, &euiccError{Code: "confirmation_required"}
	}

	nickOut := ""
	if act == "nickname" {
		nickOut = nickname
	}
	return &euiccJobReq{
		Job:          job,
		Slot:         slot,
		Action:       act,
		Transport:    transport,
		AID:          aid,
		ScanSE:       scanSE,
		EID:          eid,
		ICCID:        iccid,
		Nickname:     nickOut,
		Activation:   activation,
		Confirmation: confirmation,
		Confirm:      confirm,
		Sequences:    seqs,
		HasSequences: hasSeqs,
		Remove:       remove,
	}, nil
}

func euiccRequestHash(req *euiccJobReq) string {
	canon, _ := json.Marshal(req)
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func cleanEuiccInfo(raw any) (map[string]any, *euiccError) {
	info, ok := raw.(map[string]any)
	if !ok {
		return nil, &euiccError{Code: "not_euicc"}
	}
	eid := jsonStr(info["eidValue"])
	if !reEuiccEID.MatchString(eid) {
		return nil, &euiccError{Code: "not_euicc"}
	}
	var detail map[string]any
	if info["EUICCInfo2"] != nil {
		var ok2 bool
		detail, ok2 = info["EUICCInfo2"].(map[string]any)
		if !ok2 {
			return nil, &euiccError{Code: "lpac_reply"}
		}
	} else {
		detail = map[string]any{}
	}
	var extRes map[string]any
	if detail["extCardResource"] != nil {
		var ok3 bool
		extRes, ok3 = detail["extCardResource"].(map[string]any)
		if !ok3 {
			return nil, &euiccError{Code: "lpac_reply"}
		}
	} else {
		extRes = map[string]any{}
	}
	if b, err := json.Marshal(info); err != nil || len(b) > 256*1024 {
		return nil, &euiccError{Code: "lpac_reply"}
	}
	return map[string]any{
		"eid":        eid,
		"firmware":   truncateStr(jsonStr(detail["euiccFirmwareVer"]), 128),
		"free_bytes": extRes["freeNonVolatileMemory"],
		"chip":       info,
	}, nil
}

func cleanEuiccProfiles(raw any) ([]map[string]string, *euiccError) {
	if raw == nil {
		return []map[string]string{}, nil
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) > 256 {
		return nil, &euiccError{Code: "lpac_reply"}
	}
	out := make([]map[string]string, 0, len(arr))
	for _, item := range arr {
		row, ok := item.(map[string]any)
		if !ok {
			return nil, &euiccError{Code: "lpac_reply"}
		}
		iccid := jsonStr(row["iccid"])
		pState, okState := row["profileState"].(string)
		stLow := strings.ToLower(pState)
		if !reEuiccICCID.MatchString(iccid) || !okState || (stLow != "enabled" && stLow != "disabled") {
			return nil, &euiccError{Code: "lpac_reply"}
		}
		out = append(out, map[string]string{
			"iccid":               truncateStr(iccid, 256),
			"profileState":        truncateStr(pState, 256),
			"profileNickname":     truncateStr(jsonStr(row["profileNickname"]), 256),
			"serviceProviderName": truncateStr(jsonStr(row["serviceProviderName"]), 256),
			"profileName":         truncateStr(jsonStr(row["profileName"]), 256),
		})
	}
	return out, nil
}

func cleanEuiccNotifications(raw any) ([]map[string]any, *euiccError) {
	if raw == nil {
		return []map[string]any{}, nil
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) > 1024 {
		return nil, &euiccError{Code: "lpac_reply"}
	}
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			cp := make(map[string]any, len(m))
			for k, v := range m {
				cp[k] = v
			}
			out = append(out, cp)
		}
	}
	return out, nil
}

// ---------- Subprocess Execution Engine (QMI-QRTR APDU + Go Native HTTP-stdio) ----------

type lpacStreamMsg struct {
	stream   string // "out" or "err"
	line     []byte
	eof      bool
	overflow bool
}

func (b *BridgeServer) runLpac(args []string, slotIdx int, aid string, timeout time.Duration,
	progressCb func(stage string, extra map[string]any),
	ctrl *euiccJobControl, interactivePreview bool, quietProbe bool) (any, *euiccError) {

	lpacBin := findEuiccLpac(b.baseDir)
	if lpacBin == "" {
		return nil, &euiccError{Code: "lpac_missing"}
	}
	if ctrl != nil && ctrl.isCancelled() {
		return nil, &euiccError{Code: "cancelled"}
	}
	if aid == "" {
		aid = euiccISDR
	}

	cmd := exec.Command(lpacBin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = []string{
		"PATH=/system/bin:/system/xbin:/sbin:/usr/bin:/bin",
		"LPAC_APDU=qmi_qrtr",
		fmt.Sprintf("LPAC_APDU_QMI_UIM_SLOT=%d", slotIdx+1),
		"LPAC_HTTP=stdio",
		"LPAC_CUSTOM_ISD_R_AID=" + aid,
		"LPAC_CUSTOM_ES10X_MSS=120",
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, &euiccError{Code: "lpac_exec_failed"}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, &euiccError{Code: "lpac_exec_failed"}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, &euiccError{Code: "lpac_exec_failed"}
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		if os.IsNotExist(err) {
			return nil, &euiccError{Code: "lpac_missing"}
		}
		return nil, &euiccError{Code: "lpac_exec_failed", Diagnostic: sanitizeEuiccDiag([]string{err.Error()})}
	}
	if ctrl != nil {
		ctrl.setProc(cmd)
	}

	var stopOnce sync.Once
	stopChild := func() {
		stopOnce.Do(func() {
			_ = stdin.Close()
			_ = stdout.Close()
			_ = stderr.Close()
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
				done := make(chan struct{})
				go func() {
					_, _ = cmd.Process.Wait()
					close(done)
				}()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
					<-done
				}
			}
		})
	}

	defer func() {
		_ = stdin.Close()
		if ctrl != nil {
			ctrl.setProc(nil)
		}
	}()

	msgCh := make(chan lpacStreamMsg, 64)
	pumpDone := make(chan struct{})
	pump := func(r io.Reader, name string) {
		br := bufio.NewReaderSize(r, 64*1024)
		var buf bytes.Buffer
		for {
			frag, isPrefix, rerr := br.ReadLine()
			if len(frag) > 0 {
				if buf.Len()+len(frag) > euiccMaxLine {
					select {
					case msgCh <- lpacStreamMsg{stream: name, overflow: true}:
					case <-pumpDone:
					}
					return
				}
				buf.Write(frag)
			}
			if !isPrefix && (buf.Len() > 0 || rerr == nil) {
				cp := make([]byte, buf.Len())
				copy(cp, buf.Bytes())
				buf.Reset()
				select {
				case msgCh <- lpacStreamMsg{stream: name, line: cp}:
				case <-pumpDone:
					return
				}
			}
			if rerr != nil {
				if buf.Len() > 0 {
					cp := make([]byte, buf.Len())
					copy(cp, buf.Bytes())
					buf.Reset()
					select {
					case msgCh <- lpacStreamMsg{stream: name, line: cp}:
					case <-pumpDone:
						return
					}
				}
				select {
				case msgCh <- lpacStreamMsg{stream: name, eof: true}:
				case <-pumpDone:
				}
				return
			}
		}
	}
	go pump(stdout, "out")
	go pump(stderr, "err")
	defer close(pumpDone)

	var (
		final        map[string]any
		httpErr      *euiccError
		errLines     []string
		errBytes     int
		outBytes     int64
		eofCount     int
		previewDecl  bool
		metadata     = map[string]string{}
		deadline     = time.Now().Add(timeout)
		tick         = time.NewTicker(250 * time.Millisecond)
		cancelCh     <-chan struct{}
	)
	defer tick.Stop()
	if ctrl != nil {
		cancelCh = ctrl.cancelCh
	}

	for eofCount < 2 {
		if ctrl != nil && ctrl.isCancelled() {
			stopChild()
			return nil, &euiccError{Code: "cancelled"}
		}
		if time.Now().After(deadline) {
			stopChild()
			if previewDecl {
				return nil, &euiccError{Code: "cancelled"}
			}
			return nil, &euiccError{Code: "operation_timeout"}
		}

		var msg lpacStreamMsg
		select {
		case <-cancelCh:
			stopChild()
			return nil, &euiccError{Code: "cancelled"}
		case <-tick.C:
			continue
		case msg = <-msgCh:
		}

		if msg.overflow {
			stopChild()
			return nil, &euiccError{Code: "lpac_reply"}
		}
		if msg.eof {
			eofCount++
			continue
		}
		if len(msg.line) > euiccMaxLine {
			stopChild()
			return nil, &euiccError{Code: "lpac_reply"}
		}
		if msg.stream == "err" {
			ln := strings.TrimSpace(string(msg.line))
			if len(ln) > 240 {
				ln = ln[:240]
			}
			if ln != "" {
				for len(errLines) >= 16 || (errBytes+len(ln) > 2048 && len(errLines) > 0) {
					errBytes -= len(errLines[0])
					errLines = errLines[1:]
				}
				if errBytes+len(ln) <= 2048 {
					errLines = append(errLines, ln)
					errBytes += len(ln)
				}
			}
			continue
		}

		outBytes += int64(len(msg.line))
		if outBytes > 128*1024*1024 {
			stopChild()
			return nil, &euiccError{Code: "lpac_reply"}
		}
		trimmed := bytes.TrimSpace(msg.line)
		if len(trimmed) == 0 {
			continue
		}
		var item map[string]any
		if json.Unmarshal(trimmed, &item) != nil {
			continue
		}
		kind := jsonStr(item["type"])
		payload, ok := item["payload"].(map[string]any)
		if !ok {
			stopChild()
			return nil, &euiccError{Code: "lpac_reply"}
		}

		switch kind {
		case "http":
			if final != nil {
				stopChild()
				return nil, &euiccError{Code: "lpac_reply"}
			}
			httpTimeout := 45 * time.Second
			if rem := time.Until(deadline); rem > 0 && rem < httpTimeout {
				httpTimeout = rem
			}
			hctx, hcancel := context.WithTimeout(context.Background(), httpTimeout)
			if ctrl != nil {
				go func() {
					select {
					case <-ctrl.cancelCh:
						hcancel()
					case <-hctx.Done():
					}
				}()
			}
			reply, herr := euiccDoHTTP(hctx, payload)
			hcancel()
			if herr != nil {
				if previewDecl {
					stopChild()
					return nil, &euiccError{Code: "cancelled"}
				}
				httpErr = herr
				stopChild()
				return nil, herr
			}
			respJSON, merr := json.Marshal(map[string]any{
				"type":    "http",
				"payload": reply,
			})
			if merr != nil {
				stopChild()
				return nil, &euiccError{Code: "lpac_reply"}
			}
			respJSON = append(respJSON, '\n')
			if _, werr := stdin.Write(respJSON); werr != nil {
				stopChild()
				if previewDecl {
					return nil, &euiccError{Code: "cancelled"}
				}
				return nil, &euiccError{Code: "lpac_reply"}
			}

		case "progress":
			rawStage := jsonStr(payload["message"])
			stage := "working"
			if reEuiccStage.MatchString(rawStage) {
				stage = rawStage
			}
			pdata, _ := payload["data"].(map[string]any)
			if (stage == "es8p_metadata_parse" || stage == "es8p_meatadata_parse") && pdata != nil {
				for _, k := range []string{"iccid", "serviceProviderName", "profileName", "profileClass"} {
					if pdata[k] != nil {
						metadata[k] = truncateStr(jsonStr(pdata[k]), 256)
					}
				}
			}
			if stage == "preview" && pdata != nil && (pdata["profileName"] != nil || pdata["iccid"] != nil) {
				for _, k := range []string{"iccid", "serviceProviderName", "profileName", "profileClass"} {
					if pdata[k] != nil {
						metadata[k] = truncateStr(jsonStr(pdata[k]), 256)
					}
				}
			}
			if progressCb != nil {
				metaCopy := make(map[string]string, len(metadata))
				for k, v := range metadata {
					metaCopy[k] = v
				}
				progressCb(stage, map[string]any{"metadata": metaCopy, "data": pdata})
			}

			if stage == "preview" && interactivePreview {
				accept := false
				if ctrl != nil && ctrl.autoConfirm {
					accept = true
				} else if ctrl != nil {
					previewTimer := time.NewTimer(180 * time.Second)
					select {
					case <-ctrl.cancelCh:
						previewTimer.Stop()
						stopChild()
						return nil, &euiccError{Code: "cancelled"}
					case <-previewTimer.C:
						stopChild()
						return nil, &euiccError{Code: "operation_timeout"}
					case accept = <-ctrl.previewCh:
						previewTimer.Stop()
					}
				} else {
					stopChild()
					return nil, &euiccError{Code: "operation_failed"}
				}
				// CRITICAL: lpac reads exactly 1 byte via getchar() for preview confirmation.
				// Never send a trailing newline or it corrupts the next LPAC_HTTP=stdio line!
				ch := byte('n')
				if accept {
					ch = 'y'
				}
				if _, werr := stdin.Write([]byte{ch}); werr != nil {
					stopChild()
					if !accept {
						return nil, &euiccError{Code: "cancelled"}
					}
					return nil, &euiccError{Code: "lpac_exec_failed"}
				}
				if progressCb != nil {
					progressCb("preview_done", map[string]any{"accepted": accept})
				}
				if !accept {
					// Give lpac up to 5s to finish ES9+.CancelSession cleanly so one-time activation codes are released.
					previewDecl = true
					deadline = time.Now().Add(5 * time.Second)
					continue
				}
				deadline = time.Now().Add(timeout)
			}

		case "lpa":
			if final == nil {
				final = payload
			} else {
				stopChild()
				return nil, &euiccError{Code: "lpac_reply"}
			}

		default:
			stopChild()
			return nil, &euiccError{Code: "lpac_reply"}
		}
	}

	waitErr := cmd.Wait()
	if previewDecl {
		return nil, &euiccError{Code: "cancelled"}
	}
	rc := 0
	if waitErr != nil {
		if ee, ok := waitErr.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		} else {
			rc = 1
		}
	}
	if httpErr != nil {
		return nil, httpErr
	}
	if rc != 0 || final == nil || jsonInt(final["code"], -1) != 0 {
		code := classifyLpacFailure(rc, final, errLines)
		diag := sanitizeEuiccDiag(errLines)
		if !quietProbe || (code != "not_euicc" && code != "apdu_select") {
			aidShort := aid
			if len(aidShort) > 16 {
				aidShort = aidShort[:12] + ".." + aidShort[len(aidShort)-4:]
			}
			fmt.Fprintf(os.Stderr, "bixi-owrtd: euicc lpac failed code=%s rc=%d slot=%d aid=%s msg=%q diag=%q\n",
				code, rc, slotIdx, aidShort, truncateStr(jsonStr(final["message"]), 120), diag)
		}
		return nil, &euiccError{Code: code, Diagnostic: diag}
	}
	return final["data"], nil
}

// ---------- High-Level eUICC Operations ----------

func isHardEuiccError(code string) bool {
	switch code {
	case "lpac_missing", "qrtr_service_unavailable", "no_sim", "cancelled",
		"operation_timeout", "operation_busy", "lpac_exec_failed":
		return true
	}
	return false
}

func isTransientRefreshErr(code string) bool {
	switch code {
	case "no_sim", "apdu_reply", "channel_open_failed", "not_euicc", "lpac_exec_failed":
		return true
	}
	return false
}

func (b *BridgeServer) euiccPerform(req *euiccJobReq, progressCb func(string, map[string]any), ctrl *euiccJobControl) (map[string]any, *euiccError) {
	if !euiccOpMu.TryLock() {
		return nil, &euiccError{Code: "operation_busy"}
	}
	defer euiccOpMu.Unlock()

	slotIdx := req.Slot
	explicitAID := req.AID
	effectiveAID := explicitAID
	if effectiveAID == "" {
		effectiveAID = euiccISDR
	}

	run := func(args []string, timeout time.Duration, preview bool) (any, *euiccError) {
		return b.runLpac(args, slotIdx, effectiveAID, timeout, progressCb, ctrl, preview, false)
	}

	candidates := euiccAllAIDs
	if explicitAID != "" {
		candidates = []string{explicitAID}
	}

	var (
		info        map[string]any
		sawNotEuicc bool
		lastErr     *euiccError
	)
	for i, cand := range candidates {
		quiet := len(candidates) > 1 && i < len(candidates)-1
		rawInfo, err := b.runLpac([]string{"chip", "info"}, slotIdx, cand, 90*time.Second, progressCb, ctrl, false, quiet)
		if err == nil {
			cleaned, cerr := cleanEuiccInfo(rawInfo)
			if cerr == nil {
				info = cleaned
				effectiveAID = cand
				break
			}
			err = cerr
		}
		if isHardEuiccError(err.Code) {
			return nil, err
		}
		if err.Code == "channel_open_failed" {
			dlow := strings.ToLower(err.Diagnostic)
			if strings.Contains(dlow, "channel_range") || strings.Contains(dlow, "qmi_err=0x0044") {
				return nil, err
			}
		}
		if err.Code == "not_euicc" || err.Code == "apdu_select" || err.Code == "channel_open_failed" {
			if err.Code == "not_euicc" || err.Code == "apdu_select" {
				sawNotEuicc = true
			}
			lastErr = err
			continue
		}
		return nil, err
	}
	if info == nil {
		if sawNotEuicc {
			diag := ""
			if lastErr != nil {
				diag = lastErr.Diagnostic
			}
			return nil, &euiccError{Code: "not_euicc", Diagnostic: diag}
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, &euiccError{Code: "not_euicc"}
	}

	if req.Action == "scan" && req.ScanSE {
		mask := 0
		for idx, seAID := range euiccSEAIDs {
			if effectiveAID == seAID {
				mask |= 1 << idx
				continue
			}
			rawSE, err := b.runLpac([]string{"chip", "info"}, slotIdx, seAID, 60*time.Second, nil, ctrl, false, true)
			if err == nil {
				if _, cerr := cleanEuiccInfo(rawSE); cerr == nil {
					mask |= 1 << idx
				}
			} else if err.Code == "cancelled" || err.Code == "operation_timeout" || err.Code == "qrtr_service_unavailable" || err.Code == "no_sim" {
				return nil, err
			}
		}
		info["ses"] = mask
	}

	expectedEID := req.EID
	if expectedEID == "" {
		expectedEID = req.ExpectedEID
	}
	if expectedEID != "" && jsonStr(info["eid"]) != expectedEID {
		return nil, &euiccError{Code: "card_changed"}
	}

	var beforeNotifications []map[string]any
	hasBeforeNotif := false
	mutated := false

	switch req.Action {
	case "download":
		rawN, err := run([]string{"notification", "list"}, 90*time.Second, false)
		if err != nil {
			return nil, err
		}
		beforeNotifications, err = cleanEuiccNotifications(rawN)
		if err != nil {
			return nil, err
		}
		hasBeforeNotif = true

		args := []string{"profile", "download", "-p", "-a", req.Activation}
		if req.Confirmation != "" {
			args = append(args, "-c", req.Confirmation)
		}
		if progressCb != nil {
			progressCb("submitted", nil)
		}
		if _, err := run(args, 600*time.Second, true); err != nil {
			return nil, err
		}
		mutated = true
		if progressCb != nil {
			progressCb("command_completed", nil)
		}

	case "enable", "disable", "delete", "nickname":
		rawP, err := run([]string{"profile", "list"}, 90*time.Second, false)
		if err != nil {
			return nil, err
		}
		rows, err := cleanEuiccProfiles(rawP)
		if err != nil {
			return nil, err
		}
		var target map[string]string
		for _, r := range rows {
			if r["iccid"] == req.ICCID {
				target = r
				break
			}
		}
		if target == nil {
			return nil, &euiccError{Code: "profile_missing"}
		}
		if req.Action == "delete" && strings.EqualFold(target["profileState"], "enabled") {
			return nil, &euiccError{Code: "profile_enabled"}
		}
		if req.Action == "delete" {
			rawN, nerr := run([]string{"notification", "list"}, 90*time.Second, false)
			if nerr != nil {
				return nil, nerr
			}
			beforeNotifications, nerr = cleanEuiccNotifications(rawN)
			if nerr != nil {
				return nil, nerr
			}
			hasBeforeNotif = true
		}

		args := []string{"profile", req.Action, req.ICCID}
		if req.Action == "nickname" {
			args = append(args, req.Nickname)
		}
		if progressCb != nil {
			progressCb("submitted", nil)
		}
		if _, err := run(args, 120*time.Second, false); err != nil {
			if req.Action != "delete" || (err.Code != "lpac_failed" && err.Code != "lpac_exec_failed" && err.Code != "apdu_reply") {
				return nil, err
			}
			remRaw, rerr := run([]string{"profile", "list"}, 90*time.Second, false)
			if rerr != nil {
				return nil, err
			}
			rem, cerr := cleanEuiccProfiles(remRaw)
			if cerr != nil {
				return nil, err
			}
			for _, r := range rem {
				if r["iccid"] == req.ICCID {
					return nil, err
				}
			}
			info["diagnostic"] = "delete_response_lost_verified_absent"
		}
		mutated = true
		if progressCb != nil {
			progressCb("command_completed", nil)
		}

	case "notifications":
		rawN, err := run([]string{"notification", "list"}, 90*time.Second, false)
		if err != nil {
			return nil, err
		}
		notifications, err := cleanEuiccNotifications(rawN)
		if err != nil {
			return nil, err
		}
		avail := map[int]bool{}
		for _, r := range notifications {
			if f, ok := r["seqNumber"].(float64); ok {
				avail[int(f)] = true
			} else if n, ok := r["seqNumber"].(int); ok {
				avail[n] = true
			}
		}
		var selected []int
		if !req.HasSequences {
			for k := range avail {
				selected = append(selected, k)
			}
			sort.Ints(selected)
		} else {
			seenSel := map[int]bool{}
			for _, s := range req.Sequences {
				if !avail[s] {
					return nil, &euiccError{Code: "notification_missing"}
				}
				if !seenSel[s] {
					seenSel[s] = true
					selected = append(selected, s)
				}
			}
			sort.Ints(selected)
		}
		processed, failed := 0, 0
		failedItems := make([]map[string]any, 0)
		if len(selected) > 0 && progressCb != nil {
			progressCb("submitted", nil)
		}
		for _, seq := range selected {
			var args []string
			if req.Remove {
				args = []string{"notification", "remove", strconv.Itoa(seq)}
			} else {
				args = []string{"notification", "process", "-r", strconv.Itoa(seq)}
			}
			if _, nerr := run(args, 60*time.Second, false); nerr != nil {
				if nerr.Code == "cancelled" || nerr.Code == "operation_timeout" {
					return nil, nerr
				}
				failed++
				item := map[string]any{"seq": seq, "error": nerr.Code}
				if nerr.Diagnostic != "" {
					item["diagnostic"] = nerr.Diagnostic
				}
				failedItems = append(failedItems, item)
			} else {
				processed++
			}
		}
		info["processed"] = processed
		info["failed"] = failed
		if len(failedItems) > 0 {
			info["failed_items"] = failedItems
		}
		if progressCb != nil {
			progressCb("command_completed", nil)
		}
	}

	if progressCb != nil {
		progressCb("reading_profiles", nil)
	}

	// After enable/disable/download/delete, Qualcomm Modem may trigger a UICC SIM REFRESH (up to ~12-15s).
	var profiles []map[string]string
	maxAttempts := 1
	if req.Action == "enable" || req.Action == "disable" || req.Action == "download" || req.Action == "delete" {
		maxAttempts = 5
	}
	refreshDelays := []time.Duration{0, 1500 * time.Millisecond, 2500 * time.Millisecond, 4000 * time.Millisecond, 5000 * time.Millisecond}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			d := refreshDelays[attempt]
			select {
			case <-time.After(d):
			case <-ctrl.cancelCh:
				return nil, &euiccError{Code: "cancelled"}
			}
		}
		rawP, perr := run([]string{"profile", "list"}, 90*time.Second, false)
		if perr != nil {
			if attempt+1 < maxAttempts && isTransientRefreshErr(perr.Code) {
				continue
			}
			return nil, perr
		}
		cleaned, cerr := cleanEuiccProfiles(rawP)
		if cerr != nil {
			return nil, cerr
		}
		profiles = cleaned
		break
	}
	info["profiles"] = profiles

	if req.Action == "enable" || req.Action == "disable" || req.Action == "delete" || req.Action == "nickname" {
		var cur map[string]string
		for _, r := range profiles {
			if r["iccid"] == req.ICCID {
				cur = r
				break
			}
		}
		wantState := "disabled"
		if req.Action == "enable" {
			wantState = "enabled"
		}
		if (req.Action == "delete" && cur != nil) ||
			(req.Action != "delete" && cur == nil) ||
			((req.Action == "enable" || req.Action == "disable") && !strings.EqualFold(cur["profileState"], wantState)) ||
			(req.Action == "nickname" && cur["profileNickname"] != req.Nickname) {
			return nil, &euiccError{Code: "readback_failed"}
		}
	}

	var rawN any
	var nerr *euiccError
	notifAttempts := 1
	if maxAttempts > 1 {
		notifAttempts = 3
	}
	for attempt := 0; attempt < notifAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 1500 * time.Millisecond):
			case <-ctrl.cancelCh:
				return nil, &euiccError{Code: "cancelled"}
			}
		}
		rawN, nerr = run([]string{"notification", "list"}, 90*time.Second, false)
		if nerr == nil {
			break
		}
		if attempt+1 >= notifAttempts || !isTransientRefreshErr(nerr.Code) {
			return nil, nerr
		}
	}
	notifs, nerr := cleanEuiccNotifications(rawN)
	if nerr != nil {
		return nil, nerr
	}
	if hasBeforeNotif {
		seenBefore := map[int]bool{}
		for _, bn := range beforeNotifications {
			if f, ok := bn["seqNumber"].(float64); ok {
				seenBefore[int(f)] = true
			}
		}
		for _, item := range notifs {
			if f, ok := item["seqNumber"].(float64); ok {
				seq := int(f)
				if !seenBefore[seq] {
					if _, perr := run([]string{"notification", "process", "-r", strconv.Itoa(seq)}, 60*time.Second, false); perr != nil {
						if perr.Code == "cancelled" || perr.Code == "operation_timeout" {
							return nil, perr
						}
						info["warning"] = "notification_report"
					}
				}
			}
		}
		if rawN2, nerr2 := run([]string{"notification", "list"}, 90*time.Second, false); nerr2 == nil {
			if notifs2, cerr2 := cleanEuiccNotifications(rawN2); cerr2 == nil {
				notifs = notifs2
			}
		}
	}
	info["notifications"] = notifs

	if explicitAID != "" {
		info["aid"] = explicitAID
	} else if effectiveAID != euiccISDR {
		info["aid"] = effectiveAID
	} else {
		info["aid"] = ""
	}

	if mutated {
		invalidateModemCache()
		invalidateQmiUimStatusCache()
	}
	return info, nil
}

// ---------- Async Job State Machine & Persistence ----------

func (b *BridgeServer) euiccRunDir() string {
	return filepath.Join(b.baseDir, "run", "euicc")
}

func (b *BridgeServer) euiccJobPath(jobID string) (string, *euiccError) {
	if !reEuiccJobID.MatchString(jobID) {
		return "", &euiccError{Code: "invalid_job"}
	}
	return filepath.Join(b.euiccRunDir(), "job-"+jobID+".json"), nil
}

func publicEuiccJob(state map[string]any) map[string]any {
	out := make(map[string]any, len(euiccPublicJobKey))
	for _, k := range euiccPublicJobKey {
		if v, exists := state[k]; exists {
			out[k] = v
		}
	}
	out["ok"] = 1
	if s, exists := out["slot"]; exists {
		out["slot"] = fmt.Sprintf("%v", s)
	}
	// Deep copy through JSON so concurrent readers never mutate internal maps.
	if b, err := json.Marshal(out); err == nil {
		var cp map[string]any
		if json.Unmarshal(b, &cp) == nil {
			return cp
		}
	}
	return out
}

func (b *BridgeServer) euiccWriteJobLocked(state map[string]any) {
	jobID := jsonStr(state["job"])
	p, err := b.euiccJobPath(jobID)
	if err != nil {
		return
	}
	_ = writeJSONAtomic(p, state)
}

func (b *BridgeServer) euiccUpdateJob(jobID string, patch map[string]any) map[string]any {
	euiccJobsMu.Lock()
	defer euiccJobsMu.Unlock()
	state := euiccJobsMem[jobID]
	if state == nil {
		if p, err := b.euiccJobPath(jobID); err == nil {
			state = readJSONMap(p)
		}
	}
	if state == nil {
		state = map[string]any{"job": jobID}
	}
	cp := make(map[string]any, len(state)+len(patch))
	for k, v := range state {
		cp[k] = v
	}
	for k, v := range patch {
		cp[k] = v
	}
	euiccJobsMem[jobID] = cp
	b.euiccWriteJobLocked(cp)
	return publicEuiccJob(cp)
}

func (b *BridgeServer) handleEuiccJobStart(raw map[string]any) map[string]any {
	req, verr := validateEuiccJobReq(raw)
	if verr != nil {
		return map[string]any{"ok": 0, "error": verr.Code}
	}
	if findEuiccLpac(b.baseDir) == "" {
		return map[string]any{"ok": 0, "error": "lpac_missing"}
	}
	reqHash := euiccRequestHash(req)

	euiccJobsMu.Lock()
	prior := euiccJobsMem[req.Job]
	if prior == nil {
		if p, err := b.euiccJobPath(req.Job); err == nil {
			prior = readJSONMap(p)
		}
	}
	if prior != nil {
		if ph := jsonStr(prior["request_hash"]); ph != "" && !hmac.Equal([]byte(ph), []byte(reqHash)) {
			euiccJobsMu.Unlock()
			return map[string]any{"ok": 0, "error": "request_changed"}
		}
		euiccJobsMu.Unlock()
		return b.handleEuiccJobStatus(req.Job)
	}
	for jid, s := range euiccJobsMem {
		if jsonStr(s["state"]) == "running" && euiccControls[jid] != nil {
			euiccJobsMu.Unlock()
			return map[string]any{"ok": 0, "error": "operation_busy"}
		}
	}
	if err := os.MkdirAll(b.euiccRunDir(), 0o700); err != nil {
		euiccJobsMu.Unlock()
		return map[string]any{"ok": 0, "error": "operation_failed"}
	}

	ctrl := newEuiccJobControl(false)
	initial := map[string]any{
		"ok":           1,
		"job":          req.Job,
		"slot":         strconv.Itoa(req.Slot),
		"action":       req.Action,
		"state":        "running",
		"aid":          req.AID,
		"remove":       req.Remove,
		"stage":        "preparing",
		"preview":      false,
		"submitted":    false,
		"pid":          os.Getpid(),
		"request_hash": reqHash,
	}
	euiccJobsMem[req.Job] = initial
	euiccControls[req.Job] = ctrl
	b.euiccWriteJobLocked(initial)
	_ = writeJSONAtomic(filepath.Join(b.euiccRunDir(), "current.json"), map[string]any{"job": req.Job})

	// Prune old persisted job files (keep newest 24).
	if entries, err := os.ReadDir(b.euiccRunDir()); err == nil {
		type jf struct {
			path  string
			jobID string
			mtime int64
		}
		var files []jf
		for _, ent := range entries {
			name := ent.Name()
			if !strings.HasPrefix(name, "job-") || !strings.HasSuffix(name, ".json") {
				continue
			}
			jid := strings.TrimSuffix(strings.TrimPrefix(name, "job-"), ".json")
			if euiccControls[jid] != nil {
				continue
			}
			if info, ierr := ent.Info(); ierr == nil {
				files = append(files, jf{path: filepath.Join(b.euiccRunDir(), name), jobID: jid, mtime: info.ModTime().UnixNano()})
			}
		}
		sort.Slice(files, func(i, j int) bool { return files[i].mtime > files[j].mtime })
		for idx := 24; idx < len(files); idx++ {
			_ = os.Remove(files[idx].path)
		}
	}

	pub := publicEuiccJob(initial)
	euiccJobsMu.Unlock()

	go b.runEuiccWorker(req, ctrl)
	return pub
}

func (b *BridgeServer) runEuiccWorker(req *euiccJobReq, ctrl *euiccJobControl) {
	progress := func(stage string, extra map[string]any) {
		if extra == nil {
			extra = map[string]any{}
		}
		switch stage {
		case "command_completed":
			b.euiccUpdateJob(req.Job, map[string]any{"submitted": true})
		case "preview":
			patch := map[string]any{"stage": "preview", "preview": true}
			if meta, ok := extra["metadata"].(map[string]string); ok && len(meta) > 0 {
				patch["metadata"] = meta
			}
			ctrl.mu.Lock()
			ctrl.awaitPreview = true
			ctrl.mu.Unlock()
			b.euiccUpdateJob(req.Job, patch)
		case "preview_done":
			ctrl.mu.Lock()
			ctrl.awaitPreview = false
			ctrl.mu.Unlock()
			b.euiccUpdateJob(req.Job, map[string]any{"preview": false, "stage": "writing"})
		case "reading_profiles":
			b.euiccUpdateJob(req.Job, map[string]any{"stage": stage})
		default:
			if reEuiccStage.MatchString(stage) {
				patch := map[string]any{"stage": stage}
				if meta, ok := extra["metadata"].(map[string]string); ok && len(meta) > 0 {
					patch["metadata"] = meta
				}
				if d, ok := extra["data"].(map[string]any); ok && d != nil {
					w := map[string]any{}
					for _, k := range []string{"total", "written", "percent"} {
						if v, exists := d[k]; exists {
							w[k] = v
						}
					}
					if len(w) > 0 {
						patch["write"] = w
					}
				}
				b.euiccUpdateJob(req.Job, patch)
			}
		}
	}

	defer func() {
		euiccJobsMu.Lock()
		delete(euiccControls, req.Job)
		var finished []string
		for k, s := range euiccJobsMem {
			if jsonStr(s["state"]) != "running" {
				finished = append(finished, k)
			}
		}
		if len(finished) > 32 {
			sort.Strings(finished)
			for _, old := range finished[:len(finished)-32] {
				delete(euiccJobsMem, old)
			}
		}
		euiccJobsMu.Unlock()
	}()

	res, err := b.euiccPerform(req, progress, ctrl)
	if err != nil {
		patch := map[string]any{
			"state":   "failed",
			"stage":   "failed",
			"preview": false,
			"error":   err.Code,
		}
		if err.Diagnostic != "" {
			patch["diagnostic"] = err.Diagnostic
		}
		b.euiccUpdateJob(req.Job, patch)
		return
	}
	b.euiccUpdateJob(req.Job, map[string]any{
		"state":   "done",
		"stage":   "done",
		"preview": false,
		"result":  res,
	})
}

func (b *BridgeServer) handleEuiccJobStatus(jobID string) map[string]any {
	p, verr := b.euiccJobPath(jobID)
	if verr != nil {
		return map[string]any{"ok": 0, "error": verr.Code}
	}
	euiccJobsMu.Lock()
	defer euiccJobsMu.Unlock()
	state := euiccJobsMem[jobID]
	if state == nil {
		state = readJSONMap(p)
	}
	if state == nil {
		return map[string]any{"ok": 0, "error": "invalid_job"}
	}
	// If persisted as running from a previous daemon PID, mark interrupted.
	if jsonStr(state["state"]) == "running" && euiccControls[jobID] == nil {
		cp := make(map[string]any, len(state)+3)
		for k, v := range state {
			cp[k] = v
		}
		cp["state"] = "failed"
		cp["error"] = "operation_interrupted"
		cp["preview"] = false
		euiccJobsMem[jobID] = cp
		b.euiccWriteJobLocked(cp)
		return publicEuiccJob(cp)
	}
	return publicEuiccJob(state)
}

func (b *BridgeServer) handleEuiccJobCurrent() map[string]any {
	cur := readJSONMap(filepath.Join(b.euiccRunDir(), "current.json"))
	if cur != nil {
		if jid := jsonStr(cur["job"]); reEuiccJobID.MatchString(jid) {
			return b.handleEuiccJobStatus(jid)
		}
	}
	return map[string]any{"ok": 1, "state": "idle"}
}

func (b *BridgeServer) handleEuiccJobAnswer(raw map[string]any) map[string]any {
	accept, ok := raw["accept"].(bool)
	if !ok {
		return map[string]any{"ok": 0, "error": "invalid_request"}
	}
	jobID := jsonStr(raw["job"])
	if _, verr := b.euiccJobPath(jobID); verr != nil {
		return map[string]any{"ok": 0, "error": verr.Code}
	}
	euiccJobsMu.Lock()
	state := euiccJobsMem[jobID]
	ctrl := euiccControls[jobID]
	if state == nil || jsonStr(state["state"]) != "running" || ctrl == nil {
		euiccJobsMu.Unlock()
		return map[string]any{"ok": 0, "error": "operation_interrupted"}
	}
	prev, _ := state["preview"].(bool)
	euiccJobsMu.Unlock()

	ctrl.mu.Lock()
	awaiting := prev && ctrl.awaitPreview
	if awaiting {
		ctrl.awaitPreview = false
	}
	ctrl.mu.Unlock()
	if !awaiting {
		return map[string]any{"ok": 0, "error": "invalid_request"}
	}
	select {
	case ctrl.previewCh <- accept:
		return map[string]any{"ok": 1}
	default:
		return map[string]any{"ok": 0, "error": "invalid_request"}
	}
}

func (b *BridgeServer) handleEuiccJobCancel(jobID string) map[string]any {
	if _, verr := b.euiccJobPath(jobID); verr != nil {
		return map[string]any{"ok": 0, "error": verr.Code}
	}
	euiccJobsMu.Lock()
	state := euiccJobsMem[jobID]
	ctrl := euiccControls[jobID]
	euiccJobsMu.Unlock()
	if state == nil || jsonStr(state["state"]) != "running" || ctrl == nil {
		return map[string]any{"ok": 0, "error": "operation_interrupted"}
	}
	ctrl.cancel()
	return map[string]any{"ok": 1}
}

// ---------- Direct Synchronous Helpers (CLI / Bridge Diagnostics) ----------

func (b *BridgeServer) handleEuiccScanDirect(req map[string]any) map[string]any {
	slot, ok := parseSlotArg(req["slot"], 0)
	if !ok {
		return map[string]any{"ok": false, "error": "slot must be 0 or 1"}
	}
	aid := jsonStr(req["aid"])
	if !isAllowedEuiccAID(aid) {
		return map[string]any{"ok": false, "error": "invalid_request"}
	}
	scanSE := false
	if v, exists := req["scan_se"]; exists && v != nil {
		bVal, ok := v.(bool)
		if !ok {
			return map[string]any{"ok": false, "error": "invalid_request"}
		}
		scanSE = bVal
	}
	expectedEID := jsonStr(req["eid"])
	if expectedEID != "" && !reEuiccEID.MatchString(expectedEID) {
		return map[string]any{"ok": false, "error": "invalid EID"}
	}
	if findEuiccLpac(b.baseDir) == "" {
		return map[string]any{"ok": false, "error": "lpac_missing"}
	}
	job := &euiccJobReq{
		Job:         strings.Repeat("0", 32),
		Slot:        slot,
		Action:      "scan",
		Transport:   "csim",
		AID:         aid,
		ScanSE:      scanSE,
		ExpectedEID: expectedEID,
	}
	info, err := b.euiccPerform(job, nil, newEuiccJobControl(true))
	if err != nil {
		out := map[string]any{"ok": false, "error": err.Code}
		if err.Diagnostic != "" {
			out["diagnostic"] = err.Diagnostic
		}
		return out
	}
	out := map[string]any{"ok": true}
	for k, v := range info {
		out[k] = v
	}
	return out
}
