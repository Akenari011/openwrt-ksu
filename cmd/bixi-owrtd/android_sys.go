package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"html"
	"net"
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
	"unsafe"
)

const (
	smsPageSize  = 10
	cpuSysDir    = "/sys/devices/system/cpu"
	usbRolePath  = "/sys/class/usb_role/a600000.dwc3-role-switch/role"
	usbRoleAlt   = "/sys/class/usb_role/a600000.ssusb-role-switch/role"
	iptablesBin  = "/system/bin/iptables"
	ip6tablesBin = "/system/bin/ip6tables"
	ttlChainName = "BIXI_OWRT_TTL"
	accelNftTbl  = "bixi_accel"
)

type mdnsCacheEntry struct {
	host string
	at   time.Time
}

var (
	sysMu             sync.Mutex
	hsCacheMu         sync.Mutex
	hsCache           hotspotRuntime
	hsCacheAt         time.Time
	hsCacheTTL        = 3 * time.Second
	idleMu            sync.Mutex
	idleLastActiveAt  = time.Now()
	leaseSeenMu       sync.Mutex
	leaseFirstSeen    = map[string]int64{}
	mdnsCacheMu       sync.Mutex
	mdnsHostCache     = map[string]mdnsCacheEntry{}
	nftProbeMu        sync.Mutex
	nftProbeAt        time.Time
	nftFlowSupported  bool
	nftBinPath        string
	cpuBaselineOnce   sync.Once
	reMacAddr         = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)
	reStationHead     = regexp.MustCompile(`^Station\s+([0-9a-fA-F:]{17})\s+\(on\s+([^)]+)\)`)
	reIpNeigh         = regexp.MustCompile(`^([0-9.]+)\s+(?:dev\s+(\S+)\s+)?lladdr\s+([0-9a-fA-F:]{17})\s+(\S+)`)
	reDigitsOnly      = regexp.MustCompile(`^[0-9]+$`)
	reXmlString       = regexp.MustCompile(`<string\s+name="([^"]+)"[^>]*>([^<]*)</string>`)
	reXmlInt          = regexp.MustCompile(`<int\s+name="([^"]+)"\s+value="(-?\d+)"\s*/>`)
	reXmlBool         = regexp.MustCompile(`<boolean\s+name="([^"]+)"\s+value="(true|false)"\s*/>`)
	reParcelFirstWord = regexp.MustCompile(`0x00000000:\s+([0-9a-fA-F]{8})`)
	reTetherClient    = regexp.MustCompile(`client:\s*/?((?:10|172\.(?:1[6-9]|2\d|3[01])|192\.168)\.\d{1,3}\.\d{1,3})\s*\(([0-9a-fA-F:]{17})\)`)
	reIwChannel       = regexp.MustCompile(`channel\s+(\d+)\s+\((\d+)\s+MHz\)(?:,\s+width:\s+(\d+)\s+MHz)?`)
	reCountryCode     = regexp.MustCompile(`\b([A-Z]{2})\b`)
	reSoftApSsid      = regexp.MustCompile(`SoftApConfiguration:[^\n]*SSID:\s*"([^"]+)"`)
	reSoftApSec       = regexp.MustCompile(`SoftApConfiguration:[^\n]*SecurityType:\s*(\d+)`)
	reSoftApHidden    = regexp.MustCompile(`SoftApConfiguration:[^\n]*HiddenSSID:\s*true`)
	reAnyMac          = regexp.MustCompile(`(?i)\b((?:[0-9a-f]{2}:){5}[0-9a-f]{2})\b`)
	rePrivIPv4        = regexp.MustCompile(`\b((?:10|172\.(?:1[6-9]|2\d|3[01])|192\.168)\.\d{1,3}\.\d{1,3})\b`)
	reDhcpHost        = regexp.MustCompile(`(?i)(?:hostname|hostName|host)\s*[=:]\s*"?([A-Za-z0-9._-]{1,63})"?`)
	reWhitespaceRun   = regexp.MustCompile(`[\r\n\t]+`)
	reSmsPhone        = regexp.MustCompile(`^[+0-9]+$`)
	rePolicyName      = regexp.MustCompile(`^policy[0-9]+$`)
	reThermalZone     = regexp.MustCompile(`^thermal_zone([0-9]+)$`)
	reCpuDir          = regexp.MustCompile(`^cpu([0-9]+)$`)
	reNfcState        = regexp.MustCompile(`mState=([a-zA-Z_]+)`)
)

