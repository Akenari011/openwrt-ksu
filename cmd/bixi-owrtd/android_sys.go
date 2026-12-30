package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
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
	smsDBPath     = "/data/data/com.android.providers.telephony/databases/mmssms.db"
	smsPageSize   = 10
	cpuSysDir     = "/sys/devices/system/cpu"
	usbRolePath   = "/sys/class/usb_role/a600000.dwc3-role-switch/role"
	usbRoleAlt    = "/sys/class/usb_role/a600000.ssusb-role-switch/role"
	iptablesBin   = "/system/bin/iptables"
	ip6tablesBin  = "/system/bin/ip6tables"
	ttlChainName  = "BIXI_OWRT_TTL"
)

var (
	sysMu            sync.Mutex
	hsCacheMu        sync.Mutex
	hsCache          hotspotRuntime
	hsCacheAt        time.Time
	hsCacheTTL       = 3 * time.Second
	idleLastActiveAt = time.Now()
	reMacAddr        = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)
	reStationHead    = regexp.MustCompile(`^Station\s+([0-9a-fA-F:]{17})\s+\(on\s+([^)]+)\)`)
	reIpNeigh        = regexp.MustCompile(`^([0-9.]+)\s+dev\s+(\S+)\s+lladdr\s+([0-9a-fA-F:]{17})\s+(\S+)`)
	reDigitsOnly     = regexp.MustCompile(`^[0-9]+$`)
)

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

// ---------- Hotspot (Android SoftAP + iw + ip neigh) ----------

type hotspotRuntime struct {
	Active   bool
	Iface    string
	IP       string
	SSID     string
	Band     string // bg, a, 6ghz
	Standard string // 5, 6, 7
	Channel  string
	Freq     int
	Width    string
	Security string
	Hidden   bool
	Country  string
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
	// Reject multicast/broadcast MACs (LSB of first octet == 1)
	return (b0 & 1) == 0
}

// detectHotspotRuntime inspects `iw dev`, `ip addr`, and `dumpsys wifi` to find active Android SoftAP.
func detectHotspotRuntime() hotspotRuntime {
	hsCacheMu.Lock()
	if !hsCacheAt.IsZero() && time.Since(hsCacheAt) < hsCacheTTL {
		rt := hsCache
		hsCacheMu.Unlock()
		return rt
	}
	hsCacheMu.Unlock()

	rt := hotspotRuntime{Security: "wpa2"}
	nonAPIfaces := map[string]bool{}

	// 1. Scan `iw dev` for any interface strictly in `type AP` (excluding P2P-GO / managed STA).
	rc, iwOut, _ := runAndroidCmd(3*time.Second, "/system/bin/iw", "dev")
	if rc == 0 {
		var curIf, curType, curSSID, curCh, curWidth string
		var curFreq int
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
					rt.Standard = "6"
				default:
					rt.Band = "bg"
					rt.Standard = "6"
				}
			}
			if curWidth != "" {
				rt.Width = curWidth
			}
		}
		reCh := regexp.MustCompile(`channel\s+(\d+)\s+\((\d+)\s+MHz\)(?:,\s+width:\s+(\d+)\s+MHz)?`)
		for _, ln := range strings.Split(iwOut, "\n") {
			t := strings.TrimSpace(ln)
			if strings.HasPrefix(t, "Interface ") {
				flush()
				curIf = strings.TrimSpace(strings.TrimPrefix(t, "Interface "))
				curType, curSSID, curCh, curWidth = "", "", "", ""
				curFreq = 0
			} else if strings.HasPrefix(t, "type ") {
				curType = strings.TrimSpace(strings.TrimPrefix(t, "type "))
			} else if strings.HasPrefix(t, "ssid ") {
				curSSID = strings.TrimSpace(strings.TrimPrefix(t, "ssid "))
			} else if m := reCh.FindStringSubmatch(t); m != nil {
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
		reCC := regexp.MustCompile(`\b([A-Z]{2})\b`)
		if m := reCC.FindStringSubmatch(ccOut); m != nil && m[1] != "00" {
			rt.Country = m[1]
		}
	}

	// 4. Parse SSID / security from dumpsys wifi only when hotspot is active and SSID missing
	if rt.Active && rt.SSID == "" {
		rc, wOut, _ := runAndroidCmd(3*time.Second, "/system/bin/dumpsys", "wifi")
		if rc == 0 {
			reSsid := regexp.MustCompile(`SoftApConfiguration:[^\n]*SSID:\s*"([^"]+)"`)
			if m := reSsid.FindStringSubmatch(wOut); m != nil {
				rt.SSID = m[1]
			}
			reSec := regexp.MustCompile(`SoftApConfiguration:[^\n]*SecurityType:\s*(\d+)`)
			if m := reSec.FindStringSubmatch(wOut); m != nil {
				switch m[1] {
				case "0":
					rt.Security = "none"
				case "1":
					rt.Security = "wpa2"
				case "2":
					rt.Security = "wpa2-wpa3"
				case "3":
					rt.Security = "wpa3"
				}
			}
		}
	}

	hsCacheMu.Lock()
	hsCache = rt
	hsCacheAt = time.Now()
	hsCacheMu.Unlock()
	return rt
}