func runAndroidCmdStdin(timeout time.Duration, stdinData string, name string, args ...string) (int, string, string) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = cleanAndroidEnv()
	cmd.Stdin = strings.NewReader(stdinData)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return 0, stdout.String(), stderr.String()
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), stdout.String(), stderr.String()
	}
	return 127, stdout.String(), err.Error()
}

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readIntOpt(path string) (int, bool) {
	s := readTrim(path)
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func writeJSONAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSONMap(path string) map[string]any {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	return m
}

func findHostIwBin() string {
	for _, p := range []string{"/system/bin/iw", "/vendor/bin/iw", "/system_ext/bin/iw"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return "/system/bin/iw"
}

// ---------- Hotspot (Android SoftAP XML + cmd wifi + iw + ip neigh + mDNS) ----------

type softApXmlConfig struct {
	Found      bool
	SSID       string
	Passphrase string
	Security   string // open, wpa2, wpa2-wpa3, wpa3
	Band       string // bg, a, 6ghz
	Hidden     bool
}

func parseSoftApXML(raw string) softApXmlConfig {
	cfg := softApXmlConfig{}
	if strings.TrimSpace(raw) == "" {
		return cfg
	}
	for _, m := range reXmlString.FindAllStringSubmatch(raw, -1) {
		name := m[1]
		val := html.UnescapeString(m[2])
		switch name {
		case "SSID", "WifiSsid":
			if cfg.SSID == "" && val != "" {
				cfg.SSID = strings.Trim(val, `"`)
				cfg.Found = true
			}
		case "Passphrase":
			cfg.Passphrase = val
			cfg.Found = true
		}
	}
	for _, m := range reXmlInt.FindAllStringSubmatch(raw, -1) {
		name := m[1]
		val, err := strconv.Atoi(m[2])
		if err != nil {
			continue
		}
		switch name {
		case "SecurityType":
			cfg.Found = true
			switch val {
			case 0:
				cfg.Security = "open"
			case 1:
				cfg.Security = "wpa2"
			case 2:
				cfg.Security = "wpa2-wpa3"
			case 3:
				cfg.Security = "wpa3"
			}
		case "Band", "Bands":
			cfg.Found = true
			switch {
			case (val & 4) != 0:
				cfg.Band = "6ghz"
			case (val & 2) != 0:
				cfg.Band = "a"
			case (val & 1) != 0:
				cfg.Band = "bg"
			}
		}
	}
	for _, m := range reXmlBool.FindAllStringSubmatch(raw, -1) {
		if m[1] == "HiddenSSID" {
			cfg.Hidden = (m[2] == "true")
			cfg.Found = true
		}
	}
	if cfg.Security == "" {
		if cfg.Passphrase != "" {
			cfg.Security = "wpa2"
		} else if cfg.Found {
			cfg.Security = "open"
		}
	}
	return cfg
}

func readAndroidSoftApXML() softApXmlConfig {
	for _, p := range []string{
		"/data/misc/apexdata/com.android.wifi/WifiConfigStoreSoftAp.xml",
		"/data/misc/wifi/WifiConfigStoreSoftAp.xml",
	} {
		if raw, err := os.ReadFile(p); err == nil && len(raw) > 0 {
			cfg := parseSoftApXML(string(raw))
			if cfg.Found {
				return cfg
			}
		}
	}
	return softApXmlConfig{}
}

type hotspotRuntime struct {
	Active          bool
	Iface           string
	IP              string
	SSID            string
	Passphrase      string
	Band            string // bg, a, 6ghz
	Standard        string // 5, 6, 7
	Channel         string
	Freq            int
	Width           string
	Security        string // open, wpa2, wpa2-wpa3, wpa3
	Hidden          bool
	Country         string
	FixedIP         string // active fixed /32 alias bound on hotspot iface (if enabled)
	FixedIPConflict string // non-empty if fixed IP skipped due to conflict/error
}

func invalidateHotspotCache() {
	hsCacheMu.Lock()
	hsCacheAt = time.Time{}
	hsCacheMu.Unlock()
}

func isUnicastPeerMac(mac string) bool {
	m := strings.ToLower(strings.TrimSpace(mac))
	if !reMacAddr.MatchString(m) || m == "00:00:00:00:00:00" || m == "ff:ff:ff:ff:ff:ff" {
		return false
	}
	b0, err := strconv.ParseUint(m[0:2], 16, 8)
	if err != nil {
		return false
	}
	return (b0 & 1) == 0
}

func normalizeHotspotSecurity(sec string) string {
	switch strings.ToLower(strings.TrimSpace(sec)) {
	case "open", "none", "nopass", "0":
		return "open"
	case "wpa3", "sae", "3":
		return "wpa3"
	case "wpa2-wpa3", "wpa3_transition", "sae-mixed", "psk2+sae", "2":
		return "wpa2-wpa3"
	case "wpa2", "psk2", "1":
		return "wpa2"
	default:
		return "wpa2"
	}
}

// detectHotspotRuntime inspects `iw dev`, `ip addr`, WifiConfigStoreSoftAp.xml, and `dumpsys wifi`.
func detectHotspotRuntime() hotspotRuntime {
	hsCacheMu.Lock()
	if !hsCacheAt.IsZero() && time.Since(hsCacheAt) < hsCacheTTL {
		rt := hsCache
		hsCacheMu.Unlock()
		return rt
	}
	hsCacheMu.Unlock()

	xmlCfg := readAndroidSoftApXML()
	rt := hotspotRuntime{
		SSID:       xmlCfg.SSID,
		Passphrase: xmlCfg.Passphrase,
		Band:       xmlCfg.Band,
		Security:   nonEmpty(xmlCfg.Security, "wpa2"),
		Hidden:     xmlCfg.Hidden,
	}
	nonAPIfaces := map[string]bool{}
	iwBin := findHostIwBin()

	// 1. Scan `iw dev` for any interface strictly in `type AP` (excluding P2P-GO / managed STA).
	rc, iwOut, _ := runAndroidCmd(3*time.Second, iwBin, "dev")
	if rc == 0 {
		var curIf, curType, curSSID, curCh, curWidth string
		var curFreq int
		var curMLD bool
		flush := func() {
			if curIf == "" {
				return
			}
			if curType != "AP" {
				nonAPIfaces[curIf] = true
				return
			}
			if strings.HasPrefix(curIf, "p2p-") {
				return
			}
			rt.Active = true
			rt.Iface = curIf
			if curSSID != "" {
				rt.SSID = curSSID
			}
			if curCh != "" {
				rt.Channel = curCh
			}
			if curFreq > 0 {
				rt.Freq = curFreq
				switch {
				case curFreq >= 5925:
					rt.Band = "6ghz"
					rt.Standard = "7"
				case curFreq >= 4900:
					rt.Band = "a"
					if curMLD {
						rt.Standard = "7"
					} else {
						rt.Standard = "6"
					}
				default:
					rt.Band = "bg"
					if curMLD {
						rt.Standard = "7"
					} else {
						rt.Standard = "6"
					}
				}
			} else if curMLD {
				rt.Standard = "7"
			}
			if curWidth != "" {
				rt.Width = curWidth
			}
		}
		for _, ln := range strings.Split(iwOut, "\n") {
			t := strings.TrimSpace(ln)
			if strings.HasPrefix(t, "Interface ") {
				flush()
				curIf = strings.TrimSpace(strings.TrimPrefix(t, "Interface "))
				curType, curSSID, curCh, curWidth = "", "", "", ""
				curFreq = 0
				curMLD = false
			} else if strings.HasPrefix(t, "type ") {
				curType = strings.TrimSpace(strings.TrimPrefix(t, "type "))
			} else if strings.HasPrefix(t, "ssid ") {
				curSSID = strings.TrimSpace(strings.TrimPrefix(t, "ssid "))
			} else if strings.HasPrefix(t, "MLD with links") {
				curMLD = true
			} else if m := reIwChannel.FindStringSubmatch(t); m != nil {
				curCh = m[1]
				curFreq, _ = strconv.Atoi(m[2])
				if m[3] != "" {
					curWidth = m[3] + " MHz"
				}
			}
		}
		flush()
	}

	// 2. Fallback: look only for dedicated SoftAP interfaces (`swlan0`, `ap0`, `wlan2`),
	// explicitly excluding any interface known to be STA/managed (e.g., Xiaomi dual-Wi-Fi `wlan1`).
	if !rt.Active {
		for _, cand := range []string{"swlan0", "ap0", "wlan2"} {
			if nonAPIfaces[cand] {
				continue
			}
			if ip := ifacePrivateIPv4(cand); ip != "" {
				rt.Active = true
				rt.Iface = cand
				rt.IP = ip
				break
			}
		}
	}
	if rt.Iface != "" && rt.IP == "" {
		rt.IP = ifacePrivateIPv4(rt.Iface)
	}

	// 3. Country code via `cmd wifi get-country-code`
	rc, ccOut, _ := runAndroidCmd(2*time.Second, "/system/bin/cmd", "wifi", "get-country-code")
	if rc == 0 {
		if m := reCountryCode.FindStringSubmatch(ccOut); m != nil && m[1] != "00" {
			rt.Country = m[1]
		}
	}

	// 4. Fallback to dumpsys wifi if XML did not provide SSID or SecurityType
	if !xmlCfg.Found && (rt.SSID == "" || rt.Active) {
		rc, wOut, _ := runAndroidCmd(3*time.Second, "/system/bin/dumpsys", "wifi")
		if rc == 0 {
			if m := reSoftApSsid.FindStringSubmatch(wOut); m != nil && rt.SSID == "" {
				rt.SSID = m[1]
			}
			if m := reSoftApSec.FindStringSubmatch(wOut); m != nil {
				rt.Security = normalizeHotspotSecurity(m[1])
			}
			if reSoftApHidden.MatchString(wOut) {
				rt.Hidden = true
			}
		}
	}

	hsCacheMu.Lock()
	hsCache = rt
	hsCacheAt = time.Now()
	hsCacheMu.Unlock()
	return rt
}

// ifacePrivateIPv4 returns the primary private IPv4 address of an UP interface,
// strictly preferring subnet addresses (prefix < /32) over /32 fixed host aliases.
func ifacePrivateIPv4(name string) string {
	ifc, err := net.InterfaceByName(name)
	if err != nil || (ifc.Flags&net.FlagUp) == 0 {
		return ""
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return ""
	}
	fallback32 := ""
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip4 := ipNet.IP.To4()
		if ip4 == nil || ip4.IsLoopback() {
			continue
		}
		if ip4[0] == 10 || (ip4[0] == 192 && ip4[1] == 168) || (ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31) {
			ones, bits := ipNet.Mask.Size()
			if bits == 32 && ones == 32 {
				if fallback32 == "" {
					fallback32 = ip4.String()
				}
				continue
			}
			return ip4.String()
		}
	}
	return fallback32
}

func parseBitrateMbps(v string) (float64, bool) {
	fields := strings.Fields(v)
	if len(fields) == 0 {
		return 0, false
	}
	n, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || n < 0 {
		return 0, false
	}
	if len(fields) >= 2 && strings.HasPrefix(strings.ToLower(fields[1]), "kbit") {
		n = n / 1000.0
	}
	return n, true
}

func readTetheringHostnames() map[string]string {
	hosts := map[string]string{}
	// Best-effort scan common Android dnsmasq/dhcp lease paths if present
	for _, p := range []string{
		"/data/misc/dhcp/dnsmasq.leases",
		"/data/misc/tethering/dnsmasq.leases",
	} {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, ln := range strings.Split(string(raw), "\n") {
			f := strings.Fields(ln)
			if len(f) >= 4 && f[3] != "*" && f[3] != "" {
				hosts[strings.ToLower(f[1])] = f[3]
			}
		}
	}
	return hosts
}

func parseIpNeighOutput(out, iface, selfMac, selfIP string, ipByMac, reachableByMac map[string]string) {
	for _, ln := range strings.Split(out, "\n") {
		if m := reIpNeigh.FindStringSubmatch(strings.TrimSpace(ln)); m != nil {
			ip := m[1]
			dev := m[2]
			mac := strings.ToLower(m[3])
			state := strings.ToUpper(m[4])
			if dev != "" && iface != "" && dev != iface {
				continue
			}
			if !isUnicastPeerMac(mac) || mac == selfMac || (selfIP != "" && ip == selfIP) {
				continue
			}
			if state != "FAILED" && state != "INCOMPLETE" {
				ipByMac[mac] = ip
			}
			if state == "REACHABLE" || state == "DELAY" {
				reachableByMac[mac] = ip
			}
		}
	}
}

func parseTetheringDumpsysOutput(out, selfMac, selfIP string, ipByMac, hostByMac map[string]string) {
	if out == "" {
		return
	}
	// 1. Primary: match explicit `client: /10.x.x.x (aa:bb:cc:dd:ee:ff)` pairs so downstream AP MAC never steals the client IP!
	for _, m := range reTetherClient.FindAllStringSubmatch(out, -1) {
		ip := m[1]
		mac := strings.ToLower(m[2])
		if !isUnicastPeerMac(mac) || mac == selfMac || (selfIP != "" && ip == selfIP) {
			continue
		}
		if ipByMac[mac] == "" {
			ipByMac[mac] = ip
		}
	}
	// 2. Secondary: parse lines containing DHCP hostname + MAC + IP
	reMac := reAnyMac
	reIP := rePrivIPv4
	reHost := reDhcpHost
	for _, ln := range strings.Split(out, "\n") {
		macs := reMac.FindAllStringSubmatch(ln, -1)
		if len(macs) == 0 {
			continue
		}
		var peerMac string
		for _, mm := range macs {
			cand := strings.ToLower(mm[1])
			if isUnicastPeerMac(cand) && cand != selfMac {
				peerMac = cand
				break
			}
		}
		if peerMac == "" {
			continue
		}
		if ipByMac[peerMac] == "" {
			if mi := reIP.FindStringSubmatch(ln); mi != nil && mi[1] != selfIP {
				ipByMac[peerMac] = mi[1]
			}
		}
		if hostByMac[peerMac] == "" {
			if mh := reHost.FindStringSubmatch(ln); mh != nil && mh[1] != "null" && mh[1] != "none" && mh[1] != "*" {
				hostByMac[peerMac] = mh[1]
			}
		}
	}
}

func readTetheringDumpsysLeases(selfMac, selfIP string, ipByMac, hostByMac map[string]string) {
	if rc, out, _ := runAndroidCmd(2*time.Second, "/system/bin/dumpsys", "tethering"); rc == 0 && out != "" {
		parseTetheringDumpsysOutput(out, selfMac, selfIP, ipByMac, hostByMac)
	}
	// Android 12-17 DhcpServer runs inside com.android.networkstack and logs active leases & client Option 12 hostnames.
	if rc, out, _ := runAndroidCmd(2*time.Second, "/system/bin/dumpsys", "network_stack"); rc == 0 && out != "" {
		parseTetheringDumpsysOutput(out, selfMac, selfIP, ipByMac, hostByMac)
	}
}

// buildMdnsPTRQuery builds a single unicast DNS/mDNS PTR query packet for <d>.<c>.<b>.<a>.in-addr.arpa.
func buildMdnsPTRQuery(ip net.IP) []byte {
	ip4 := ip.To4()
	if ip4 == nil {
		return nil
	}
	qname := fmt.Sprintf("%d.%d.%d.%d.in-addr.arpa", ip4[3], ip4[2], ip4[1], ip4[0])
	buf := make([]byte, 12, 64)
	// Transaction ID=0, standard query, QDCOUNT=1
	binary.BigEndian.PutUint16(buf[4:6], 1)
	for _, lbl := range strings.Split(qname, ".") {
		if len(lbl) == 0 || len(lbl) > 63 {
			return nil
		}
		buf = append(buf, byte(len(lbl)))
		buf = append(buf, lbl...)
	}
	buf = append(buf, 0x00)       // root label
	buf = append(buf, 0x00, 0x0c) // QTYPE = PTR (12)
	buf = append(buf, 0x80, 0x01) // QCLASS = IN | QU (unicast reply)
	return buf
}

func decodeDnsName(pkt []byte, off int) (string, int, bool) {
	if off < 0 || off >= len(pkt) {
		return "", off, false
	}
	var labels []string
	cur := off
	endOff := -1
	jumps := 0
	for {
		if cur >= len(pkt) || jumps > 8 {
			return "", off, false
		}
		l := int(pkt[cur])
		if l == 0 {
			if endOff < 0 {
				endOff = cur + 1
			}
			break
		}
		if (l & 0xc0) == 0xc0 {
			if cur+1 >= len(pkt) {
				return "", off, false
			}
			ptr := int(l&0x3f)<<8 | int(pkt[cur+1])
			if endOff < 0 {
				endOff = cur + 2
			}
			cur = ptr
			jumps++
			continue
		}
		cur++
		if cur+l > len(pkt) {
			return "", off, false
		}
		labels = append(labels, string(pkt[cur:cur+l]))
		cur += l
	}
	return strings.Join(labels, "."), endOff, true
}

// parseMdnsPTRResponse extracts the first PTR hostname (stripping trailing ".local") from an mDNS reply packet.
func parseMdnsPTRResponse(pkt []byte) string {
	if len(pkt) < 12 {
		return ""
	}
	qdCount := int(binary.BigEndian.Uint16(pkt[4:6]))
	anCount := int(binary.BigEndian.Uint16(pkt[6:8]))
	if anCount == 0 {
		return ""
	}
	off := 12
	for i := 0; i < qdCount; i++ {
		_, next, ok := decodeDnsName(pkt, off)
		if !ok || next+4 > len(pkt) {
			return ""
		}
		off = next + 4
	}
	for i := 0; i < anCount; i++ {
		_, next, ok := decodeDnsName(pkt, off)
		if !ok || next+10 > len(pkt) {
			return ""
		}
		rrType := binary.BigEndian.Uint16(pkt[next : next+2])
		rdLen := int(binary.BigEndian.Uint16(pkt[next+8 : next+10]))
		rdataOff := next + 10
		if rdataOff+rdLen > len(pkt) {
			return ""
		}
		if rrType == 12 { // PTR
			if name, _, ok2 := decodeDnsName(pkt, rdataOff); ok2 {
				name = strings.TrimSuffix(name, ".")
				name = strings.TrimSuffix(name, ".local")
				name = strings.TrimSuffix(name, ".LOCAL")
				name = strings.TrimSpace(name)
				if name != "" && len(name) <= 63 && !strings.ContainsAny(name, "\r\n\t ") {
					return name
				}
			}
		}
		off = rdataOff + rdLen
	}
	return ""
}

// lookupMdnsHostname performs a lightweight unicast mDNS PTR lookup to <ip>:5353 (300ms timeout, 60s cache)
// to resolve Bonjour device names for iPhone / iPad / Mac clients that omit DHCP Option 12 hostnames.
func lookupMdnsHostname(ipStr string) string {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil || ip.To4() == nil {
		return ""
	}
	mdnsCacheMu.Lock()
	if ent, ok := mdnsHostCache[ipStr]; ok && time.Since(ent.at) < 60*time.Second {
		mdnsCacheMu.Unlock()
		return ent.host
	}
	mdnsCacheMu.Unlock()

	query := buildMdnsPTRQuery(ip)
	if len(query) == 0 {
		return ""
	}
	host := ""
	conn, err := net.DialTimeout("udp4", net.JoinHostPort(ipStr, "5353"), 200*time.Millisecond)
	if err == nil {
		_ = conn.SetDeadline(time.Now().Add(300 * time.Millisecond))
		if _, werr := conn.Write(query); werr == nil {
			buf := make([]byte, 1500)
			if n, rerr := conn.Read(buf); rerr == nil && n >= 12 {
				host = parseMdnsPTRResponse(buf[:n])
			}
		}
		_ = conn.Close()
	}

	mdnsCacheMu.Lock()
	if len(mdnsHostCache) > 64 {
		mdnsHostCache = map[string]mdnsCacheEntry{}
	}
	mdnsHostCache[ipStr] = mdnsCacheEntry{host: host, at: time.Now()}
	mdnsCacheMu.Unlock()
	return host
}

func leaseExpiryForMac(mac string, connectedSec int) int64 {
	now := time.Now().Unix()
	leaseSeenMu.Lock()
	first, ok := leaseFirstSeen[mac]
	if !ok {
		if connectedSec > 0 && connectedSec < 3600 {
			first = now - int64(connectedSec)
		} else {
			first = now
		}
		leaseFirstSeen[mac] = first
	}
	leaseSeenMu.Unlock()
	// Android DhcpServer default lease time is 3600s; compute remaining from first observation (renewed on expiry).
	elapsed := now - first
	if elapsed < 0 {
		elapsed = 0
	}
	rem := 3600 - (elapsed % 3600)
	if rem < 60 {
		rem = 3600
	}
	return now + rem
}

func parseAndroidHotspotClients(iface string) ([]map[string]any, []map[string]any) {
	if iface == "" {
		return []map[string]any{}, []map[string]any{}
	}
	selfIP := ifacePrivateIPv4(iface)
	selfMac := ""
	if ifc, err := net.InterfaceByName(iface); err == nil && len(ifc.HardwareAddr) > 0 {
		selfMac = strings.ToLower(ifc.HardwareAddr.String())
	}
	hostByMac := readTetheringHostnames()

	// 1. Read ARP / neighbor table for MAC -> IP enrichment (separate REACHABLE vs all non-failed).
	ipByMac := map[string]string{}
	reachableByMac := map[string]string{}
	if rc, nOut, _ := runAndroidCmd(2*time.Second, "/system/bin/ip", "-4", "neigh", "show", "dev", iface); rc == 0 {
		parseIpNeighOutput(nOut, iface, selfMac, selfIP, ipByMac, reachableByMac)
	}
	// Fallback 1b: /proc/net/arp (zero subprocess cost, works even if iproute2 output varies)
	if rawARP, err := os.ReadFile("/proc/net/arp"); err == nil {
		for idx, ln := range strings.Split(string(rawARP), "\n") {
			if idx == 0 {
				continue
			}
			f := strings.Fields(ln)
			if len(f) < 6 || f[5] != iface {
				continue
			}
			ip, flags, mac := f[0], f[2], strings.ToLower(f[3])
			if flags == "0x0" || !isUnicastPeerMac(mac) || mac == selfMac || (selfIP != "" && ip == selfIP) {
				continue
			}
			if ipByMac[mac] == "" {
				ipByMac[mac] = ip
			}
		}
	}
	// Fallback 1c: Android Tethering & NetworkStack DhcpServer leases (supplies IP + DHCP hostnames)
	readTetheringDumpsysLeases(selfMac, selfIP, ipByMac, hostByMac)
	// Ensure neither primary IP nor fixed /32 alias is ever reported as a connected client IP
	selfIPSet := map[string]bool{}
	for _, sip := range ifaceAllPrivateIPv4s(iface) {
		selfIPSet[sip] = true
	}
	for mac, ip := range ipByMac {
		if selfIPSet[ip] {
			delete(ipByMac, mac)
		}
	}
	for mac, ip := range reachableByMac {
		if selfIPSet[ip] {
			delete(reachableByMac, mac)
		}
	}

	// 2. Read `iw dev <iface> station dump` as the authoritative list of currently associated clients.
	stations := []map[string]any{}
	leases := []map[string]any{}
	seen := map[string]bool{}
	sRc, sOut, _ := runAndroidCmd(3*time.Second, findHostIwBin(), "dev", iface, "station", "dump")
	if sRc == 0 {
		var cur map[string]any
		flush := func() {
			if cur == nil {
				return
			}
			mac, _ := cur["mac"].(string)
			if isUnicastPeerMac(mac) && mac != selfMac && !seen[mac] {
				seen[mac] = true
				if ip, ok := ipByMac[mac]; ok && ip != "" && ip != "0.0.0.0" {
					cur["ip"] = ip
				}
				h := hostByMac[mac]
				if h == "" {
					if ip := jsonStr(cur["ip"]); ip != "" && ip != "0.0.0.0" {
						if mh := lookupMdnsHostname(ip); mh != "" {
							h = mh
							hostByMac[mac] = mh
						}
					}
				}
				if h != "" {
					cur["host"] = h
					cur["hostname"] = h
				}
				stations = append(stations, cur)
				if ip := jsonStr(cur["ip"]); ip != "" && ip != "0.0.0.0" {
					connSec := jsonInt(cur["connected_time"], 0)
					leases = append(leases, map[string]any{
						"expires": leaseExpiryForMac(mac, connSec),
						"mac":     mac,
						"ip":      ip,
						"host":    cur["host"],
					})
				}
			}
		}
		for _, ln := range strings.Split(sOut, "\n") {
			t := strings.TrimSpace(ln)
			if m := reStationHead.FindStringSubmatch(t); m != nil {
				flush()
				cur = map[string]any{
					"mac":            strings.ToLower(m[1]),
					"ip":             nil,
					"host":           nil,
					"hostname":       nil,
					"signal":         nil,
					"downlink_mbps":  nil,
					"uplink_mbps":    nil,
					"connected_time": nil,
					"downlink_bytes": int64(0),
					"uplink_bytes":   int64(0),
					"rx_bytes":       int64(0),
					"tx_bytes":       int64(0),
				}
				continue
			}
			if cur == nil {
				continue
			}
			parts := strings.SplitN(t, ":", 2)
			if len(parts) != 2 {
				continue
			}
			k := strings.ToLower(strings.TrimSpace(parts[0]))
			v := strings.TrimSpace(parts[1])
			switch k {
			case "signal", "signal avg", "tx ack signal":
				if cur["signal"] == nil {
					fields := strings.Fields(v)
					if len(fields) > 0 {
						if dbm, err := strconv.Atoi(fields[0]); err == nil && dbm < 0 && dbm > -110 {
							cur["signal"] = dbm
						}
					}
				}
			case "tx bitrate":
				fields := strings.Fields(v)
				if len(fields) >= 2 {
					cur["tx"] = fields[0] + " " + fields[1]
				}
				if mbps, ok := parseBitrateMbps(v); ok {
					cur["downlink_mbps"] = mbps
				}
			case "rx bitrate":
				fields := strings.Fields(v)
				if len(fields) >= 2 {
					cur["rx"] = fields[0] + " " + fields[1]
				}
				if mbps, ok := parseBitrateMbps(v); ok {
					cur["uplink_mbps"] = mbps
				}
			case "connected time":
				fields := strings.Fields(v)
				if len(fields) > 0 {
					if sec, err := strconv.Atoi(fields[0]); err == nil {
						cur["connected_time"] = sec
						if sec < 60 {
							cur["conn"] = "< 1 分钟"
						} else if sec < 3600 {
							cur["conn"] = fmt.Sprintf("%d 分钟", sec/60)
						} else {
							cur["conn"] = fmt.Sprintf("%d 小时 %d 分", sec/3600, (sec%3600)/60)
						}
					}
				}
			case "rx bytes":
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					cur["rx_bytes"] = n
					cur["uplink_bytes"] = n
				}
			case "tx bytes":
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					cur["tx_bytes"] = n
					cur["downlink_bytes"] = n
				}
			}
		}
		flush()
		sort.Slice(stations, func(i, j int) bool { return jsonStr(stations[i]["mac"]) < jsonStr(stations[j]["mac"]) })
		return stations, leases
	}

	// Fallback only when `iw station dump` is unavailable: strictly include REACHABLE/DELAY neighbors.
	for mac, ip := range reachableByMac {
		if seen[mac] {
			continue
		}
		seen[mac] = true
		h := hostByMac[mac]
		if h == "" {
			if mh := lookupMdnsHostname(ip); mh != "" {
				h = mh
			}
		}
		var host any
		if h != "" {
			host = h
		}
		stations = append(stations, map[string]any{
			"mac":      mac,
			"ip":       ip,
			"host":     host,
			"hostname": host,
		})
		leases = append(leases, map[string]any{
			"expires": leaseExpiryForMac(mac, 0),
			"mac":     mac,
			"ip":      ip,
			"host":    host,
		})
	}
	sort.Slice(stations, func(i, j int) bool { return jsonStr(stations[i]["mac"]) < jsonStr(stations[j]["mac"]) })
	return stations, leases
}

func defaultHotspotSSID() string {
	raw := nonEmpty(getprop("ro.product.marketname"), getprop("ro.product.model"))
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "Android-Hotspot"
	}
	if len([]byte(raw)) > 32 {
		runes := []rune(raw)
		for len(runes) > 0 && len([]byte(string(runes))) > 32 {
			runes = runes[:len(runes)-1]
		}
		raw = strings.TrimSpace(string(runes))
	}
	if raw == "" {
		return "Android-Hotspot"
	}
	return raw
}

// syncFixedHotspotIP aligns the fixed /32 host alias on the active hotspot interface
// with RuntimeConfig.FixedLanIP whenever hotspot is active (independent of LuCI ListenLAN).
func (b *BridgeServer) syncFixedHotspotIP(rt *hotspotRuntime) {
	if rt == nil {
		return
	}
	cfg := loadRuntimeConfig(b.baseDir)
	desired := ""
	if rt.Active && rt.Iface != "" && rt.IP != "" {
		desired = cfg.FixedLanIP
	}
	activeFixed, conflict := ensureFixedHotspotIP(rt.Iface, rt.IP, desired)
	rt.FixedIP = activeFixed
	rt.FixedIPConflict = conflict
}

// syncHotspotFiles updates /run/bixi-hotspot/{status.json,dnsmasq.leases} so dash.uc reads live Android hotspot
// (including host-resolved stations & mDNS hostnames without needing container nl80211/hostapd).
func (b *BridgeServer) syncHotspotFiles() (hotspotRuntime, []map[string]any, []map[string]any) {
	rt := detectHotspotRuntime()
	b.syncFixedHotspotIP(&rt)
	stations, leases := parseAndroidHotspotClients(rt.Iface)
	hsDir := filepath.Join(b.baseDir, "run", "hotspot")
	_ = os.MkdirAll(hsDir, 0o755)

	cfg := loadRuntimeConfig(b.baseDir)
	statusObj := map[string]any{
		"active":            rt.Active,
		"iface":             emptyToNil(rt.Iface),
		"ip":                emptyToNil(rt.IP),
		"fixed_ip":          emptyToNil(rt.FixedIP),
		"fixed_lan_ip":      cfg.FixedLanIP,
		"fixed_ip_conflict": emptyToNil(rt.FixedIPConflict),
		"band":              emptyToNil(rt.Band),
		"standard":          emptyToNil(rt.Standard),
		"ssid":              emptyToNil(rt.SSID),
		"security":          normalizeHotspotSecurity(rt.Security),
		"hidden":            rt.Hidden,
		"channel":           emptyToNil(rt.Channel),
		"country":           emptyToNil(rt.Country),
		"freq":              rt.Freq,
		"width":             emptyToNil(rt.Width),
		"clients":           stations,
		"clients_count":     len(stations),
	}
	_ = writeJSONAtomic(filepath.Join(hsDir, "status.json"), statusObj)

	var lb strings.Builder
	for _, l := range leases {
		exp := jsonInt64(l["expires"], time.Now().Unix()+3600)
		mac := jsonStr(l["mac"])
		ip := jsonStr(l["ip"])
		host := nonEmpty(jsonStr(l["host"]), "*")
		// Sanitize whitespace in hostnames for dnsmasq.leases column safety
		host = strings.ReplaceAll(host, " ", "_")
		fmt.Fprintf(&lb, "%d %s %s %s *\n", exp, mac, ip, host)
	}
	tmpLease := filepath.Join(hsDir, "dnsmasq.leases.tmp")
	if err := os.WriteFile(tmpLease, []byte(lb.String()), 0o644); err == nil {
		_ = os.Rename(tmpLease, filepath.Join(hsDir, "dnsmasq.leases"))
	}
	return rt, stations, leases
}

func (b *BridgeServer) handleHotspotStatus() map[string]any {
	rt, stations, leases := b.syncHotspotFiles()
	cfg := loadRuntimeConfig(b.baseDir)
	return map[string]any{
		"ok":                true,
		"active":            rt.Active,
		"iface":             emptyToNil(rt.Iface),
		"ip":                emptyToNil(rt.IP),
		"fixed_ip":          emptyToNil(rt.FixedIP),
		"fixed_lan_ip":      cfg.FixedLanIP,
		"fixed_ip_conflict": emptyToNil(rt.FixedIPConflict),
		"band":              emptyToNil(rt.Band),
		"standard":          emptyToNil(rt.Standard),
		"ssid":              emptyToNil(rt.SSID),
		"security":          normalizeHotspotSecurity(rt.Security),
		"hidden":            rt.Hidden,
		"channel":           emptyToNil(rt.Channel),
		"country":           emptyToNil(rt.Country),
		"freq":              rt.Freq,
		"width":             emptyToNil(rt.Width),
		"clients":           stations,
		"clients_count":     len(stations),
		"leases":            leases,
	}
}

func (b *BridgeServer) handleHotspotClients() map[string]any {
	rt := detectHotspotRuntime()
	stations, _ := parseAndroidHotspotClients(rt.Iface)
	return map[string]any{
		"ok":            true,
		"iface":         emptyToNil(rt.Iface),
		"active":        rt.Active,
		"clients":       stations,
		"clients_count": len(stations),
		"count":         len(stations),
		"ts":            time.Now().Unix(),
	}
}

func (b *BridgeServer) handleHotspotConfigGet() map[string]any {
	rt := detectHotspotRuntime()
	b.syncFixedHotspotIP(&rt)
	stations, _ := parseAndroidHotspotClients(rt.Iface)
	saved := readJSONMap(filepath.Join(b.stateDir(), "hotspot.json"))
	ssid := rt.SSID
	if ssid == "" && saved != nil {
		ssid = jsonStr(saved["ssid"])
	}
	pass := rt.Passphrase
	if pass == "" && saved != nil {
		pass = nonEmpty(jsonStr(saved["passphrase"]), jsonStr(saved["password"]))
	}
	band := rt.Band
	if band == "" && saved != nil {
		band = jsonStr(saved["band"])
	}
	if band == "" {
		band = "a"
	}
	sec := normalizeHotspotSecurity(rt.Security)
	if sec == "open" && pass != "" && rt.Passphrase == "" {
		sec = "wpa2"
	}
	hasPass := sec != "open" && pass != ""
	cfg := loadRuntimeConfig(b.baseDir)
	lanURL := ""
	dynURL := ""
	if cfg.ListenLAN && rt.Active {
		if rt.IP != "" {
			dynURL = fmt.Sprintf("http://%s:%d", rt.IP, cfg.Port)
		}
		if rt.FixedIP != "" {
			lanURL = fmt.Sprintf("http://%s:%d", rt.FixedIP, cfg.Port)
		} else {
			lanURL = dynURL
		}
	}
	return map[string]any{
		"ok":                true,
		"active":            rt.Active,
		"enabled":           rt.Active,
		"iface":             emptyToNil(rt.Iface),
		"ssid":              ssid,
		"band":              band,
		"standard":          nonEmpty(rt.Standard, "6"),
		"security":          sec,
		"hidden":            rt.Hidden,
		"channel":           nonEmpty(rt.Channel, "auto"),
		"freq":              rt.Freq,
		"width":             emptyToNil(rt.Width),
		"country":           nonEmpty(rt.Country, "CN"),
		"txpower":           "auto",
		"has_psk":           hasPass,
		"has_password":      hasPass,
		"passphrase":        pass,
		"clients_count":     len(stations),
		"ap_ip":             emptyToNil(rt.IP),
		"ip":                emptyToNil(rt.IP),
		"fixed_ip":          emptyToNil(rt.FixedIP),
		"fixed_lan_ip":      cfg.FixedLanIP,
		"fixed_ip_active":   rt.FixedIP != "",
		"fixed_ip_conflict": emptyToNil(rt.FixedIPConflict),
		"port":              cfg.Port,
		"lan_url":           emptyToNil(lanURL),
		"dynamic_lan_url":   emptyToNil(dynURL),
		"listen_lan":        cfg.ListenLAN,
	}
}

func (b *BridgeServer) handleHotspotFixedIpSet(raw any) map[string]any {
	cleanIP, err := validateFixedLanIP(jsonStr(raw))
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	rt := detectHotspotRuntime()
	conflict := ""
	if rt.Active && rt.Iface != "" && cleanIP != "" && rt.IP != cleanIP {
		if otherIf, clash := hasNonHotspotIPConflict(rt.Iface, cleanIP); clash {
			conflict = fmt.Sprintf("固定 IP %s 与网卡 %s 冲突，已跳过绑定", cleanIP, otherIf)
		}
	}
	cfg := loadRuntimeConfig(b.baseDir)
	cfg.FixedLanIP = cleanIP
	if err := saveRuntimeConfig(b.baseDir, cfg); err != nil {
		return map[string]any{"ok": false, "error": "保存固定 IP 配置失败: " + err.Error()}
	}

	// Defer /32 alias modification + optional uhttpd reload until AFTER this RPC response
	// has been flushed back to uhttpd/LuCI so Netlink never interrupts the in-flight response.
	expectedFixed := ""
	if rt.Active && rt.Iface != "" && rt.IP != "" && cleanIP != "" && conflict == "" {
		expectedFixed = cleanIP
	}
	go func(needReload bool) {
		time.Sleep(400 * time.Millisecond)
		invalidateHotspotCache()
		_, _, _ = b.syncHotspotFiles()
		if needReload && b.onReload != nil {
			b.onReload()
		}
	}(cfg.ListenLAN && rt.Active)

	lanURL := ""
	if cfg.ListenLAN && rt.Active && expectedFixed != "" {
		lanURL = fmt.Sprintf("http://%s:%d", expectedFixed, cfg.Port)
	}
	return map[string]any{
		"ok":                true,
		"fixed_lan_ip":      cfg.FixedLanIP,
		"fixed_ip":          emptyToNil(expectedFixed),
		"fixed_ip_active":   expectedFixed != "",
		"fixed_ip_conflict": emptyToNil(conflict),
		"port":              cfg.Port,
		"lan_url":           emptyToNil(lanURL),
		"active":            rt.Active,
		"iface":             emptyToNil(rt.Iface),
		"ip":                emptyToNil(rt.IP),
	}
}

func startSoftApWithParams(ssid, sec, pass, band string, hidden bool) (int, string, string) {
	secArg := "wpa2"
	switch normalizeHotspotSecurity(sec) {
	case "open":
		secArg = "open"
	case "wpa3":
		secArg = "wpa3"
	case "wpa2-wpa3":
		secArg = "wpa3_transition"
	default:
		secArg = "wpa2"
	}
	bandArg := "5"
	switch strings.ToLower(strings.TrimSpace(band)) {
	case "bg", "2g", "2.4", "2":
		bandArg = "2"
	case "6ghz", "6g", "6":
		bandArg = "6"
	default:
		bandArg = "5"
	}
	args := []string{"wifi", "start-softap", ssid, secArg}
	if secArg != "open" {
		args = append(args, pass)
	}
	args = append(args, "-b", bandArg)
	if hidden {
		args = append(args, "-x")
	}
	return runAndroidCmd(12*time.Second, "/system/bin/cmd", args...)
}