func ifacePrivateIPv4(name string) string {
	ifc, err := net.InterfaceByName(name)
	if err != nil || (ifc.Flags&net.FlagUp) == 0 {
		return ""
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return ""
	}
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
			return ip4.String()
		}
	}
	return ""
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

	// 1. Read ARP / neighbor table for MAC -> IP enrichment (separate REACHABLE vs all non-failed).
	ipByMac := map[string]string{}
	reachableByMac := map[string]string{}
	rc, nOut, _ := runAndroidCmd(2*time.Second, "/system/bin/ip", "-4", "neigh", "show", "dev", iface)
	if rc == 0 {
		for _, ln := range strings.Split(nOut, "\n") {
			if m := reIpNeigh.FindStringSubmatch(strings.TrimSpace(ln)); m != nil {
				ip := m[1]
				mac := strings.ToLower(m[3])
				state := strings.ToUpper(m[4])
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

	// 2. Read `iw dev <iface> station dump` as the authoritative list of currently associated clients.
	stations := []map[string]any{}
	leases := []map[string]any{}
	seen := map[string]bool{}
	sRc, sOut, _ := runAndroidCmd(3*time.Second, "/system/bin/iw", "dev", iface, "station", "dump")
	if sRc == 0 {
		var cur map[string]any
		flush := func() {
			if cur == nil {
				return
			}
			mac, _ := cur["mac"].(string)
			if isUnicastPeerMac(mac) && mac != selfMac && !seen[mac] {
				seen[mac] = true
				if ip, ok := ipByMac[mac]; ok {
					cur["ip"] = ip
				}
				stations = append(stations, cur)
				leases = append(leases, map[string]any{
					"expires": time.Now().Unix() + 3600,
					"mac":     mac,
					"ip":      nonEmpty(jsonStr(cur["ip"]), "0.0.0.0"),
					"host":    nil,
				})
			}
		}
		for _, ln := range strings.Split(sOut, "\n") {
			t := strings.TrimSpace(ln)
			if m := reStationHead.FindStringSubmatch(t); m != nil {
				flush()
				cur = map[string]any{
					"mac":  strings.ToLower(m[1]),
					"ip":   nil,
					"host": nil,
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
			case "rx bitrate":
				fields := strings.Fields(v)
				if len(fields) >= 2 {
					cur["rx"] = fields[0] + " " + fields[1]
				}
			case "connected time":
				fields := strings.Fields(v)
				if len(fields) > 0 {
					if sec, err := strconv.Atoi(fields[0]); err == nil {
						cur["conn"] = fmt.Sprintf("%d min", sec/60)
					}
				}
			case "rx bytes":
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					cur["rx_bytes"] = n
				}
			case "tx bytes":
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					cur["tx_bytes"] = n
				}
			}
		}
		flush()
		// When `iw station dump` succeeds, do NOT append disconnected STALE ARP entries.
		return stations, leases
	}

	// Fallback only when `iw station dump` is unavailable: strictly include REACHABLE/DELAY neighbors.
	for mac, ip := range reachableByMac {
		if seen[mac] {
			continue
		}
		seen[mac] = true
		stations = append(stations, map[string]any{"mac": mac, "ip": ip, "host": nil})
		leases = append(leases, map[string]any{
			"expires": time.Now().Unix() + 3600,
			"mac":     mac,
			"ip":      ip,
			"host":    nil,
		})
	}
	return stations, leases
}

// syncHotspotFiles updates /run/bixi-hotspot/{status.json,dnsmasq.leases} so dash.uc reads live Android hotspot.
func (b *BridgeServer) syncHotspotFiles() hotspotRuntime {
	rt := detectHotspotRuntime()
	_, leases := parseAndroidHotspotClients(rt.Iface)
	hsDir := filepath.Join(b.baseDir, "run", "hotspot")
	_ = os.MkdirAll(hsDir, 0o755)

	statusObj := map[string]any{
		"active":   rt.Active,
		"iface":    emptyToNil(rt.Iface),
		"ip":       emptyToNil(rt.IP),
		"band":     emptyToNil(rt.Band),
		"standard": emptyToNil(rt.Standard),
		"ssid":     emptyToNil(rt.SSID),
		"security": rt.Security,
		"hidden":   rt.Hidden,
		"channel":  emptyToNil(rt.Channel),
		"country":  emptyToNil(rt.Country),
		"width":    emptyToNil(rt.Width),
	}
	_ = writeJSONAtomic(filepath.Join(hsDir, "status.json"), statusObj)

	var lb strings.Builder
	for _, l := range leases {
		exp := jsonInt64(l["expires"], time.Now().Unix()+3600)
		mac := jsonStr(l["mac"])
		ip := jsonStr(l["ip"])
		host := nonEmpty(jsonStr(l["host"]), "*")
		fmt.Fprintf(&lb, "%d %s %s %s *\n", exp, mac, ip, host)
	}
	tmpLease := filepath.Join(hsDir, "dnsmasq.leases.tmp")
	if err := os.WriteFile(tmpLease, []byte(lb.String()), 0o644); err == nil {
		_ = os.Rename(tmpLease, filepath.Join(hsDir, "dnsmasq.leases"))
	}
	return rt
}

func (b *BridgeServer) handleHotspotStatus() map[string]any {
	rt := b.syncHotspotFiles()
	stations, leases := parseAndroidHotspotClients(rt.Iface)
	return map[string]any{
		"ok":            true,
		"active":        rt.Active,
		"iface":         emptyToNil(rt.Iface),
		"ip":            emptyToNil(rt.IP),
		"band":          emptyToNil(rt.Band),
		"standard":      emptyToNil(rt.Standard),
		"ssid":          emptyToNil(rt.SSID),
		"security":      rt.Security,
		"hidden":        rt.Hidden,
		"channel":       emptyToNil(rt.Channel),
		"country":       emptyToNil(rt.Country),
		"freq":          rt.Freq,
		"width":         emptyToNil(rt.Width),
		"clients_count": len(stations),
		"leases":        leases,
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
	saved := readJSONMap(filepath.Join(b.stateDir(), "hotspot.json"))
	ssid := rt.SSID
	if ssid == "" && saved != nil {
		ssid = jsonStr(saved["ssid"])
	}
	band := rt.Band
	if band == "" {
		band = "a"
	}
	return map[string]any{
		"ok":        true,
		"active":    rt.Active,
		"ssid":      ssid,
		"band":      band,
		"standard":  nonEmpty(rt.Standard, "6"),
		"security":  nonEmpty(rt.Security, "wpa2"),
		"hidden":    rt.Hidden,
		"channel":   nonEmpty(rt.Channel, "auto"),
		"country":   nonEmpty(rt.Country, "CN"),
		"txpower":   "auto",
		"has_psk":   true,
		"ap_ip":     emptyToNil(rt.IP),
		"listen_lan": loadRuntimeConfig(b.baseDir).ListenLAN,
	}
}

func (b *BridgeServer) handleHotspotSet(on bool) map[string]any {
	if on {
		// Try `cmd wifi start-softap` with saved/default args or `cmd tethering`
		rc, out, errStr := runAndroidCmd(12*time.Second, "/system/bin/cmd", "connectivity", "tethering", "wifi", "start")
		if rc != 0 {
			// Fallback to cmd wifi start-softap if SSID saved
			saved := readJSONMap(filepath.Join(b.stateDir(), "hotspot.json"))
			ssid := nonEmpty(jsonStr(saved["ssid"]), "Xiaomi-MIX-Flip2")
			psk := jsonStr(saved["passphrase"])
			if len(psk) >= 8 {
				rc, out, errStr = runAndroidCmd(12*time.Second, "/system/bin/cmd", "wifi", "start-softap", ssid, "wpa2", psk, "-b", "5")
			}
		}
		if rc != 0 {
			return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out, "请在 HyperOS 状态栏快捷开关中开启个人热点")}
		}
	} else {
		rc, out, errStr := runAndroidCmd(10*time.Second, "/system/bin/cmd", "wifi", "stop-softap")
		if rc != 0 {
			rc, out, errStr = runAndroidCmd(10*time.Second, "/system/bin/cmd", "connectivity", "tethering", "wifi", "stop")
		}
		if rc != 0 {
			return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out, "关闭热点失败")}
		}
	}
	invalidateHotspotCache()
	b.syncHotspotFiles()
	return map[string]any{"ok": true, "active": on}
}