func (b *BridgeServer) handleHotspotSet(on bool) map[string]any {
	if on {
		// Always start via `connectivity tethering wifi start` so Android creates full NAT/DHCP tethering!
		rc, out, errStr := runAndroidCmd(12*time.Second, "/system/bin/cmd", "connectivity", "tethering", "wifi", "start")
		if rc != 0 {
			xmlCfg := readAndroidSoftApXML()
			saved := readJSONMap(filepath.Join(b.stateDir(), "hotspot.json"))
			ssid := nonEmpty(xmlCfg.SSID, nonEmpty(jsonStr(saved["ssid"]), defaultHotspotSSID()))
			sec := nonEmpty(xmlCfg.Security, nonEmpty(jsonStr(saved["security"]), "wpa2"))
			pass := nonEmpty(xmlCfg.Passphrase, nonEmpty(jsonStr(saved["passphrase"]), jsonStr(saved["password"])))
			band := nonEmpty(xmlCfg.Band, nonEmpty(jsonStr(saved["band"]), "a"))
			hidden := xmlCfg.Hidden
			if normalizeHotspotSecurity(sec) == "open" || len(pass) >= 8 {
				rc, out, errStr = startSoftApWithParams(ssid, sec, pass, band, hidden)
			}
		}
		if rc != 0 {
			return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out, "开启热点失败，请检查 Wi-Fi/热点状态")}
		}
	} else {
		rc1, out1, err1 := runAndroidCmd(10*time.Second, "/system/bin/cmd", "connectivity", "tethering", "wifi", "stop")
		rc2, out2, err2 := runAndroidCmd(10*time.Second, "/system/bin/cmd", "wifi", "stop-softap")
		if rc1 != 0 && rc2 != 0 {
			return map[string]any{"ok": false, "error": lastLine(err2+"\n"+out2+"\n"+err1+"\n"+out1, "关闭热点失败")}
		}
	}
	invalidateHotspotCache()
	b.syncHotspotFiles()
	return map[string]any{"ok": true, "active": on, "config": b.handleHotspotConfigGet()}
}

func (b *BridgeServer) handleHotspotConfigSet(raw any) map[string]any {
	m, ok := raw.(map[string]any)
	if !ok {
		return map[string]any{"ok": false, "error": "配置参数无效"}
	}
	cur := b.handleHotspotConfigGet()
	saved := readJSONMap(filepath.Join(b.stateDir(), "hotspot.json"))
	if saved == nil {
		saved = map[string]any{}
	}

	// Normalize both `password` and `passphrase`
	newPass := ""
	passProvided := false
	if v, exists := m["passphrase"]; exists && strings.TrimSpace(jsonStr(v)) != "" {
		newPass = jsonStr(v)
		passProvided = true
	} else if v, exists := m["password"]; exists && strings.TrimSpace(jsonStr(v)) != "" {
		newPass = jsonStr(v)
		passProvided = true
	}

	ssid := nonEmpty(strings.TrimSpace(jsonStr(m["ssid"])), nonEmpty(jsonStr(cur["ssid"]), defaultHotspotSSID()))
	if len([]byte(ssid)) > 32 {
		return map[string]any{"ok": false, "error": "热点名称（SSID）UTF-8 编码不能超过 32 字节（约 10 个汉字）"}
	}
	sec := normalizeHotspotSecurity(nonEmpty(jsonStr(m["security"]), jsonStr(cur["security"])))
	band := nonEmpty(strings.TrimSpace(jsonStr(m["band"])), nonEmpty(jsonStr(cur["band"]), "a"))
	hidden, hasHidden := parseBoolArg(m["hidden"])
	if !hasHidden {
		hidden, _ = cur["hidden"].(bool)
	}
	effectivePass := nonEmpty(newPass, jsonStr(cur["passphrase"]))
	if sec != "open" && (len(effectivePass) < 8 || (passProvided && len(newPass) < 8)) {
		return map[string]any{"ok": false, "error": "WPA2/WPA3 加密模式至少需要设置 8 位热点密码"}
	}

	saved["ssid"] = ssid
	saved["security"] = sec
	saved["band"] = band
	saved["hidden"] = hidden
	if effectivePass != "" {
		saved["passphrase"] = effectivePass
	}
	for _, k := range []string{"channel", "country"} {
		if v, exists := m[k]; exists {
			saved[k] = v
		}
	}
	_ = writeJSONAtomic(filepath.Join(b.stateDir(), "hotspot.json"), saved)

	if cc := strings.ToUpper(strings.TrimSpace(jsonStr(m["country"]))); len(cc) == 2 {
		_, _, _ = runAndroidCmd(4*time.Second, "/system/bin/cmd", "wifi", "force-country-code", "enabled", cc)
	}

	wantEnabled, hasEnabled := parseBoolArg(m["enabled"])
	wasActive, _ := cur["active"].(bool)
	var applyWarn string
	if hasEnabled && !wantEnabled {
		res := b.handleHotspotSet(false)
		if ok, _ := res["ok"].(bool); !ok {
			return res
		}
	} else if (hasEnabled && wantEnabled) || wasActive {
		// Check whether SoftAP parameters actually changed vs current live config
		paramsChanged := ssid != jsonStr(cur["ssid"]) ||
			sec != normalizeHotspotSecurity(jsonStr(cur["security"])) ||
			band != jsonStr(cur["band"]) ||
			hidden != (cur["hidden"] == true) ||
			passProvided
		if paramsChanged && (sec == "open" || len(effectivePass) >= 8) {
			if wasActive {
				_, _, _ = runAndroidCmd(6*time.Second, "/system/bin/cmd", "connectivity", "tethering", "wifi", "stop")
				_, _, _ = runAndroidCmd(6*time.Second, "/system/bin/cmd", "wifi", "stop-softap")
				time.Sleep(500 * time.Millisecond)
			}
			// First try start-softap with custom parameters; if DHCP/NAT tethering is required, warn cleanly.
			rc, out, errStr := startSoftApWithParams(ssid, sec, effectivePass, band, hidden)
			if rc != 0 {
				rc2, out2, err2 := runAndroidCmd(10*time.Second, "/system/bin/cmd", "connectivity", "tethering", "wifi", "start")
				if rc2 != 0 {
					return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out+"\n"+err2+"\n"+out2, "应用热点配置失败")}
				}
				applyWarn = "热点已按系统配置启动（如修改未生效请在系统个人热点页同步）"
			} else {
				// Ensure tethering NAT/DHCP is active for clients connecting to the updated SoftAP
				_, _, _ = runAndroidCmd(6*time.Second, "/system/bin/cmd", "connectivity", "tethering", "wifi", "start")
			}
		} else if !wasActive && hasEnabled && wantEnabled {
			res := b.handleHotspotSet(true)
			if ok, _ := res["ok"].(bool); !ok {
				return res
			}
		}
	} else {
		applyWarn = "配置已保存；当前热点处于关闭状态，开启热点或直接在系统个人热点页开启后生效"
	}

	invalidateHotspotCache()
	time.Sleep(300 * time.Millisecond)
	b.syncHotspotFiles()
	resp := map[string]any{
		"ok":     true,
		"saved":  true,
		"config": b.handleHotspotConfigGet(),
	}
	if applyWarn != "" {
		resp["note"] = applyWarn
	}
	return resp
}

func (b *BridgeServer) handleHotspotKick(mac string) map[string]any {
	m := strings.ToLower(strings.TrimSpace(mac))
	if !isUnicastPeerMac(m) {
		return map[string]any{"ok": false, "error": "无效的客户端 MAC 地址"}
	}
	rt := detectHotspotRuntime()
	if !rt.Active || rt.Iface == "" {
		return map[string]any{"ok": false, "error": "当前热点未运行"}
	}
	rc, out, errStr := runAndroidCmd(5*time.Second, findHostIwBin(), "dev", rt.Iface, "station", "del", m)
	if rc != 0 {
		return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out, "踢出客户端失败")}
	}
	return map[string]any{"ok": true, "kicked": m, "iface": rt.Iface}
}

func escapeWifiQRField(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `;`, `\;`, `,`, `\,`, `:`, `\:`, `"`, `\"`)
	return r.Replace(s)
}

func (b *BridgeServer) handleHotspotQR() map[string]any {
	cfg := b.handleHotspotConfigGet()
	ssid := jsonStr(cfg["ssid"])
	if ssid == "" {
		return map[string]any{"ok": false, "error": "未读取到热点 SSID，请先开启或配置热点"}
	}
	sec := normalizeHotspotSecurity(jsonStr(cfg["security"]))
	pass := jsonStr(cfg["passphrase"])
	hidden, _ := cfg["hidden"].(bool)

	qrType := "WPA"
	if sec == "open" {
		qrType = "nopass"
		pass = ""
	} else if sec == "wpa3" {
		qrType = "SAE"
	}
	hiddenFlag := ""
	if hidden {
		hiddenFlag = "H:true;"
	}
	payload := fmt.Sprintf("WIFI:T:%s;S:%s;P:%s;%s;", qrType, escapeWifiQRField(ssid), escapeWifiQRField(pass), hiddenFlag)
	res := map[string]any{
		"ok":       true,
		"ssid":     ssid,
		"security": sec,
		"hidden":   hidden,
		"payload":  payload,
		"qr_text":  payload,
	}
	if pngB64, err := encodeQRPNGBase64(payload, 6); err == nil && pngB64 != "" {
		res["png_base64"] = pngB64
	}
	return res
}

func (b *BridgeServer) handleHotspotIdleGet() map[string]any {
	saved := readJSONMap(filepath.Join(b.stateDir(), "hotspot-idle.json"))
	mins := 0
	if saved != nil {
		mins = jsonInt(saved["minutes"], 0)
	}
	return map[string]any{
		"ok":       true,
		"minutes":  mins,
		"enabled":  mins > 0,
		"charging": isExternalPower(),
	}
}

func (b *BridgeServer) handleHotspotIdleSet(raw any) map[string]any {
	mins := jsonInt(raw, -1)
	if mins < 0 || (mins > 0 && (mins < 5 || mins > 120)) {
		return map[string]any{"ok": false, "error": "空闲关闭时间需为 0（关闭）或 5–120 分钟"}
	}
	_ = writeJSONAtomic(filepath.Join(b.stateDir(), "hotspot-idle.json"), map[string]any{"minutes": mins})
	idleMu.Lock()
	idleLastActiveAt = time.Now()
	idleMu.Unlock()
	return map[string]any{"ok": true, "minutes": mins, "enabled": mins > 0}
}

func isExternalPower() bool {
	for _, name := range []string{"xiaomi-mca-usb", "usb", "wireless", "ac"} {
		if readTrim(filepath.Join("/sys/class/power_supply", name, "online")) == "1" {
			return true
		}
	}
	st := readTrim("/sys/class/power_supply/battery/status")
	return st == "Charging" || st == "Full"
}

func (b *BridgeServer) tickHotspotIdle() {
	saved := readJSONMap(filepath.Join(b.stateDir(), "hotspot-idle.json"))
	if saved == nil {
		return
	}
	mins := jsonInt(saved["minutes"], 0)
	if mins <= 0 || isExternalPower() {
		idleMu.Lock()
		idleLastActiveAt = time.Now()
		idleMu.Unlock()
		return
	}
	rt := detectHotspotRuntime()
	if !rt.Active {
		idleMu.Lock()
		idleLastActiveAt = time.Now()
		idleMu.Unlock()
		return
	}
	stations, _ := parseAndroidHotspotClients(rt.Iface)
	if len(stations) > 0 {
		idleMu.Lock()
		idleLastActiveAt = time.Now()
		idleMu.Unlock()
		return
	}
	idleMu.Lock()
	elapsed := time.Since(idleLastActiveAt)
	idleMu.Unlock()
	if elapsed >= time.Duration(mins)*time.Minute {
		_, _, _ = runAndroidCmd(10*time.Second, "/system/bin/cmd", "connectivity", "tethering", "wifi", "stop")
		_, _, _ = runAndroidCmd(10*time.Second, "/system/bin/cmd", "wifi", "stop-softap")
		invalidateHotspotCache()
		idleMu.Lock()
		idleLastActiveAt = time.Now()
		idleMu.Unlock()
	}
}

// ---------- SMS (Android mmssms.db + native QMI WMS 0x05 send + content delete/read) ----------

func resolveSmsDBPath() string {
	return pickBestAndroidDB([]string{
		"/data/user_de/0/com.android.providers.telephony/databases/mmssms.db",
		"/data/data/com.android.providers.telephony/databases/mmssms.db",
	}, "/data/user_de/0/com.android.providers.telephony/databases/mmssms.db")
}

func formatIsoTS(sec int64) string {
	loc := time.Local
	if loc == nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	if sec <= 0 {
		return time.Unix(0, 0).In(loc).Format("2006-01-02 15:04:05-07:00")
	}
	return time.Unix(sec, 0).In(loc).Format("2006-01-02 15:04:05-07:00")
}

func smsRowToDict(r map[string]any, slot int) map[string]any {
	id := jsonInt(r["_id"], 0)
	peer := jsonStr(r["address"])
	body := jsonStr(r["body"])
	msgType := jsonInt(r["type"], 1) // 1=inbox, 2=sent, 4=outbox, 5=failed
	dateMs := jsonInt64(r["date"], 0)
	sec := dateMs / 1000
	if dateMs > 0 && dateMs < 100000000000 {
		sec = dateMs
	}
	readFlag := jsonInt(r["read"], 1)
	dir := "mt"
	status := "read"
	state := "received"
	if msgType != 1 {
		dir = "mo"
		if msgType == 5 {
			status = "undeliv"
			state = "undelivered"
		} else {
			status = "sent"
			state = "sent"
		}
	} else if readFlag == 0 {
		status = "unread"
	}
	preview := strings.TrimSpace(reWhitespaceRun.ReplaceAllString(body, " "))
	runes := []rune(preview)
	if len(runes) > 80 {
		preview = string(runes[:80])
	}
	return map[string]any{
		"id":       id,
		"slot":     slot,
		"peer":     peer,
		"dir":      dir,
		"status":   status,
		"state":    state,
		"read":     readFlag != 0,
		"time":     sec,
		"time_iso": formatIsoTS(sec),
		"preview":  preview,
		"text":     body,
	}
}