func (b *BridgeServer) handleHotspotConfigSet(raw any) map[string]any {
	m, ok := raw.(map[string]any)
	if !ok {
		return map[string]any{"ok": false, "error": "配置参数无效"}
	}
	// Persist locally (and apply country code if provided)
	saved := readJSONMap(filepath.Join(b.stateDir(), "hotspot.json"))
	if saved == nil {
		saved = map[string]any{}
	}
	for _, k := range []string{"ssid", "passphrase", "band", "standard", "security", "channel", "country", "hidden"} {
		if v, exists := m[k]; exists {
			saved[k] = v
		}
	}
	_ = writeJSONAtomic(filepath.Join(b.stateDir(), "hotspot.json"), saved)
	if cc := strings.ToUpper(strings.TrimSpace(jsonStr(m["country"]))); len(cc) == 2 {
		_, _, _ = runAndroidCmd(4*time.Second, "/system/bin/cmd", "wifi", "force-country-code", "enabled", cc)
	}
	return map[string]any{"ok": true, "saved": true, "note": "已保存；部分热点高级参数请配合 HyperOS 系统热点设置生效"}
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
	idleLastActiveAt = time.Now()
	return map[string]any{"ok": true, "minutes": mins, "enabled": mins > 0}
}

func isExternalPower() bool {
	for _, name := range []string{"usb", "wireless", "ac"} {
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
		idleLastActiveAt = time.Now()
		return
	}
	rt := detectHotspotRuntime()
	if !rt.Active {
		idleLastActiveAt = time.Now()
		return
	}
	stations, _ := parseAndroidHotspotClients(rt.Iface)
	if len(stations) > 0 {
		idleLastActiveAt = time.Now()
		return
	}
	if time.Since(idleLastActiveAt) >= time.Duration(mins)*time.Minute {
		_, _, _ = runAndroidCmd(10*time.Second, "/system/bin/cmd", "wifi", "stop-softap")
		idleLastActiveAt = time.Now()
	}
}

// ---------- SMS (Android mmssms.db read-only via container sqlite3 + service call isms) ----------

func formatIsoTS(sec int64) string {
	if sec <= 0 {
		return "1970-01-01 00:00:00+08:00"
	}
	loc := time.FixedZone("CST", 8*3600)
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
	dir := "in"
	status := "read"
	state := "received"
	if msgType != 1 {
		dir = "out"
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
	preview := strings.TrimSpace(regexp.MustCompile(`[\r\n\t]+`).ReplaceAllString(body, " "))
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

func (b *BridgeServer) slotSubIDFilter(slot int) string {
	simInfo := readSimInfoFromDB(b.baseDir)
	var ids []string
	for subID, info := range simInfo {
		if info.Slot == slot {
			ids = append(ids, strconv.Itoa(subID))
		}
	}
	if len(ids) > 0 {
		sort.Strings(ids)
		return fmt.Sprintf("sub_id IN (%s)", strings.Join(ids, ","))
	}
	if slot == 0 {
		return "1=1"
	}
	return "1=0"
}

func (b *BridgeServer) handleSmsList(slot, page int) map[string]any {
	if page < 1 {
		page = 1
	}
	where := b.slotSubIDFilter(slot)
	cntRows, err := runContainerSQLiteJSON(b.baseDir, smsDBPath,
		fmt.Sprintf("SELECT COUNT(*) AS total, SUM(CASE WHEN type=1 AND read=0 THEN 1 ELSE 0 END) AS unread, COALESCE(MAX(_id),0) AS max_id FROM sms WHERE %s;", where))
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("sms db error: %v", err)}
	}
	total, unread, maxID := 0, 0, 0
	if len(cntRows) > 0 {
		total = jsonInt(cntRows[0]["total"], 0)
		unread = jsonInt(cntRows[0]["unread"], 0)
		maxID = jsonInt(cntRows[0]["max_id"], 0)
	}
	pages := (total + smsPageSize - 1) / smsPageSize
	if pages < 1 {
		pages = 1
	}
	if page > pages {
		page = pages
	}
	offset := (page - 1) * smsPageSize
	rows, err := runContainerSQLiteJSON(b.baseDir, smsDBPath,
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
	rows, err := runContainerSQLiteJSON(b.baseDir, smsDBPath,
		fmt.Sprintf("SELECT _id, address, body, date, type, read, sub_id FROM sms WHERE _id=%d LIMIT 1;", msgID))
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("sms db error: %v", err)}
	}
	if len(rows) == 0 {
		return map[string]any{"ok": false, "error": fmt.Sprintf("message %d not found", msgID)}
	}
	return map[string]any{"ok": true, "msg": smsRowToDict(rows[0], slot)}
}