// slotSubIDs resolves authoritative Android subscription IDs for a physical SIM slot (0 or 1).
// Uses `dumpsys isub` (via readAndroidModemSnap) as primary truth and augments with matching
// historical `siminfo` rows (same sim_id or same icc_id), strictly excluding the other slot's subId.
func (b *BridgeServer) slotSubIDs(slot int) []string {
	otherSlot := 1 - slot
	snap := readAndroidModemSnap(b.baseDir, false)
	otherCurSub := snap.Phones[otherSlot].SubID

	seen := map[int]bool{}
	if curSub := snap.Phones[slot].SubID; curSub > 0 {
		seen[curSub] = true
	}
	myICCID := strings.TrimSpace(snap.Phones[slot].ICCID)

	_, simInfo := readSimInfoFromDB(b.baseDir)
	for subID, info := range simInfo {
		if subID <= 0 || subID == otherCurSub {
			continue
		}
		if info.Slot == slot || (myICCID != "" && info.ICCID != "" && strings.EqualFold(info.ICCID, myICCID)) {
			seen[subID] = true
		}
	}

	// Historical rows in siminfo matching our ICCID even if sim_id=-1 (inactive past sub)
	if myICCID != "" && reDigitsOnly.MatchString(myICCID) {
		if rows, err := runContainerSQLiteJSON(b.baseDir, telephonyDBPath(),
			fmt.Sprintf("SELECT _id FROM siminfo WHERE icc_id='%s' LIMIT 16;", myICCID)); err == nil {
			for _, r := range rows {
				if subID := jsonInt(r["_id"], -1); subID > 0 && subID != otherCurSub {
					seen[subID] = true
				}
			}
		}
	}

	var nums []int
	for id := range seen {
		nums = append(nums, id)
	}
	sort.Ints(nums)
	ids := make([]string, 0, len(nums))
	for _, id := range nums {
		ids = append(ids, strconv.Itoa(id))
	}
	return ids
}

// buildSlotSubIDFilter builds a strict SQL WHERE clause separating SIM1 and SIM2.
// NEVER degrades to "1=1" so SIM1 and SIM2 inboxes can never mix!
func buildSlotSubIDFilter(slot int, slotIDs, otherIDs []string) string {
	if len(slotIDs) > 0 {
		inMy := fmt.Sprintf("sub_id IN (%s)", strings.Join(slotIDs, ","))
		if slot == 0 {
			// Include legacy orphan rows (sub_id IS NULL or <= 0) on SIM1 only, never touching SIM2's sub_id.
			return fmt.Sprintf("(%s OR sub_id IS NULL OR sub_id <= 0)", inMy)
		}
		return inMy
	}
	// If this slot has no known sub_id (e.g. absent SIM or unreadable isub), never mix the other slot's messages.
	if slot == 0 && len(otherIDs) > 0 {
		return fmt.Sprintf("(sub_id IS NULL OR sub_id <= 0)")
	}
	return "1=0"
}

func (b *BridgeServer) slotSubIDFilter(slot int) string {
	myIDs := b.slotSubIDs(slot)
	otherIDs := b.slotSubIDs(1 - slot)
	return buildSlotSubIDFilter(slot, myIDs, otherIDs)
}

func (b *BridgeServer) resolveSmsWhereClause(slot int, dbPath string, extraCond string) (where string, total, unread, maxID int, err error) {
	where = b.slotSubIDFilter(slot)
	cond := where
	if extraCond != "" {
		cond = fmt.Sprintf("(%s) AND (%s)", where, extraCond)
	}
	cntRows, qerr := runContainerSQLiteJSON(b.baseDir, dbPath,
		fmt.Sprintf("SELECT COUNT(*) AS total, SUM(CASE WHEN type=1 AND read=0 THEN 1 ELSE 0 END) AS unread, COALESCE(MAX(_id),0) AS max_id FROM sms WHERE %s;", cond))
	if qerr != nil {
		return where, 0, 0, 0, qerr
	}
	if len(cntRows) == 0 {
		return where, 0, 0, 0, nil
	}
	return where, jsonInt(cntRows[0]["total"], 0), jsonInt(cntRows[0]["unread"], 0), jsonInt(cntRows[0]["max_id"], 0), nil
}

func (b *BridgeServer) handleSmsList(slot, page int) map[string]any {
	if page < 1 {
		page = 1
	}
	dbPath := resolveSmsDBPath()
	where, total, unread, maxID, err := b.resolveSmsWhereClause(slot, dbPath, "")
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("sms db error: %v", err)}
	}
	pages := (total + smsPageSize - 1) / smsPageSize
	if pages < 1 {
		pages = 1
	}
	if page > pages {
		page = pages
	}
	offset := (page - 1) * smsPageSize
	rows, err := runContainerSQLiteJSON(b.baseDir, dbPath,
		fmt.Sprintf("SELECT _id, address, body, date, type, read, sub_id FROM sms WHERE %s ORDER BY _id DESC LIMIT %d OFFSET %d;", where, smsPageSize, offset))
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("sms db error: %v", err)}
	}
	msgs := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		msgs = append(msgs, smsRowToDict(r, slot))
	}
	return map[string]any{
		"ok":       true,
		"slot":     slot,
		"page":     page,
		"pages":    pages,
		"per_page": smsPageSize,
		"total":    total,
		"unread":   unread,
		"max_id":   maxID,
		"msgs":     msgs,
	}
}

func (b *BridgeServer) handleSmsShow(slot, msgID int) map[string]any {
	where := b.slotSubIDFilter(slot)
	rows, err := runContainerSQLiteJSON(b.baseDir, resolveSmsDBPath(),
		fmt.Sprintf("SELECT _id, address, body, date, type, read, sub_id FROM sms WHERE _id=%d AND (%s) LIMIT 1;", msgID, where))
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("sms db error: %v", err)}
	}
	if len(rows) == 0 {
		return map[string]any{"ok": false, "error": fmt.Sprintf("message %d not found in SIM%d", msgID, slot+1)}
	}
	// Mark unread inbox SMS as read in Android TelephonyProvider so unread badge clears cleanly
	if jsonInt(rows[0]["type"], 1) == 1 && jsonInt(rows[0]["read"], 1) == 0 {
		uri := fmt.Sprintf("content://sms/%d", msgID)
		_, _, _ = runAndroidCmd(3*time.Second, "/system/bin/content", "update", "--uri", uri, "--bind", "read:i:1", "--bind", "seen:i:1")
		rows[0]["read"] = 1
	}
	return map[string]any{"ok": true, "msg": smsRowToDict(rows[0], slot)}
}

func (b *BridgeServer) handleSmsSync(slot, afterID int) map[string]any {
	dbPath := resolveSmsDBPath()
	where, total, unread, maxID, err := b.resolveSmsWhereClause(slot, dbPath, "type=1")
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("sms db error: %v", err)}
	}
	// On very first sync (afterID==0), return only latest 20 messages so sms-forward doesn't flood historical SMS!
	var q string
	if afterID <= 0 {
		q = fmt.Sprintf("SELECT _id, address, body, date, type, read, sub_id FROM (SELECT _id, address, body, date, type, read, sub_id FROM sms WHERE (%s) AND type=1 ORDER BY _id DESC LIMIT 20) ORDER BY _id ASC;", where)
	} else {
		q = fmt.Sprintf("SELECT _id, address, body, date, type, read, sub_id FROM sms WHERE (%s) AND type=1 AND _id>%d ORDER BY _id ASC LIMIT 50;", where, afterID)
	}
	rows, err := runContainerSQLiteJSON(b.baseDir, dbPath, q)
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("sms db error: %v", err)}
	}
	msgs := make([]map[string]any, 0, len(rows))
	cursor := afterID
	for _, r := range rows {
		d := smsRowToDict(r, slot)
		msgs = append(msgs, d)
		if id := jsonInt(d["id"], 0); id > cursor {
			cursor = id
		}
	}
	if cursor < maxID && afterID <= 0 {
		cursor = maxID
	}
	return map[string]any{
		"ok":       true,
		"slot":     slot,
		"total":    total,
		"unread":   unread,
		"max_id":   cursor,
		"has_more": cursor < maxID,
		"messages": msgs,
	}
}

func isBinderParcelOK(out string) bool {
	if strings.Contains(out, "Exception") || strings.Contains(out, "Error") {
		return false
	}
	if m := reParcelFirstWord.FindStringSubmatch(out); m != nil {
		return m[1] == "00000000"
	}
	return false
}

func (b *BridgeServer) handleSmsSend(slot int, num, text string) map[string]any {
	num = strings.TrimSpace(num)
	if num == "" || len(num) > 32 || !reSmsPhone.MatchString(num) {
		return map[string]any{"ok": false, "error": "号码格式无效（仅支持数字和可选前导 +）"}
	}
	if strings.TrimSpace(text) == "" || len([]rune(text)) > 670 {
		return map[string]any{"ok": false, "error": "短信内容为空或超出最大长度"}
	}

	s := readAndroidModemSnap(b.baseDir, false)
	subID := s.Phones[slot].SubID
	if subID <= 0 {
		subID = slot + 1
	}

	// 1. Primary: native Qualcomm QMI WMS (0x05) direct 3GPP PDU send (supports dual-SIM, GSM-7, UCS-2 & UDH concat).
	qmiErr := sendSmsViaQmiWms(slot, num, text)
	if qmiErr == nil {
		// Best-effort record into Android Telephony sent box so both system SMS app & LuCI inbox show the sent message
		nowMs := time.Now().UnixMilli()
		_, _, _ = runAndroidCmd(4*time.Second, "/system/bin/content", "insert",
			"--uri", "content://sms/sent",
			"--bind", "address:s:"+num,
			"--bind", "body:s:"+text,
			"--bind", fmt.Sprintf("sub_id:i:%d", subID),
			"--bind", "read:i:1",
			"--bind", "seen:i:1",
			"--bind", "type:i:2",
			"--bind", fmt.Sprintf("date:l:%d", nowMs))
		return map[string]any{"ok": true, "method": "qmi-wms", "reply": "sent"}
	}

	// 2. Fallback: Binder ISMS with proper null markers (only accept zero exception code in Parcel word 0)
	rc, out, errStr := runAndroidCmd(15*time.Second, "/system/bin/service", "call", "isms", "5",
		"i32", strconv.Itoa(subID),
		"s16", "com.android.shell",
		"null",
		"s16", num,
		"null",
		"s16", text,
		"i32", "0",
		"i32", "0",
		"i32", "0",
		"i64", "0")
	if rc == 0 && isBinderParcelOK(out) {
		return map[string]any{"ok": true, "method": "android-isms", "reply": "queued"}
	}
	return map[string]any{
		"ok":    false,
		"error": fmt.Sprintf("短信发送失败（QMI WMS: %v；ISMS 回退: %s）", qmiErr, lastLine(errStr+"\n"+out, "Binder 返回异常")),
	}
}

func (b *BridgeServer) handleSmsDelete(slot int, hasSlot bool, msgID int) map[string]any {
	if msgID <= 0 {
		return map[string]any{"ok": false, "error": "无效的短信 ID"}
	}
	if hasSlot {
		where := b.slotSubIDFilter(slot)
		rows, err := runContainerSQLiteJSON(b.baseDir, resolveSmsDBPath(),
			fmt.Sprintf("SELECT _id FROM sms WHERE _id=%d AND (%s) LIMIT 1;", msgID, where))
		if err == nil && len(rows) == 0 {
			return map[string]any{"ok": false, "error": fmt.Sprintf("短信 #%d 不属于 SIM%d，已拒绝跨卡删除", msgID, slot+1)}
		}
	}
	uri := fmt.Sprintf("content://sms/%d", msgID)
	rc, out, errStr := runAndroidCmd(6*time.Second, "/system/bin/content", "delete", "--uri", uri)
	if rc != 0 {
		return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out, "删除系统短信失败")}
	}
	return map[string]any{"ok": true, "deleted": msgID}
}

// ---------- TTL (Android iptables / ip6tables mangle table, IPv6 NDP safe) ----------

func (b *BridgeServer) ttlStatePath() string {
	return filepath.Join(b.stateDir(), "ttl.json")
}

func isTTLChainLive() bool {
	if _, err := os.Stat(iptablesBin); err != nil {
		return false
	}
	rc, _, _ := runAndroidCmd(3*time.Second, iptablesBin, "-w", "-t", "mangle", "-C", "POSTROUTING", "-j", ttlChainName)
	return rc == 0
}

func readGlobalSetting(key string) string {
	rc, out, _ := runAndroidCmd(3*time.Second, "/system/bin/settings", "get", "global", key)
	if rc != 0 {
		return ""
	}
	v := strings.TrimSpace(out)
	if v == "" || v == "null" {
		return ""
	}
	return v
}

func writeGlobalSetting(key, val string) {
	if val == "" {
		_, _, _ = runAndroidCmd(3*time.Second, "/system/bin/settings", "delete", "global", key)
		return
	}
	_, _, _ = runAndroidCmd(3*time.Second, "/system/bin/settings", "put", "global", key, val)
}