func (b *BridgeServer) handleSmsSync(slot, afterID int) map[string]any {
	where := b.slotSubIDFilter(slot)
	cntRows, err := runContainerSQLiteJSON(b.baseDir, smsDBPath,
		fmt.Sprintf("SELECT COUNT(*) AS total, SUM(CASE WHEN type=1 AND read=0 THEN 1 ELSE 0 END) AS unread, COALESCE(MAX(_id),0) AS max_id FROM sms WHERE %s AND type=1;", where))
	if err != nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("sms db error: %v", err)}
	}
	total, unread, maxID := 0, 0, 0
	if len(cntRows) > 0 {
		total = jsonInt(cntRows[0]["total"], 0)
		unread = jsonInt(cntRows[0]["unread"], 0)
		maxID = jsonInt(cntRows[0]["max_id"], 0)
	}
	// On very first sync (afterID==0), return only latest 20 messages so sms-forward doesn't flood historical SMS!
	var q string
	if afterID <= 0 {
		q = fmt.Sprintf("SELECT _id, address, body, date, type, read, sub_id FROM (SELECT _id, address, body, date, type, read, sub_id FROM sms WHERE %s AND type=1 ORDER BY _id DESC LIMIT 20) ORDER BY _id ASC;", where)
	} else {
		q = fmt.Sprintf("SELECT _id, address, body, date, type, read, sub_id FROM sms WHERE %s AND type=1 AND _id>%d ORDER BY _id ASC LIMIT 50;", where, afterID)
	}
	rows, err := runContainerSQLiteJSON(b.baseDir, smsDBPath, q)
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

func (b *BridgeServer) handleSmsSend(slot int, num, text string) map[string]any {
	num = strings.TrimSpace(num)
	if num == "" || len(num) > 32 || !regexp.MustCompile(`^[+0-9#*]+$`).MatchString(num) {
		return map[string]any{"ok": false, "error": "号码格式无效"}
	}
	if strings.TrimSpace(text) == "" || len(text) > 1000 {
		return map[string]any{"ok": false, "error": "短信内容无效"}
	}
	// Android 15/16 `service call isms 5 i32 <subId> s16 "com.android.shell" s16 "null" s16 <dest> s16 "null" s16 <text> s16 "null" s16 "null" i32 0 i64 0`
	s := readAndroidModemSnap(b.baseDir, false)
	subID := s.Phones[slot].SubID
	if subID <= 0 {
		subID = slot + 1
	}
	rc, out, errStr := runAndroidCmd(15*time.Second, "/system/bin/service", "call", "isms", "5",
		"i32", strconv.Itoa(subID),
		"s16", "com.android.shell",
		"s16", "null",
		"s16", num,
		"s16", "null",
		"s16", text,
		"s16", "null",
		"s16", "null",
		"i32", "0",
		"i64", "0")
	if rc != 0 || strings.Contains(out, "Exception") {
		return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out, "Android ISMS 发送失败，请直接在系统短信应用发送")}
	}
	return map[string]any{"ok": true, "reply": "queued"}
}

func (b *BridgeServer) handleSmsDelete() map[string]any {
	return map[string]any{"ok": false, "error": "为保护原厂短信库完整性，请在系统短信应用中删除"}
}

// ---------- TTL (Android iptables / ip6tables mangle table) ----------

func (b *BridgeServer) ttlStatePath() string {
	return filepath.Join(b.stateDir(), "ttl.json")
}