func applyTTLIptables(val *int, prevOffload string) error {
	// Cleanly detach ALL duplicate jumps and flush our dedicated chain without disturbing Clash/Surfing chains.
	for _, bin := range []string{iptablesBin, ip6tablesBin} {
		if _, err := os.Stat(bin); err != nil {
			continue
		}
		for i := 0; i < 8; i++ {
			rc, _, _ := runAndroidCmd(3*time.Second, bin, "-w", "-t", "mangle", "-D", "POSTROUTING", "-j", ttlChainName)
			if rc != 0 {
				break
			}
		}
		_, _, _ = runAndroidCmd(4*time.Second, bin, "-w", "-t", "mangle", "-F", ttlChainName)
		_, _, _ = runAndroidCmd(4*time.Second, bin, "-w", "-t", "mangle", "-X", ttlChainName)
	}
	if val == nil {
		if prevOffload == "1" {
			writeGlobalSetting("tether_offload_disabled", "1")
		} else if prevOffload == "0" {
			writeGlobalSetting("tether_offload_disabled", "0")
		} else {
			writeGlobalSetting("tether_offload_disabled", "")
		}
		return nil
	}
	// Disable Android tethering BPF/IPA offload while TTL mangle is active so hotspot traffic hits POSTROUTING.
	writeGlobalSetting("tether_offload_disabled", "1")
	n := strconv.Itoa(*val)
	// IPv4 TTL
	_, _, _ = runAndroidCmd(4*time.Second, iptablesBin, "-w", "-t", "mangle", "-N", ttlChainName)
	rc, out, errStr := runAndroidCmd(4*time.Second, iptablesBin, "-w", "-t", "mangle", "-A", ttlChainName, "-o", "rmnet_data+", "-j", "TTL", "--ttl-set", n)
	if rc != 0 {
		return fmt.Errorf("iptables TTL 规则应用失败: %s", lastLine(errStr+"\n"+out, "failed"))
	}
	rc, out, errStr = runAndroidCmd(4*time.Second, iptablesBin, "-w", "-t", "mangle", "-I", "POSTROUTING", "1", "-j", ttlChainName)
	if rc != 0 {
		return fmt.Errorf("iptables POSTROUTING 挂载失败: %s", lastLine(errStr+"\n"+out, "failed"))
	}
	// IPv6 Hop Limit (CRITICAL: exempt ICMPv6 NDP types 133-136 which RFC 4861 requires Hop Limit == 255!)
	if _, err := os.Stat(ip6tablesBin); err == nil {
		_, _, _ = runAndroidCmd(4*time.Second, ip6tablesBin, "-w", "-t", "mangle", "-N", ttlChainName)
		for _, icmpType := range []string{"133", "134", "135", "136"} {
			_, _, _ = runAndroidCmd(3*time.Second, ip6tablesBin, "-w", "-t", "mangle", "-A", ttlChainName, "-p", "ipv6-icmp", "--icmpv6-type", icmpType, "-j", "RETURN")
		}
		rc6, _, _ := runAndroidCmd(4*time.Second, ip6tablesBin, "-w", "-t", "mangle", "-A", ttlChainName, "-o", "rmnet_data+", "-j", "HL", "--hl-set", n)
		if rc6 == 0 {
			_, _, _ = runAndroidCmd(4*time.Second, ip6tablesBin, "-w", "-t", "mangle", "-I", "POSTROUTING", "1", "-j", ttlChainName)
		}
	}
	return nil
}

func (b *BridgeServer) handleTTLGet() map[string]any {
	saved := readJSONMap(b.ttlStatePath())
	enabled := 0
	var val any
	live := isTTLChainLive()
	if saved != nil && saved["enabled"] == true {
		if v := jsonInt(saved["value"], 0); v >= 1 && v <= 255 {
			enabled = 1
			val = v
		}
	}
	hwPaused := 0
	if enabled == 1 && readGlobalSetting("tether_offload_disabled") == "1" {
		hwPaused = 1
	}
	return map[string]any{
		"ok":         1,
		"enabled":    enabled,
		"live":       live,
		"value":      val,
		"backend":    "iptables",
		"mode":       "egress",
		"offload":    0,
		"offload_hw": 0,
		"hw_paused":  hwPaused,
		"iface":      []string{"rmnet_data+"},
	}
}

func (b *BridgeServer) handleTTLSet(raw any) map[string]any {
	s := strings.ToLower(strings.TrimSpace(jsonStr(raw)))
	var target *int
	if s != "off" && s != "" && s != "0" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 255 {
			return map[string]any{"ok": 0, "error": "TTL 必须为 off 或 1–255"}
		}
		target = &n
	}
	sysMu.Lock()
	defer sysMu.Unlock()
	prevSaved := readJSONMap(b.ttlStatePath())
	prevOffload := ""
	if prevSaved != nil {
		if sPrev, ok := prevSaved["prev_tether_offload"].(string); ok {
			prevOffload = sPrev
		}
	}
	if target != nil && (prevSaved == nil || prevSaved["enabled"] != true) {
		prevOffload = readGlobalSetting("tether_offload_disabled")
	}
	if err := applyTTLIptables(target, prevOffload); err != nil {
		return map[string]any{"ok": 0, "error": err.Error()}
	}
	if target == nil {
		_ = writeJSONAtomic(b.ttlStatePath(), map[string]any{"enabled": false, "value": nil})
	} else {
		_ = writeJSONAtomic(b.ttlStatePath(), map[string]any{
			"enabled":             true,
			"value":               *target,
			"prev_tether_offload": prevOffload,
		})
	}
	return b.handleTTLGet()
}

// ---------- Network Performance (TCP congestion control) & Acceleration ----------

func (b *BridgeServer) ensureNetperfBaseline() (string, string) {
	basePath := filepath.Join(b.stateDir(), "netperf-baseline.json")
	if m := readJSONMap(basePath); m != nil {
		alg := nonEmpty(jsonStr(m["algorithm"]), "cubic")
		qd := nonEmpty(jsonStr(m["qdisc"]), "pfifo_fast")
		return alg, qd
	}
	alg := nonEmpty(readTrim("/proc/sys/net/ipv4/tcp_congestion_control"), "cubic")
	qd := nonEmpty(readTrim("/proc/sys/net/core/default_qdisc"), "pfifo_fast")
	_ = writeJSONAtomic(basePath, map[string]any{"algorithm": alg, "qdisc": qd})
	return alg, qd
}

func (b *BridgeServer) handleNetperfGet() map[string]any {
	defAlg, defQdisc := b.ensureNetperfBaseline()
	curAlg := readTrim("/proc/sys/net/ipv4/tcp_congestion_control")
	curQdisc := readTrim("/proc/sys/net/core/default_qdisc")
	avail := strings.Fields(readTrim("/proc/sys/net/ipv4/tcp_available_congestion_control"))
	if avail == nil {
		avail = []string{}
	}
	saved := readJSONMap(filepath.Join(b.stateDir(), "netperf.json"))
	sel := "default"
	if saved != nil && jsonStr(saved["selection"]) != "" {
		sel = jsonStr(saved["selection"])
	} else if saved != nil && jsonStr(saved["algorithm"]) != "" {
		sel = jsonStr(saved["algorithm"])
	} else if curAlg != "" && curAlg != defAlg {
		sel = curAlg
	}
	return map[string]any{
		"ok":        true,
		"supported": curAlg != "",
		"available": avail,
		"current":   curAlg,
		"qdisc":     curQdisc,
		"selection": sel,
		"defaults":  map[string]any{"algorithm": defAlg, "qdisc": defQdisc},
	}
}

func (b *BridgeServer) handleNetperfSet(raw any) map[string]any {
	defAlg, defQdisc := b.ensureNetperfBaseline()
	sel := strings.ToLower(strings.TrimSpace(jsonStr(raw)))
	if sel == "" {
		return map[string]any{"ok": false, "error": "network_invalid", "detail": "未指定有效的 TCP 拥塞控制算法"}
	}
	targetAlg := sel
	targetQdisc := ""
	if sel == "default" {
		targetAlg = defAlg
		targetQdisc = defQdisc
	} else if sel == "bbr" {
		targetQdisc = "fq"
	}
	avail := strings.Fields(readTrim("/proc/sys/net/ipv4/tcp_available_congestion_control"))
	found := false
	for _, a := range avail {
		if a == targetAlg {
			found = true
			break
		}
	}
	if !found {
		return map[string]any{"ok": false, "error": "network_unsupported", "detail": "当前内核不支持该拥塞控制算法: " + targetAlg}
	}
	if targetQdisc != "" {
		_ = os.WriteFile("/proc/sys/net/core/default_qdisc", []byte(targetQdisc+"\n"), 0o644)
	}
	if err := os.WriteFile("/proc/sys/net/ipv4/tcp_congestion_control", []byte(targetAlg+"\n"), 0o644); err != nil {
		return map[string]any{"ok": false, "error": "network_apply_failed", "detail": "写入内核 TCP 拥塞控制参数失败: " + err.Error()}
	}
	_ = writeJSONAtomic(filepath.Join(b.stateDir(), "netperf.json"), map[string]any{
		"selection": sel,
		"algorithm": targetAlg,
	})
	return b.handleNetperfGet()
}

func detectClashMihomoPids() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, e := range entries {
		if !e.IsDir() || !reDigitsOnly.MatchString(e.Name()) {
			continue
		}
		comm := strings.ToLower(readTrim(filepath.Join("/proc", e.Name(), "comm")))
		if strings.Contains(comm, "clash") || strings.Contains(comm, "mihomo") || strings.Contains(comm, "sing-box") {
			if pid, err := strconv.Atoi(e.Name()); err == nil {
				pids = append(pids, pid)
			}
		}
	}
	sort.Ints(pids)
	return pids
}

func detectMetaModulePresent() bool {
	for _, p := range []string{
		"/data/adb/modules/Surfing",
		"/data/adb/modules/box_for_root",
		"/data/adb/box_bll",
		"/data/adb/box",
	} {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return true
		}
	}
	return len(detectClashMihomoPids()) > 0
}

// setProcessAffinity binds a process and all its threads (/proc/<pid>/task/*) to a CPU bitmask
// using Linux SYS_SCHED_SETAFFINITY directly (zero dependency on toybox taskset flag variants).
func setProcessAffinity(pid int, mask uint64) int {
	tids := []int{pid}
	if entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid)); err == nil {
		tids = tids[:0]
		for _, e := range entries {
			if tid, err := strconv.Atoi(e.Name()); err == nil && tid > 0 {
				tids = append(tids, tid)
			}
		}
	}
	var cpuSet [16]uint64 // 1024-bit cpu_set_t
	cpuSet[0] = mask
	applied := 0
	for _, tid := range tids {
		_, _, errno := syscall.RawSyscall(
			syscall.SYS_SCHED_SETAFFINITY,
			uintptr(tid),
			unsafe.Sizeof(cpuSet),
			uintptr(unsafe.Pointer(&cpuSet[0])),
		)
		if errno == 0 {
			applied++
		}
	}
	return applied
}

type cpuCluster struct {
	cpus    []int
	maxFreq int
}

type accelCoreMasks struct {
	allMask   uint64
	primeMask uint64
	rpsMask   uint64
	xpsMask   uint64
}

func parseCPUList(spec string) []int {
	var out []int
	seen := map[int]bool{}
	for _, tok := range strings.FieldsFunc(spec, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		if tok == "" {
			continue
		}
		if lo, hi, ok := strings.Cut(tok, "-"); ok {
			a, err1 := strconv.Atoi(lo)
			b, err2 := strconv.Atoi(hi)
			if err1 == nil && err2 == nil && a >= 0 && b >= a && b < 64 {
				for c := a; c <= b; c++ {
					if !seen[c] {
						seen[c] = true
						out = append(out, c)
					}
				}
			}
		} else if c, err := strconv.Atoi(tok); err == nil && c >= 0 && c < 64 {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
	}
	sort.Ints(out)
	return out
}

// computeAccelCoreMasks derives all-core, prime/big-core, RPS, and XPS CPU bitmasks
// from detected cpufreq clusters so Qualcomm 6+2 (SM8750), 1+5+2 (SM8650), 1+4+3 (SM8550),
// and arbitrary core counts all receive valid non-overlapping masks.
func computeAccelCoreMasks(clusters []cpuCluster) accelCoreMasks {
	def := accelCoreMasks{allMask: 0xff, primeMask: 0xc0, rpsMask: 0x3f, xpsMask: 0x10}
	if len(clusters) == 0 {
		return def
	}
	sorted := make([]cpuCluster, 0, len(clusters))
	var allMask uint64
	totalCPUs := 0
	for _, cl := range clusters {
		if len(cl.cpus) == 0 {
			continue
		}
		cp := make([]int, len(cl.cpus))
		copy(cp, cl.cpus)
		sort.Ints(cp)
		for _, c := range cp {
			if c >= 0 && c < 64 {
				bit := uint64(1) << uint(c)
				if (allMask & bit) == 0 {
					allMask |= bit
					totalCPUs++
				}
			}
		}
		sorted = append(sorted, cpuCluster{cpus: cp, maxFreq: cl.maxFreq})
	}
	if allMask == 0 {
		return def
	}
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].maxFreq != sorted[j].maxFreq {
			return sorted[i].maxFreq > sorted[j].maxFreq
		}
		return sorted[i].cpus[len(sorted[i].cpus)-1] > sorted[j].cpus[len(sorted[j].cpus)-1]
	})

	var primeMask uint64
	primeCount := 0
	for _, c := range sorted[0].cpus {
		primeMask |= uint64(1) << uint(c)
		primeCount++
	}
	if primeCount == 1 && totalCPUs >= 6 && len(sorted) >= 2 {
		next := sorted[1].cpus
		if len(next) > 0 {
			primeMask |= uint64(1) << uint(next[len(next)-1])
		}
	}
	if primeMask == 0 || primeMask == allMask {
		if totalCPUs >= 2 {
			primeMask = 0
			half := totalCPUs / 2
			idx := 0
			for c := 0; c < 64; c++ {
				if (allMask & (uint64(1) << uint(c))) != 0 {
					if idx >= half {
						primeMask |= uint64(1) << uint(c)
					}
					idx++
				}
			}
		} else {
			primeMask = allMask
		}
	}

	rpsMask := allMask &^ primeMask
	if rpsMask == 0 {
		rpsMask = allMask
	}
	var xpsMask uint64
	if (rpsMask & 0x10) != 0 {
		xpsMask = 0x10
	} else {
		for c := 63; c >= 1; c-- {
			if (rpsMask & (uint64(1) << uint(c))) != 0 {
				xpsMask = uint64(1) << uint(c)
				break
			}
		}
		if xpsMask == 0 {
			xpsMask = 1
		}
	}
	return accelCoreMasks{
		allMask:   allMask,
		primeMask: primeMask,
		rpsMask:   rpsMask,
		xpsMask:   xpsMask,
	}
}

func detectAccelCoreMasks() accelCoreMasks {
	policies := readCpuPolicies()
	clusters := make([]cpuCluster, 0, len(policies))
	for _, p := range policies {
		cpus := parseCPUList(jsonStr(p["cpus"]))
		maxF := jsonInt(p["hardware_max"], jsonInt(p["max"], 0))
		if len(cpus) > 0 {
			clusters = append(clusters, cpuCluster{cpus: cpus, maxFreq: maxF})
		}
	}
	return computeAccelCoreMasks(clusters)
}