func applyTTLIptables(val *int) error {
	// Cleanly detach and flush our dedicated chain without disturbing Clash/Surfing chains.
	for _, bin := range []string{iptablesBin, ip6tablesBin} {
		if _, err := os.Stat(bin); err != nil {
			continue
		}
		_, _, _ = runAndroidCmd(4*time.Second, bin, "-w", "-t", "mangle", "-D", "POSTROUTING", "-j", ttlChainName)
		_, _, _ = runAndroidCmd(4*time.Second, bin, "-w", "-t", "mangle", "-F", ttlChainName)
		_, _, _ = runAndroidCmd(4*time.Second, bin, "-w", "-t", "mangle", "-X", ttlChainName)
	}
	if val == nil {
		return nil
	}
	n := strconv.Itoa(*val)
	// IPv4 TTL
	_, _, _ = runAndroidCmd(4*time.Second, iptablesBin, "-w", "-t", "mangle", "-N", ttlChainName)
	rc, out, errStr := runAndroidCmd(4*time.Second, iptablesBin, "-w", "-t", "mangle", "-A", ttlChainName, "-o", "rmnet_data+", "-j", "TTL", "--ttl-set", n)
	if rc != 0 {
		return fmt.Errorf("iptables TTL failed: %s", lastLine(errStr+"\n"+out, "failed"))
	}
	rc, out, errStr = runAndroidCmd(4*time.Second, iptablesBin, "-w", "-t", "mangle", "-I", "POSTROUTING", "1", "-j", ttlChainName)
	if rc != 0 {
		return fmt.Errorf("iptables hook failed: %s", lastLine(errStr+"\n"+out, "failed"))
	}
	// IPv6 Hop Limit (best effort)
	if _, err := os.Stat(ip6tablesBin); err == nil {
		_, _, _ = runAndroidCmd(4*time.Second, ip6tablesBin, "-w", "-t", "mangle", "-N", ttlChainName)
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
	if saved != nil && saved["enabled"] == true {
		if v := jsonInt(saved["value"], 0); v >= 1 && v <= 255 {
			enabled = 1
			val = v
		}
	}
	return map[string]any{
		"ok":         1,
		"enabled":    enabled,
		"value":      val,
		"backend":    "iptables",
		"mode":       "egress",
		"offload":    0,
		"offload_hw": 0,
		"hw_paused":  0,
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
	if err := applyTTLIptables(target); err != nil {
		return map[string]any{"ok": 0, "error": err.Error()}
	}
	if target == nil {
		_ = writeJSONAtomic(b.ttlStatePath(), map[string]any{"enabled": false, "value": nil})
	} else {
		_ = writeJSONAtomic(b.ttlStatePath(), map[string]any{"enabled": true, "value": *target})
	}
	return b.handleTTLGet()
}

// ---------- Network Performance (TCP congestion control) & Acceleration ----------

func (b *BridgeServer) handleNetperfGet() map[string]any {
	curAlg := readTrim("/proc/sys/net/ipv4/tcp_congestion_control")
	curQdisc := readTrim("/proc/sys/net/core/default_qdisc")
	avail := strings.Fields(readTrim("/proc/sys/net/ipv4/tcp_available_congestion_control"))
	saved := readJSONMap(filepath.Join(b.stateDir(), "netperf.json"))
	sel := "default"
	if saved != nil && jsonStr(saved["algorithm"]) != "" {
		sel = jsonStr(saved["algorithm"])
	} else if curAlg == "bbr" || curAlg == "cubic" {
		sel = curAlg
	}
	return map[string]any{
		"ok":        true,
		"supported": curAlg != "",
		"available": avail,
		"current":   curAlg,
		"qdisc":     curQdisc,
		"selection": sel,
		"defaults":  map[string]any{"algorithm": "cubic", "qdisc": "pfifo_fast"},
	}
}

func (b *BridgeServer) handleNetperfSet(raw any) map[string]any {
	alg := strings.ToLower(strings.TrimSpace(jsonStr(raw)))
	if alg == "default" {
		alg = "cubic"
	}
	avail := strings.Fields(readTrim("/proc/sys/net/ipv4/tcp_available_congestion_control"))
	found := false
	for _, a := range avail {
		if a == alg {
			found = true
			break
		}
	}
	if !found {
		return map[string]any{"ok": false, "error": "内核不支持该拥塞控制算法: " + alg}
	}
	if alg == "bbr" {
		_ = os.WriteFile("/proc/sys/net/core/default_qdisc", []byte("fq\n"), 0o644)
	}
	if err := os.WriteFile("/proc/sys/net/ipv4/tcp_congestion_control", []byte(alg+"\n"), 0o644); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	_ = writeJSONAtomic(filepath.Join(b.stateDir(), "netperf.json"), map[string]any{"algorithm": alg})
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
	return pids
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

func applyHostRpsXps(enable bool) {
	rpsVal := "0\n"
	xpsVal := "0\n"
	if enable {
		rpsVal = "3f\n"
		xpsVal = "10\n"
	}
	for _, pat := range []string{
		"/sys/class/net/rmnet_data*/queues/rx-*/rps_cpus",
		"/sys/class/net/wlan*/queues/rx-*/rps_cpus",
		"/sys/class/net/swlan*/queues/rx-*/rps_cpus",
	} {
		matches, _ := filepath.Glob(pat)
		for _, p := range matches {
			_ = os.WriteFile(p, []byte(rpsVal), 0o644)
		}
	}
	for _, pat := range []string{
		"/sys/class/net/wlan*/queues/tx-*/xps_cpus",
		"/sys/class/net/swlan*/queues/tx-*/xps_cpus",
	} {
		matches, _ := filepath.Glob(pat)
		for _, p := range matches {
			_ = os.WriteFile(p, []byte(xpsVal), 0o644)
		}
	}
}

func applyMihomoBigCore(enable bool) {
	mask := uint64(0xff) // CPU0..7 default
	if enable {
		mask = uint64(0xc0) // CPU6 + CPU7 Oryon Prime cores
	}
	for _, pid := range detectClashMihomoPids() {
		setProcessAffinity(pid, mask)
	}
}

func (b *BridgeServer) handleAccelGet() map[string]any {
	saved := readJSONMap(filepath.Join(b.stateDir(), "accel.json"))
	en, irqRps, bigCore := false, false, false
	if saved != nil {
		en, _ = saved["enabled"].(bool)
		irqRps, _ = saved["irq_rps"].(bool)
		bigCore, _ = saved["mihomo_bigcore"].(bool)
	}
	if irqRps || bigCore {
		en = true
	}
	mihomo := len(detectClashMihomoPids()) > 0
	return map[string]any{
		"ok":                    true,
		"supported":             true,
		"enabled":               en,
		"flow_offload":          false,
		"irq_rps":               irqRps,
		"mihomo_bigcore":        bigCore,
		"flow_active":           false,
		"flow_table_present":    false,
		"flow_paused_for_mihomo": mihomo,
		"mihomo_active":         mihomo,
		"meta_present":          false,
		"flow_devices":          []string{"rmnet_data0", "rmnet_data1", "rmnet_data2", "rmnet_data3", "wlan0"},
		"irq_masks":             map[string]string{"ipa": "0x20", "rps": "0x3f", "xps_wlan": "0x10"},
	}
}

func (b *BridgeServer) handleAccelSet(req map[string]any) map[string]any {
	saved := readJSONMap(filepath.Join(b.stateDir(), "accel.json"))
	if saved == nil {
		saved = map[string]any{"enabled": false, "flow_offload": false, "irq_rps": false, "mihomo_bigcore": false}
	}
	prevIrq, _ := saved["irq_rps"].(bool)
	prevBig, _ := saved["mihomo_bigcore"].(bool)
	for _, k := range []string{"enabled", "irq_rps", "mihomo_bigcore"} {
		if v, ok := req[k].(bool); ok {
			saved[k] = v
		}
	}
	irqRps, _ := saved["irq_rps"].(bool)
	bigCore, _ := saved["mihomo_bigcore"].(bool)
	// Sub-toggles operate independently in LuCI UI; keep master enabled in sync.
	saved["enabled"] = irqRps || bigCore
	if _, hasIrq := req["irq_rps"]; hasIrq || irqRps != prevIrq || req["enabled"] != nil {
		applyHostRpsXps(irqRps)
	}
	if _, hasBig := req["mihomo_bigcore"]; hasBig || bigCore != prevBig || req["enabled"] != nil {
		applyMihomoBigCore(bigCore)
	}
	_ = writeJSONAtomic(filepath.Join(b.stateDir(), "accel.json"), saved)
	return b.handleAccelGet()
}

// ---------- CPU Frequency Policies & Core Hotplug ----------

func readCpuPolicies() []map[string]any {
	root := filepath.Join(cpuSysDir, "cpufreq")
	entries, err := os.ReadDir(root)
	if err != nil {
		return []map[string]any{}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	rePol := regexp.MustCompile(`^policy[0-9]+$`)
	var out []map[string]any
	for _, e := range entries {
		if !e.IsDir() || !rePol.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		govs := strings.Fields(readTrim(filepath.Join(dir, "scaling_available_governors")))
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
		var freqs []int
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

func (b *BridgeServer) handleCpuGet() map[string]any {
	saved := readJSONMap(filepath.Join(b.stateDir(), "cpu.json"))
	persist := saved != nil && saved["changes"] != nil
	return map[string]any{
		"ok":              1,
		"policies":        readCpuPolicies(),
		"zones":           []any{},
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
		hmn := jsonInt(pol["hardware_min"], 0)
		hmx := jsonInt(pol["hardware_max"], 0)
		if mn < hmn || mx > hmx || mn > mx {
			return fmt.Errorf("频率范围超限")
		}
		dir := filepath.Join(cpuSysDir, "cpufreq", pid)
		curMax, _ := readIntOpt(filepath.Join(dir, "scaling_max_freq"))
		if mn > curMax {
			_ = os.WriteFile(filepath.Join(dir, "scaling_max_freq"), []byte(strconv.Itoa(mx)+"\n"), 0o644)
			_ = os.WriteFile(filepath.Join(dir, "scaling_min_freq"), []byte(strconv.Itoa(mn)+"\n"), 0o644)
		} else {
			_ = os.WriteFile(filepath.Join(dir, "scaling_min_freq"), []byte(strconv.Itoa(mn)+"\n"), 0o644)
			_ = os.WriteFile(filepath.Join(dir, "scaling_max_freq"), []byte(strconv.Itoa(mx)+"\n"), 0o644)
		}
		if gov != "" {
			_ = os.WriteFile(filepath.Join(dir, "scaling_governor"), []byte(gov+"\n"), 0o644)
		}
	}
	return nil
}

func (b *BridgeServer) handleCpuApply(payload any) map[string]any {
	m, ok := payload.(map[string]any)
	if !ok {
		return map[string]any{"ok": 0, "error": "CPU 配置无效"}
	}
	var changes []any
	if freq, ok := m["frequency"].(map[string]any); ok {
		changes, _ = freq["changes"].([]any)
	}
	if len(changes) == 0 {
		changes, _ = m["changes"].([]any)
	}
	if len(changes) == 0 {
		return map[string]any{"ok": 0, "error": "CPU 配置为空"}
	}
	sysMu.Lock()
	defer sysMu.Unlock()
	if err := applyCpuChanges(changes); err != nil {
		return map[string]any{"ok": 0, "error": err.Error()}
	}
	persist, _ := m["persist"].(bool)
	if persist {
		_ = writeJSONAtomic(filepath.Join(b.stateDir(), "cpu.json"), map[string]any{"changes": changes})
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
	reCpu := regexp.MustCompile(`^cpu([0-9]+)$`)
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

func (b *BridgeServer) handleCpuCoresGet() map[string]any {
	_, err := os.Stat(filepath.Join(b.stateDir(), "cpu-cores.json"))
	return map[string]any{
		"ok":         1,
		"cores":      readCpuCores(),
		"persistent": err == nil,
		"boot_error": "",
	}
}

func (b *BridgeServer) handleCpuCoresApply(payload any) map[string]any {
	m, ok := payload.(map[string]any)
	if !ok {
		return map[string]any{"ok": 0, "error": "cpu_cores_invalid"}
	}
	rawCores, ok := m["cores"].([]any)
	if !ok || len(rawCores) == 0 {
		return map[string]any{"ok": 0, "error": "cpu_cores_invalid"}
	}
	sysMu.Lock()
	defer sysMu.Unlock()
	// Online first, then offline (protect cpu0 unconditionally)
	for _, wantOnline := range []bool{true, false} {
		for _, item := range rawCores {
			cm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			cid := jsonInt(cm["id"], -1)
			on, _ := cm["online"].(bool)
			if cid <= 0 || on != wantOnline {
				continue
			}
			val := "0\n"
			if on {
				val = "1\n"
			}
			_ = os.WriteFile(filepath.Join(cpuSysDir, fmt.Sprintf("cpu%d", cid), "online"), []byte(val), 0o644)
		}
	}
	if persist, _ := m["persistent"].(bool); persist {
		_ = writeJSONAtomic(filepath.Join(b.stateDir(), "cpu-cores.json"), map[string]any{"cores": rawCores})
	} else {
		_ = os.Remove(filepath.Join(b.stateDir(), "cpu-cores.json"))
	}
	return b.handleCpuCoresGet()
}

// ---------- NFC & USB Role ----------

func (b *BridgeServer) handleNfcGet() map[string]any {
	rc, out, _ := runAndroidCmd(3*time.Second, "/system/bin/dumpsys", "nfc")
	if rc != 0 {
		return map[string]any{"ok": true, "supported": 0}
	}
	reState := regexp.MustCompile(`mState=([a-zA-Z_]+)`)
	m := reState.FindStringSubmatch(out)
	if m == nil {
		return map[string]any{"ok": true, "supported": 0}
	}
	en := strings.EqualFold(m[1], "on")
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
	return map[string]any{"ok": true, "supported": 1, "enabled": on}
}

func (b *BridgeServer) handleUsbRoleSet(raw any) map[string]any {
	role := strings.ToLower(strings.TrimSpace(jsonStr(raw)))
	if role != "host" && role != "device" {
		return map[string]any{"ok": false, "error": "USB 角色须为 host 或 device"}
	}
	target := usbRolePath
	if _, err := os.Stat(target); err != nil {
		target = usbRoleAlt
	}
	if err := os.WriteFile(target, []byte(role+"\n"), 0o644); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	return map[string]any{"ok": true, "role": role}
}

func (b *BridgeServer) replayPersistedHostState() {
	// Replay TTL
	if saved := readJSONMap(b.ttlStatePath()); saved != nil && saved["enabled"] == true {
		if v := jsonInt(saved["value"], 0); v >= 1 && v <= 255 {
			_ = applyTTLIptables(&v)
		}
	}
	// Replay TCP congestion control
	if saved := readJSONMap(filepath.Join(b.stateDir(), "netperf.json")); saved != nil {
		if alg := jsonStr(saved["algorithm"]); alg != "" {
			_ = b.handleNetperfSet(alg)
		}
	}
	// Replay CPU freq policy
	if saved := readJSONMap(filepath.Join(b.stateDir(), "cpu.json")); saved != nil {
		if changes, ok := saved["changes"].([]any); ok && len(changes) > 0 {
			_ = applyCpuChanges(changes)
		}
	}
	// Replay RPS/XPS & mihomo big-core affinity
	if saved := readJSONMap(filepath.Join(b.stateDir(), "accel.json")); saved != nil {
		if v, ok := saved["irq_rps"].(bool); ok && v {
			applyHostRpsXps(true)
		}
		if v, ok := saved["mihomo_bigcore"].(bool); ok && v {
			applyMihomoBigCore(true)
		}
	}
	// Replay saved band locks when auto_apply is enabled
	go b.replayBandLocks()
}