func applyHostRpsXps(enable bool) int {
	masks := detectAccelCoreMasks()
	rpsVal := "0\n"
	xpsVal := "0\n"
	if enable {
		rpsVal = fmt.Sprintf("%x\n", masks.rpsMask)
		xpsVal = fmt.Sprintf("%x\n", masks.xpsMask)
	}
	applied := 0
	for _, pat := range []string{
		"/sys/class/net/rmnet_data*/queues/rx-*/rps_cpus",
		"/sys/class/net/wlan*/queues/rx-*/rps_cpus",
		"/sys/class/net/swlan*/queues/rx-*/rps_cpus",
		"/sys/class/net/ap*/queues/rx-*/rps_cpus",
	} {
		matches, _ := filepath.Glob(pat)
		for _, p := range matches {
			if err := os.WriteFile(p, []byte(rpsVal), 0o644); err == nil {
				applied++
			}
		}
	}
	for _, pat := range []string{
		"/sys/class/net/wlan*/queues/tx-*/xps_cpus",
		"/sys/class/net/swlan*/queues/tx-*/xps_cpus",
		"/sys/class/net/ap*/queues/tx-*/xps_cpus",
	} {
		matches, _ := filepath.Glob(pat)
		for _, p := range matches {
			if err := os.WriteFile(p, []byte(xpsVal), 0o644); err == nil {
				applied++
			}
		}
	}
	return applied
}

func readHostRpsXpsStatus() map[string]any {
	rpsTotal, rpsActive := 0, 0
	for _, pat := range []string{
		"/sys/class/net/rmnet_data*/queues/rx-*/rps_cpus",
		"/sys/class/net/wlan*/queues/rx-*/rps_cpus",
		"/sys/class/net/swlan*/queues/rx-*/rps_cpus",
		"/sys/class/net/ap*/queues/rx-*/rps_cpus",
	} {
		matches, _ := filepath.Glob(pat)
		for _, p := range matches {
			v := strings.TrimLeft(strings.TrimSpace(readTrim(p)), "0,")
			rpsTotal++
			if v != "" {
				rpsActive++
			}
		}
	}
	xpsTotal, xpsActive := 0, 0
	for _, pat := range []string{
		"/sys/class/net/wlan*/queues/tx-*/xps_cpus",
		"/sys/class/net/swlan*/queues/tx-*/xps_cpus",
		"/sys/class/net/ap*/queues/tx-*/xps_cpus",
	} {
		matches, _ := filepath.Glob(pat)
		for _, p := range matches {
			v := strings.TrimLeft(strings.TrimSpace(readTrim(p)), "0,")
			xpsTotal++
			if v != "" {
				xpsActive++
			}
		}
	}
	return map[string]any{
		"rps_total":  rpsTotal,
		"rps_active": rpsActive,
		"xps_total":  xpsTotal,
		"xps_active": xpsActive,
	}
}

func applyMihomoBigCore(enable bool) int {
	masks := detectAccelCoreMasks()
	mask := masks.allMask
	if enable {
		mask = masks.primeMask
	}
	total := 0
	for _, pid := range detectClashMihomoPids() {
		total += setProcessAffinity(pid, mask)
	}
	return total
}

func listAccelFlowDevices() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return []string{}
	}
	var out []string
	for _, ifc := range ifaces {
		n := ifc.Name
		if strings.HasPrefix(n, "rmnet_data") || strings.HasPrefix(n, "swlan") || strings.HasPrefix(n, "ap") || strings.HasPrefix(n, "wlan") {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func probeNftFlowtableSupport() (bool, string) {
	nftProbeMu.Lock()
	defer nftProbeMu.Unlock()
	if !nftProbeAt.IsZero() && time.Since(nftProbeAt) < 60*time.Second {
		return nftFlowSupported, nftBinPath
	}
	bin := ""
	for _, p := range []string{"/system/bin/nft", "/vendor/bin/nft", "/usr/sbin/nft"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			bin = p
			break
		}
	}
	nftBinPath = bin
	if bin == "" {
		nftFlowSupported = false
		nftProbeAt = time.Now()
		return false, ""
	}
	// Dry-run create/delete a temporary flowtable on lo via stdin (-f -) to verify kernel CONFIG_NF_FLOW_TABLE support.
	testTbl := "bixi_flow_probe"
	_, _, _ = runAndroidCmd(3*time.Second, bin, "delete", "table", "inet", testTbl)
	script := fmt.Sprintf("add table inet %s\nadd flowtable inet %s f { hook ingress priority 0; devices = { lo }; }\n", testTbl, testTbl)
	rc, _, _ := runAndroidCmdStdin(4*time.Second, script, bin, "-f", "-")
	_, _, _ = runAndroidCmd(3*time.Second, bin, "delete", "table", "inet", testTbl)
	nftFlowSupported = (rc == 0)
	nftProbeAt = time.Now()
	return nftFlowSupported, nftBinPath
}

func isAccelNftTablePresent() bool {
	supported, bin := probeNftFlowtableSupport()
	if !supported || bin == "" {
		return false
	}
	rc, _, _ := runAndroidCmd(3*time.Second, bin, "list", "table", "inet", accelNftTbl)
	return rc == 0
}

func applyNftFlowtable(enable bool) error {
	supported, bin := probeNftFlowtableSupport()
	if !supported || bin == "" {
		if !enable {
			return nil
		}
		return fmt.Errorf("当前 Android GKI 内核未启用 nftables flowtable，由高通 IPA / eBPF 硬件通道自动加速")
	}
	_, _, _ = runAndroidCmd(3*time.Second, bin, "delete", "table", "inet", accelNftTbl)
	if !enable {
		return nil
	}
	devs := listAccelFlowDevices()
	if len(devs) == 0 {
		return fmt.Errorf("未检测到可用于 flowtable 的网络接口")
	}
	script := fmt.Sprintf(
		"add table inet %s\n"+
			"add flowtable inet %s f { hook ingress priority 0; devices = { %s }; }\n"+
			"add chain inet %s forward { type filter hook forward priority 0; policy accept; }\n"+
			"add rule inet %s forward ip protocol { tcp, udp } flow add @f\n"+
			"add rule inet %s forward ip6 nexthdr { tcp, udp } flow add @f\n",
		accelNftTbl, accelNftTbl, strings.Join(devs, ", "), accelNftTbl, accelNftTbl, accelNftTbl,
	)
	rc, out, errStr := runAndroidCmdStdin(5*time.Second, script, bin, "-f", "-")
	if rc != 0 {
		return fmt.Errorf("启用 nft flowtable 失败: %s", lastLine(errStr+"\n"+out, "nft error"))
	}
	return nil
}

func (b *BridgeServer) hasActiveAccelFeatures() bool {
	saved := readJSONMap(filepath.Join(b.stateDir(), "accel.json"))
	if saved == nil {
		return false
	}
	if v, _ := saved["flow_offload"].(bool); v {
		return true
	}
	if v, _ := saved["irq_rps"].(bool); v {
		return true
	}
	if v, _ := saved["mihomo_bigcore"].(bool); v {
		return true
	}
	return false
}

func (b *BridgeServer) syncAccelRuntime() {
	sysMu.Lock()
	defer sysMu.Unlock()
	saved := readJSONMap(filepath.Join(b.stateDir(), "accel.json"))
	if saved == nil {
		return
	}
	if v, ok := saved["irq_rps"].(bool); ok && v {
		applyHostRpsXps(true)
	}
	if v, ok := saved["mihomo_bigcore"].(bool); ok && v {
		applyMihomoBigCore(true)
	}
	if flowWant, ok := saved["flow_offload"].(bool); ok && flowWant {
		supported, _ := probeNftFlowtableSupport()
		if supported {
			mihomoActive := len(detectClashMihomoPids()) > 0
			tablePresent := isAccelNftTablePresent()
			if mihomoActive && tablePresent {
				_ = applyNftFlowtable(false)
			} else if !mihomoActive && !tablePresent {
				_ = applyNftFlowtable(true)
			}
		}
	}
}

func (b *BridgeServer) handleAccelGet() map[string]any {
	saved := readJSONMap(filepath.Join(b.stateDir(), "accel.json"))
	en, flowWant, irqRps, bigCore := false, false, false, false
	if saved != nil {
		en, _ = saved["enabled"].(bool)
		flowWant, _ = saved["flow_offload"].(bool)
		irqRps, _ = saved["irq_rps"].(bool)
		bigCore, _ = saved["mihomo_bigcore"].(bool)
	}
	flowSupported, _ := probeNftFlowtableSupport()
	if !flowSupported {
		flowWant = false
	}
	if flowWant || irqRps || bigCore {
		en = true
	}
	mihomoPids := detectClashMihomoPids()
	if mihomoPids == nil {
		mihomoPids = []int{}
	}
	mihomo := len(mihomoPids) > 0
	flowPaused := flowSupported && flowWant && mihomo
	tablePresent := isAccelNftTablePresent()
	flowActive := flowSupported && flowWant && !mihomo && tablePresent
	devs := listAccelFlowDevices()
	masks := detectAccelCoreMasks()

	return map[string]any{
		"ok":                      true,
		"supported":               true,
		"enabled":                 en,
		"flow_offload_supported":  flowSupported,
		"flow_offload":            flowWant,
		"irq_rps":                 irqRps,
		"mihomo_bigcore":          bigCore,
		"flow_active":             flowActive,
		"flow_table_present":      tablePresent,
		"flow_paused_for_mihomo":  flowPaused,
		"mihomo_active":           mihomo,
		"mihomo_pids":             mihomoPids,
		"mihomo_affinity_applied": bigCore && mihomo,
		"meta_present":            detectMetaModulePresent(),
		"flow_devices":            devs,
		"irq_rps_status":          readHostRpsXpsStatus(),
		"irq_masks": map[string]string{
			"rps":          fmt.Sprintf("0x%x", masks.rpsMask),
			"xps_wlan":     fmt.Sprintf("0x%x", masks.xpsMask),
			"mihomo_prime": fmt.Sprintf("0x%x", masks.primeMask),
		},
	}
}

func (b *BridgeServer) handleAccelSet(req map[string]any) map[string]any {
	sysMu.Lock()
	saved := readJSONMap(filepath.Join(b.stateDir(), "accel.json"))
	if saved == nil {
		saved = map[string]any{"enabled": false, "flow_offload": false, "irq_rps": false, "mihomo_bigcore": false}
	}
	prevFlow, _ := saved["flow_offload"].(bool)
	prevIrq, _ := saved["irq_rps"].(bool)
	prevBig, _ := saved["mihomo_bigcore"].(bool)

	_, hasFlow := req["flow_offload"]
	_, hasIrq := req["irq_rps"]
	_, hasBig := req["mihomo_bigcore"]
	enVal, hasEn := parseBoolArg(req["enabled"])
	if hasEn && !hasFlow && !hasIrq && !hasBig {
		if !enVal {
			saved["flow_offload"] = false
			saved["irq_rps"] = false
			saved["mihomo_bigcore"] = false
		} else if !prevFlow && !prevIrq && !prevBig {
			saved["irq_rps"] = true
			if sup, _ := probeNftFlowtableSupport(); sup {
				saved["flow_offload"] = true
			}
		}
	}
	for _, k := range []string{"flow_offload", "irq_rps", "mihomo_bigcore"} {
		if v, ok := parseBoolArg(req[k]); ok {
			saved[k] = v
		}
	}
	flowWant, _ := saved["flow_offload"].(bool)
	irqRps, _ := saved["irq_rps"].(bool)
	bigCore, _ := saved["mihomo_bigcore"].(bool)

	flowSupported, _ := probeNftFlowtableSupport()
	if flowWant && !flowSupported {
		saved["flow_offload"] = false
		flowWant = false
		if hasFlow {
			sysMu.Unlock()
			return map[string]any{
				"ok":    false,
				"error": "当前内核不支持 nftables flowtable，宿主机已由高通 IPA / eBPF 硬件通道接管",
			}
		}
	}

	saved["enabled"] = flowWant || irqRps || bigCore
	if hasFlow || flowWant != prevFlow || hasEn {
		mihomoActive := len(detectClashMihomoPids()) > 0
		if flowSupported {
			if err := applyNftFlowtable(flowWant && !mihomoActive); err != nil && flowWant && !mihomoActive {
				sysMu.Unlock()
				return map[string]any{"ok": false, "error": err.Error()}
			}
		}
	}
	rpsApplied := 0
	if hasIrq || irqRps != prevIrq || hasEn {
		rpsApplied = applyHostRpsXps(irqRps)
	}
	bigThreads := 0
	if hasBig || bigCore != prevBig || hasEn {
		bigThreads = applyMihomoBigCore(bigCore)
	}
	_ = writeJSONAtomic(filepath.Join(b.stateDir(), "accel.json"), saved)
	sysMu.Unlock()
	res := b.handleAccelGet()
	res["rps_applied"] = rpsApplied
	res["mihomo_threads_bound"] = bigThreads
	return res
}

// ---------- CPU Frequency Policies, Thermal Zones & Core Hotplug ----------

func readCpuPolicies() []map[string]any {
	root := filepath.Join(cpuSysDir, "cpufreq")
	entries, err := os.ReadDir(root)
	if err != nil {
		return []map[string]any{}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	rePol := rePolicyName
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || !rePol.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		govs := strings.Fields(readTrim(filepath.Join(dir, "scaling_available_governors")))
		if govs == nil {
			govs = []string{}
		}
		gov := readTrim(filepath.Join(dir, "scaling_governor"))
		cpus := readTrim(filepath.Join(dir, "related_cpus"))
		if cpus == "" {
			cpus = readTrim(filepath.Join(dir, "affected_cpus"))
		}
		mn, okMn := readIntOpt(filepath.Join(dir, "scaling_min_freq"))
		mx, okMx := readIntOpt(filepath.Join(dir, "scaling_max_freq"))
		hmn, okHmn := readIntOpt(filepath.Join(dir, "cpuinfo_min_freq"))
		hmx, okHmx := readIntOpt(filepath.Join(dir, "cpuinfo_max_freq"))
		cur, okCur := readIntOpt(filepath.Join(dir, "scaling_cur_freq"))
		freqs := []int{}
		for _, tok := range strings.Fields(readTrim(filepath.Join(dir, "scaling_available_frequencies"))) {
			if f, err := strconv.Atoi(tok); err == nil {
				freqs = append(freqs, f)
			}
		}
		writable := len(govs) > 0 && okMn && okMx && okHmn && okHmx
		pol := map[string]any{
			"id":           e.Name(),
			"cpus":         cpus,
			"driver":       readTrim(filepath.Join(dir, "scaling_driver")),
			"governors":    govs,
			"governor":     gov,
			"min":          mn,
			"max":          mx,
			"hardware_min": hmn,
			"hardware_max": hmx,
			"frequencies":  freqs,
			"writable":     writable,
		}
		if okCur {
			pol["current"] = cur
		} else {
			pol["current"] = nil
		}
		out = append(out, pol)
	}
	return out
}

func readThermalZones() []map[string]any {
	entries, err := os.ReadDir("/sys/class/thermal")
	if err != nil {
		return []map[string]any{}
	}
	reZone := reThermalZone
	type zoneItem struct {
		num  int
		id   string
		typ  string
		temp int
	}
	var items []zoneItem
	for _, e := range entries {
		m := reZone.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		dir := filepath.Join("/sys/class/thermal", e.Name())
		typ := readTrim(filepath.Join(dir, "type"))
		if typ == "" {
			continue
		}
		t, ok := readIntOpt(filepath.Join(dir, "temp"))
		if !ok || t <= 0 || t > 130000 {
			continue
		}
		// Normalize °C vs m°C
		tempMc := t
		if t < 150 {
			tempMc = t * 1000
		}
		if tempMc < 5000 || tempMc > 125000 {
			continue
		}
		low := strings.ToLower(typ)
		keep := strings.Contains(low, "cpu") || strings.Contains(low, "soc") ||
			strings.Contains(low, "gpu") || strings.Contains(low, "skin") ||
			strings.Contains(low, "battery") || strings.Contains(low, "modem") ||
			strings.Contains(low, "wlan") || strings.Contains(low, "wifi") ||
			strings.Contains(low, "pmic") || strings.Contains(low, "ddr") ||
			strings.Contains(low, "ufs") || strings.Contains(low, "shell")
		if !keep {
			continue
		}
		num, _ := strconv.Atoi(m[1])
		items = append(items, zoneItem{num: num, id: e.Name(), typ: typ, temp: tempMc})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].num < items[j].num })
	if len(items) > 24 {
		items = items[:24]
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{
			"id":       it.id,
			"name":     it.typ,
			"type":     it.typ,
			"temp":     it.temp,
			"temp_c":   float64(it.temp) / 1000.0,
			"writable": false,
			"trips":    []any{},
			"cooling":  []any{},
		})
	}
	return out
}

func (b *BridgeServer) captureCpuBaseline() {
	cpuBaselineOnce.Do(func() {
		basePath := filepath.Join(b.stateDir(), "cpu-baseline.json")
		if readJSONMap(basePath) != nil {
			return
		}
		policies := readCpuPolicies()
		if len(policies) == 0 {
			return
		}
		changes := make([]map[string]any, 0, len(policies))
		for _, p := range policies {
			changes = append(changes, map[string]any{
				"id":       p["id"],
				"governor": p["governor"],
				"min":      p["min"],
				"max":      p["max"],
			})
		}
		_ = writeJSONAtomic(basePath, map[string]any{"changes": changes})
	})
}

func (b *BridgeServer) handleCpuGet() map[string]any {
	b.captureCpuBaseline()
	saved := readJSONMap(filepath.Join(b.stateDir(), "cpu.json"))
	persist := saved != nil && saved["changes"] != nil
	return map[string]any{
		"ok":              1,
		"policies":        readCpuPolicies(),
		"zones":           readThermalZones(),
		"persist":         persist,
		"thermal_persist": false,
	}
}

func applyCpuChanges(changes []any) error {
	policies := readCpuPolicies()
	byID := map[string]map[string]any{}
	for _, p := range policies {
		byID[jsonStr(p["id"])] = p
	}
	for _, raw := range changes {
		c, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("CPU 配置无效")
		}
		pid := jsonStr(c["id"])
		pol, exists := byID[pid]
		if !exists {
			return fmt.Errorf("未知策略 %s", pid)
		}
		gov := jsonStr(c["governor"])
		mn := jsonInt(c["min"], -1)
		mx := jsonInt(c["max"], -1)
		if mn < 0 {
			mn = jsonInt(pol["min"], jsonInt(pol["hardware_min"], 0))
		}
		if mx < 0 {
			mx = jsonInt(pol["max"], jsonInt(pol["hardware_max"], 0))
		}
		hmn := jsonInt(pol["hardware_min"], 0)
		hmx := jsonInt(pol["hardware_max"], 0)
		if mn < hmn || mx > hmx || mn > mx {
			return fmt.Errorf("策略 %s 频率范围超限 (%d..%d)", pid, mn, mx)
		}
		dir := filepath.Join(cpuSysDir, "cpufreq", pid)
		curMax, _ := readIntOpt(filepath.Join(dir, "scaling_max_freq"))
		var firstPath, secondPath string
		var firstVal, secondVal int
		if mn > curMax {
			firstPath, firstVal = filepath.Join(dir, "scaling_max_freq"), mx
			secondPath, secondVal = filepath.Join(dir, "scaling_min_freq"), mn
		} else {
			firstPath, firstVal = filepath.Join(dir, "scaling_min_freq"), mn
			secondPath, secondVal = filepath.Join(dir, "scaling_max_freq"), mx
		}
		if err := os.WriteFile(firstPath, []byte(strconv.Itoa(firstVal)+"\n"), 0o644); err != nil {
			return fmt.Errorf("写入 %s 失败: %w", filepath.Base(firstPath), err)
		}
		if err := os.WriteFile(secondPath, []byte(strconv.Itoa(secondVal)+"\n"), 0o644); err != nil {
			return fmt.Errorf("写入 %s 失败: %w", filepath.Base(secondPath), err)
		}
		if gov != "" {
			if err := os.WriteFile(filepath.Join(dir, "scaling_governor"), []byte(gov+"\n"), 0o644); err != nil {
				return fmt.Errorf("写入调速器 %s 失败: %w", gov, err)
			}
		}
	}
	return nil
}

func (b *BridgeServer) handleCpuApply(payload any) map[string]any {
	b.captureCpuBaseline()
	m, ok := payload.(map[string]any)
	if !ok {
		return map[string]any{"ok": 0, "error": "CPU 配置无效"}
	}
	resetReq, _ := parseBoolArg(m["reset"])
	if freq, ok := m["frequency"].(map[string]any); ok {
		if r, has := parseBoolArg(freq["reset"]); has && r {
			resetReq = true
		}
	}

	var changes []any
	if resetReq {
		if base := readJSONMap(filepath.Join(b.stateDir(), "cpu-baseline.json")); base != nil {
			changes, _ = base["changes"].([]any)
		}
		if len(changes) == 0 {
			for _, p := range readCpuPolicies() {
				changes = append(changes, map[string]any{
					"id":       p["id"],
					"governor": p["governor"],
					"min":      p["hardware_min"],
					"max":      p["hardware_max"],
				})
			}
		}
	} else {
		if freq, ok := m["frequency"].(map[string]any); ok {
			changes, _ = freq["changes"].([]any)
		}
		if len(changes) == 0 {
			changes, _ = m["changes"].([]any)
		}
	}
	if len(changes) == 0 {
		return map[string]any{"ok": 0, "error": "CPU 配置为空"}
	}
	sysMu.Lock()
	defer sysMu.Unlock()
	if err := applyCpuChanges(changes); err != nil {
		return map[string]any{"ok": 0, "error": err.Error()}
	}
	persist, hasPersist := parseBoolArg(m["persist"])
	if !hasPersist {
		persist, hasPersist = parseBoolArg(m["persistent"])
	}
	if resetReq {
		_ = os.Remove(filepath.Join(b.stateDir(), "cpu.json"))
	} else if persist {
		_ = writeJSONAtomic(filepath.Join(b.stateDir(), "cpu.json"), map[string]any{"changes": changes})
	} else if hasPersist {
		_ = os.Remove(filepath.Join(b.stateDir(), "cpu.json"))
	}
	return b.handleCpuGet()
}

func (b *BridgeServer) handleCpuForget() map[string]any {
	_ = os.Remove(filepath.Join(b.stateDir(), "cpu.json"))
	return b.handleCpuGet()
}

func readCpuCores() []map[string]any {
	entries, err := os.ReadDir(cpuSysDir)
	if err != nil {
		return []map[string]any{}
	}
	reCpu := reCpuDir
	type coreItem struct {
		id       int
		online   bool
		writable bool
	}
	var list []coreItem
	for _, e := range entries {
		m := reCpu.FindStringSubmatch(e.Name())
		if m == nil || !e.IsDir() {
			continue
		}
		cid, _ := strconv.Atoi(m[1])
		onlinePath := filepath.Join(cpuSysDir, e.Name(), "online")
		val := readTrim(onlinePath)
		valid := (val == "0" || val == "1")
		on := true
		if valid {
			on = (val == "1")
		}
		writable := cid != 0 && valid
		list = append(list, coreItem{id: cid, online: on, writable: writable})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].id < list[j].id })
	out := make([]map[string]any, 0, len(list))
	for _, c := range list {
		out = append(out, map[string]any{"id": c.id, "online": c.online, "writable": c.writable})
	}
	return out
}

func applyCpuCoreList(rawCores []any) error {
	// Online first, then offline (protect cpu0 unconditionally)
	for _, wantOnline := range []bool{true, false} {
		for _, item := range rawCores {
			cm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			cid := jsonInt(cm["id"], -1)
			on, hasOnline := parseBoolArg(cm["online"])
			if !hasOnline || cid <= 0 || on != wantOnline {
				continue
			}
			val := "0\n"
			if on {
				val = "1\n"
			}
			p := filepath.Join(cpuSysDir, fmt.Sprintf("cpu%d", cid), "online")
			if err := os.WriteFile(p, []byte(val), 0o644); err != nil {
				return fmt.Errorf("设置 cpu%d 在线状态失败: %w", cid, err)
			}
		}
	}
	return nil
}

func (b *BridgeServer) handleCpuCoresGet() map[string]any {
	_, err := os.Stat(filepath.Join(b.stateDir(), "cpu-cores.json"))
	return map[string]any{
		"ok":         1,
		"cores":      readCpuCores(),
		"persistent": err == nil,
		"persist":    err == nil,
		"boot_error": "",
	}
}

func (b *BridgeServer) handleCpuCoresApply(payload any) map[string]any {
	m, ok := payload.(map[string]any)
	if !ok {
		return map[string]any{"ok": 0, "error": "cpu_cores_invalid"}
	}
	resetReq, _ := parseBoolArg(m["reset"])
	var rawCores []any
	if resetReq {
		for _, c := range readCpuCores() {
			if w, _ := c["writable"].(bool); w {
				rawCores = append(rawCores, map[string]any{"id": c["id"], "online": true})
			}
		}
	} else {
		rawCores, _ = m["cores"].([]any)
	}
	if len(rawCores) == 0 {
		return map[string]any{"ok": 0, "error": "cpu_cores_invalid"}
	}
	sysMu.Lock()
	defer sysMu.Unlock()
	if err := applyCpuCoreList(rawCores); err != nil {
		return map[string]any{"ok": 0, "error": err.Error()}
	}
	persist, hasPersist := parseBoolArg(m["persistent"])
	if !hasPersist {
		persist, _ = parseBoolArg(m["persist"])
	}
	if resetReq || !persist {
		_ = os.Remove(filepath.Join(b.stateDir(), "cpu-cores.json"))
	} else {
		_ = writeJSONAtomic(filepath.Join(b.stateDir(), "cpu-cores.json"), map[string]any{"cores": rawCores})
	}
	return b.handleCpuCoresGet()
}

// ---------- NFC & USB Role ----------

func (b *BridgeServer) handleNfcGet() map[string]any {
	rc, out, _ := runAndroidCmd(3*time.Second, "/system/bin/dumpsys", "nfc")
	if rc != 0 {
		return map[string]any{"ok": true, "supported": 0}
	}
	m := reNfcState.FindStringSubmatch(out)
	if m == nil {
		return map[string]any{"ok": true, "supported": 0}
	}
	st := strings.ToLower(m[1])
	en := st == "on" || st == "turning_on" || st == "state_on" || st == "state_turning_on"
	return map[string]any{"ok": true, "supported": 1, "device": "android-nfc", "enabled": en}
}

func (b *BridgeServer) handleNfcSet(on bool) map[string]any {
	arg := "disable"
	if on {
		arg = "enable"
	}
	rc, out, errStr := runAndroidCmd(6*time.Second, "/system/bin/svc", "nfc", arg)
	if rc != 0 {
		return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out, "nfc_apply_failed")}
	}
	time.Sleep(350 * time.Millisecond)
	cur := b.handleNfcGet()
	if jsonInt(cur["supported"], 0) == 1 {
		return cur
	}
	return map[string]any{"ok": true, "supported": 1, "enabled": on}
}

func findUsbRolePath() string {
	for _, p := range []string{usbRolePath, usbRoleAlt} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if matches, err := filepath.Glob("/sys/class/usb_role/*/role"); err == nil && len(matches) > 0 {
		sort.Strings(matches)
		return matches[0]
	}
	return usbRolePath
}

func (b *BridgeServer) handleUsbRoleSet(raw any) map[string]any {
	role := strings.ToLower(strings.TrimSpace(jsonStr(raw)))
	if role != "host" && role != "device" {
		return map[string]any{"ok": false, "error": "USB 角色须为 host 或 device"}
	}
	target := findUsbRolePath()
	if err := os.WriteFile(target, []byte(role+"\n"), 0o644); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	return map[string]any{"ok": true, "role": role, "path": target}
}

func (b *BridgeServer) replayPersistedHostState() {
	// Capture clean boot baselines before applying persisted overrides
	b.captureCpuBaseline()
	_, _ = b.ensureNetperfBaseline()

	// Replay TTL
	if saved := readJSONMap(b.ttlStatePath()); saved != nil && saved["enabled"] == true {
		if v := jsonInt(saved["value"], 0); v >= 1 && v <= 255 {
			prevOffload, _ := saved["prev_tether_offload"].(string)
			_ = applyTTLIptables(&v, prevOffload)
		}
	}
	// Replay TCP congestion control
	if saved := readJSONMap(filepath.Join(b.stateDir(), "netperf.json")); saved != nil {
		if sel := nonEmpty(jsonStr(saved["selection"]), jsonStr(saved["algorithm"])); sel != "" {
			_ = b.handleNetperfSet(sel)
		}
	}
	// Replay CPU core hotplug first, then CPU freq policy
	if saved := readJSONMap(filepath.Join(b.stateDir(), "cpu-cores.json")); saved != nil {
		if rawCores, ok := saved["cores"].([]any); ok && len(rawCores) > 0 {
			_ = applyCpuCoreList(rawCores)
		}
	}
	if saved := readJSONMap(filepath.Join(b.stateDir(), "cpu.json")); saved != nil {
		if changes, ok := saved["changes"].([]any); ok && len(changes) > 0 {
			_ = applyCpuChanges(changes)
		}
	}
	// Replay RPS/XPS, mihomo big-core affinity & nft flowtable
	b.syncAccelRuntime()
	// Replay saved band/mode/EN-DC locks when auto_apply is enabled
	go b.replayBandLocks()
}
