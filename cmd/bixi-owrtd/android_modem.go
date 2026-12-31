package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	modemMu        sync.Mutex
	modemCache     *androidModemSnap
	modemCacheAt   time.Time
	modemCacheTTL  = 1500 * time.Millisecond
	apnMu          sync.Mutex
	dataSinceEpoch = time.Now().Unix()
	qmiIMEICacheAt time.Time
)

type androidPhoneSnap struct {
	Slot            int
	SubID           int
	SimState        string // ready, locked, absent, unknown
	Operator        string
	PLMN            string
	HomePLMN        string
	DataRoamingCfg  *bool
	ImsRegistered   *bool
	VoiceReg        int
	DataReg         int
	DataConnState   int
	Roaming         bool
	Tech            string // NR_SA, LTE, etc.
	ChannelNum      int
	BandwidthsKHz   []int
	IsCA            bool
	OverrideNetwork string
	NrRSRP          *int
	NrRSRQ          *int
	NrSINR          *int
	LteRSRP         *int
	LteRSRQ         *int
	LteSINR         *int
	LteRSSI         *int
	PCI             *int
	Carriers        []map[string]any
	Neighbors       []map[string]any
	Iface           string
	IPv4            string
	IPv6            string
	IMEI            string
	IMSI            string
	ICCID           string
	MSISDN          string
}

type androidModemSnap struct {
	TS           int64
	ActiveSlot   int
	DataEnabled  bool
	DataState    string
	DataIface    string
	DefaultIface string
	DataAPN      string
	DataDNS      []string
	RadioPowered bool
	Phones       [2]androidPhoneSnap
	IMEIs        []any
	FWModel      string
	FWRevision   string
}

// cleanAndroidEnv removes polluted LD_LIBRARY_PATH (e.g. from MT Manager) so Android system binaries link cleanly.
func cleanAndroidEnv() []string {
	return []string{
		"PATH=/system/bin:/vendor/bin:/system_ext/bin:/product/bin:/data/adb/ksu/bin",
		"HOME=/data/local/tmp",
		"ANDROID_ROOT=/system",
		"ANDROID_DATA=/data",
		"LC_ALL=C",
	}
}

func runAndroidCmd(timeout time.Duration, name string, args ...string) (int, string, string) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = cleanAndroidEnv()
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

func getprop(key string) string {
	rc, out, _ := runAndroidCmd(2*time.Second, "/system/bin/getprop", key)
	if rc != 0 {
		return ""
	}
	return strings.TrimSpace(out)
}

func detectAndroidDNS() []string {
	var out []string
	seen := map[string]bool{}
	add := func(raw string) {
		s := strings.TrimSpace(raw)
		if s == "" || s == "127.0.0.1" || s == "::1" || seen[s] {
			return
		}
		if ip := net.ParseIP(s); ip != nil {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, k := range []string{"net.dns1", "net.dns2", "net.dns3", "net.dns4"} {
		add(getprop(k))
	}
	// Also parse active DNS from live dumpsys connectivity section if net.dns* empty
	if len(out) == 0 {
		rc, txt, _ := runAndroidCmd(3*time.Second, "/system/bin/dumpsys", "connectivity")
		if rc == 0 {
			live := extractActiveConnectivitySection(txt)
			re := regexp.MustCompile(`DnsAddresses:\s*\[\s*([^\]]+)\]`)
			for _, m := range re.FindAllStringSubmatch(live, 4) {
				for _, tok := range strings.Split(m[1], ",") {
					add(strings.TrimPrefix(strings.TrimSpace(tok), "/"))
				}
			}
		}
	}
	return out
}

// nrArfcnToBandFreq converts 5G NR ARFCN to approximate (band, freqMHz) for common global/China NR bands.
// Overlapping ranges prioritize widely deployed bands in China/APAC (n41 over n38/n7, n28 over n20, n78 over n48/n77).
func nrArfcnToBandFreq(arfcn int) (int, float64) {
	if arfcn <= 0 {
		return 0, 0
	}
	var freq float64
	switch {
	case arfcn < 600000:
		freq = float64(arfcn) * 0.005
	case arfcn < 2016667:
		freq = 3000.0 + float64(arfcn-600000)*0.015
	default:
		freq = 24250.08 + float64(arfcn-2016667)*0.060
	}
	freq = math.Round(freq*100) / 100
	var band int
	switch {
	case arfcn >= 422000 && arfcn <= 434000:
		band = 1
	case arfcn >= 386000 && arfcn <= 398000:
		band = 2
	case arfcn >= 361000 && arfcn <= 376000:
		band = 3
	case arfcn >= 173800 && arfcn <= 178800:
		band = 5
	case arfcn >= 185000 && arfcn <= 192000:
		band = 8
	case arfcn >= 145800 && arfcn <= 149200:
		band = 12
	case arfcn >= 151600 && arfcn <= 160600:
		band = 28 // must precede n20 (158200..164200) for 700 MHz CBN/CMCC n28
	case arfcn >= 158200 && arfcn <= 164200:
		band = 20
	case arfcn >= 460000 && arfcn <= 480000:
		band = 40
	case arfcn >= 499200 && arfcn <= 537999:
		band = 41 // must precede n38 (514000..524000) and n7 (524000..538000)
	case arfcn >= 514000 && arfcn <= 524000:
		band = 38
	case arfcn >= 524000 && arfcn <= 538000:
		band = 7
	case arfcn >= 620000 && arfcn <= 653333:
		band = 78 // overlaps n48/n77, China/global Sub-6GHz prefers n78
	case arfcn >= 620000 && arfcn <= 680000:
		band = 77
	case arfcn >= 693334 && arfcn <= 733333:
		band = 79
	case arfcn >= 123400 && arfcn <= 130400:
		band = 71
	case arfcn >= 422000 && arfcn <= 440000:
		band = 66
	}
	return band, freq
}

// defaultNrScsForBand returns the standard 3GPP SSB subcarrier spacing (kHz) for an NR band/ARFCN.
// FDD Sub-6GHz bands (n1/n3/n5/n8/n28 etc.) use 15 kHz; TDD Sub-6GHz bands (n41/n77/n78/n79) use 30 kHz;
// mmWave (FR2, ARFCN >= 2016667) uses 120 kHz.
func defaultNrScsForBand(band int, arfcn uint32) uint32 {
	if arfcn >= 2016667 {
		return 120
	}
	switch band {
	case 38, 40, 41, 48, 77, 78, 79:
		return 30
	case 1, 2, 3, 5, 7, 8, 12, 14, 18, 20, 25, 26, 28, 30, 65, 66, 70, 71:
		return 15
	}
	if arfcn >= 460000 {
		return 30
	}
	return 15
}

// lteEarfcnToBandFreq converts LTE DL EARFCN to (band, freqMHz) for common global/China LTE bands.
func lteEarfcnToBandFreq(earfcn int) (int, float64) {
	type lteRange struct {
		band int
		lo   int
		hi   int
		fLo  float64
	}
	ranges := []lteRange{
		{1, 0, 599, 2110.0},
		{2, 600, 1199, 1930.0},
		{3, 1200, 1949, 1805.0},
		{4, 1950, 2399, 2110.0},
		{5, 2400, 2649, 869.0},
		{7, 2750, 3449, 2620.0},
		{8, 3450, 3799, 925.0},
		{12, 5010, 5179, 729.0},
		{13, 5180, 5279, 746.0},
		{17, 5730, 5849, 734.0},
		{18, 5850, 5999, 860.0},
		{19, 6000, 6149, 875.0},
		{20, 6150, 6449, 791.0},
		{26, 8690, 9039, 859.0},
		{28, 9210, 9659, 758.0},
		{34, 36200, 36349, 2010.0},
		{38, 37750, 38249, 2570.0},
		{39, 38250, 38649, 1880.0},
		{40, 38650, 39649, 2300.0},
		{41, 39650, 41589, 2496.0},
		{42, 41590, 43589, 3400.0},
		{48, 55240, 56739, 3550.0},
		{66, 66436, 67335, 2110.0},
		{71, 68586, 68935, 617.0},
	}
	for _, r := range ranges {
		if earfcn >= r.lo && earfcn <= r.hi {
			f := r.fLo + float64(earfcn-r.lo)*0.1
			return r.band, math.Round(f*10) / 10
		}
	}
	return 0, 0
}

func validIntPtr(raw string) *int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v == 2147483647 || v == -2147483648 {
		return nil
	}
	return &v
}

var (
	rePhoneBlock     = regexp.MustCompile(`(?m)^\s*Phone Id=(\d+)\s*$`)
	reVoiceReg       = regexp.MustCompile(`mVoiceRegState=(\d+)`)
	reDataReg        = regexp.MustCompile(`mDataRegState=(\d+)`)
	reChanNum        = regexp.MustCompile(`mChannelNumber=(-?\d+)`)
	reCellBWs        = regexp.MustCompile(`mCellBandwidths=\[([^\]]*)\]`)
	reOpLong         = regexp.MustCompile(`mOperatorAlphaLong=([^,}]+)`)
	reDataRat        = regexp.MustCompile(`getRilDataRadioTechnology=\d+\(([^)]+)\)`)
	reVoiceRat       = regexp.MustCompile(`getRilVoiceRadioTechnology=\d+\(([^)]+)\)`)
	reUsingCA        = regexp.MustCompile(`isUsingCarrierAggregation=(true|false)`)
	reRoamingReg     = regexp.MustCompile(`mIs(?:Data|Voice)RoamingFromRegistration=(true|false)`)
	reRoamingState   = regexp.MustCompile(`(?:registrationState=ROAMING|roamingType=(?:DOMESTIC|INTERNATIONAL|ROAMING))`)
	reImsReg         = regexp.MustCompile(`mIsImsRegistered=(true|false)`)
	reRplmn          = regexp.MustCompile(`rRplmn=(\d{5,6})`)
	reMccMnc         = regexp.MustCompile(`mMcc\s*=\s*(\d{3})\s+mMnc\s*=\s*(\d{2,3})`)
	reNrSigBlock     = regexp.MustCompile(`CellSignalStrengthNr:\{([^}]+)\}`)
	reLteSigBlock    = regexp.MustCompile(`CellSignalStrengthLte:([^,}]+(?:,[^}]+?)?)(?:,mNr=|,mWcdma=|,mGsm=|}|android\.telephony)`)
	reSsRsrp         = regexp.MustCompile(`ssRsrp\s*=\s*(-?\d+)`)
	reSsRsrq         = regexp.MustCompile(`ssRsrq\s*=\s*(-?\d+)`)
	reSsSinr         = regexp.MustCompile(`ssSinr\s*=\s*(-?\d+)`)
	reLteRssi        = regexp.MustCompile(`rssi=(-?\d+)`)
	reLteRsrp        = regexp.MustCompile(`rsrp=(-?\d+)`)
	reLteRsrq        = regexp.MustCompile(`rsrq=(-?\d+)`)
	reLteRssnr       = regexp.MustCompile(`rssnr=(-?\d+)`)
	reDataConn       = regexp.MustCompile(`mDataConnectionState=(-?\d+)`)
	rePhysChBlock    = regexp.MustCompile(`\{mConnectionStatus=[^}]+\}`)
	rePhysStatus     = regexp.MustCompile(`mConnectionStatus=([A-Za-z]+)`)
	rePhysBwDL       = regexp.MustCompile(`mCellBandwidthDownlinkKhz=(\d+)`)
	rePhysRat        = regexp.MustCompile(`mNetworkType=([A-Za-z0-9_]+)`)
	rePhysChanDL     = regexp.MustCompile(`mDownlinkChannelNumber=(\d+)`)
	rePhysPCI        = regexp.MustCompile(`mPhysicalCellId=(\d+)`)
	rePhysBand       = regexp.MustCompile(`mBand=(\d+)`)
	reCellInfoLine   = regexp.MustCompile(`mCellInfo=\[(.*)\]`)
	reCellReg        = regexp.MustCompile(`mRegistered=(YES|NO)`)
	reCellPciVal     = regexp.MustCompile(`mPci\s*=\s*(\d+)`)
	reCellNrarfcn    = regexp.MustCompile(`mNrarfcn\s*=\s*(\d+)`)
	reCellEarfcn     = regexp.MustCompile(`mEarfcn\s*=\s*(\d+)`)
	reCellBwVal      = regexp.MustCompile(`mBandwidth\s*=\s*(\d+)`)
	reOverrideNet    = regexp.MustCompile(`overrideNetwork=([A-Za-z0-9_]+)`)
	reWordConnected  = regexp.MustCompile(`\bCONNECTED\b`)
	reActiveDefNet   = regexp.MustCompile(`Active default network:\s*(\d+)`)
	reNetAgentID     = regexp.MustCompile(`network\{(\d+)\}`)
	reTransportsList = regexp.MustCompile(`Transports:\s*([A-Z0-9_|]+)`)
	reCapsList       = regexp.MustCompile(`Capabilities:\s*([A-Z0-9_&]+)`)
	reDnsList        = regexp.MustCompile(`DnsAddresses:\s*\[\s*([^\]]*)\]`)
	reConnIfAny      = regexp.MustCompile(`InterfaceName:\s*([A-Za-z0-9_.-]+)`)
	reConnApn        = regexp.MustCompile(`(?i)(?:ExtraInfo|extra):\s*"?([A-Za-z0-9._-]+)"?`)
	reImei15Digits   = regexp.MustCompile(`\b(\d{15})\b`)
	reCarrierRowID   = regexp.MustCompile(`_id=(\d+)`)
	reCarrierApn     = regexp.MustCompile(`apn=([^,\s]+)`)
	rePlmnDigits     = regexp.MustCompile(`^\d{5,6}$`)
	reCarrierUriRow  = regexp.MustCompile(`/carriers/(\d+)`)
	bandLocksMu      sync.Mutex
)

// extractBalancedBlocks extracts all balanced "{...}" blocks prefixed by marker (handles nested braces).
func extractBalancedBlocks(s, marker string) []string {
	var out []string
	offset := 0
	for {
		idx := strings.Index(s[offset:], marker)
		if idx < 0 {
			break
		}
		start := offset + idx
		openBrace := strings.IndexByte(s[start:], '{')
		if openBrace < 0 {
			break
		}
		pos := start + openBrace
		depth := 0
		end := -1
		for i := pos; i < len(s); i++ {
			if s[i] == '{' {
				depth++
			} else if s[i] == '}' {
				depth--
				if depth == 0 {
					end = i + 1
					break
				}
			}
		}
		if end < 0 {
			break
		}
		out = append(out, s[start:end])
		offset = end
	}
	return out
}

// parseTelephonyRegistry parses Android `dumpsys telephony.registry` output into per-slot snapshots.
func parseTelephonyRegistry(raw string) [2]androidPhoneSnap {
	var phones [2]androidPhoneSnap
	phones[0].Slot = 0
	phones[1].Slot = 1
	phones[0].SimState = "unknown"
	phones[1].SimState = "unknown"

	locs := rePhoneBlock.FindAllStringSubmatchIndex(raw, -1)
	for idx, loc := range locs {
		slotStr := raw[loc[2]:loc[3]]
		slot, err := strconv.Atoi(slotStr)
		if err != nil || slot < 0 || slot > 1 {
			continue
		}
		end := len(raw)
		if idx+1 < len(locs) {
			end = locs[idx+1][0]
		}
		sec := raw[loc[1]:end]
		p := &phones[slot]
		p.VoiceReg = -1
		p.DataReg = -1
		dataConnSeen := false

		var svcLine, sigLine, physLine, cellLine string
		for _, ln := range strings.Split(sec, "\n") {
			t := strings.TrimSpace(ln)
			switch {
			case strings.HasPrefix(t, "mServiceState=") && svcLine == "":
				svcLine = t
			case strings.HasPrefix(t, "mSignalStrength=") && sigLine == "":
				sigLine = t
			case strings.HasPrefix(t, "mDataConnectionState=") && !dataConnSeen:
				if m := reDataConn.FindStringSubmatch(t); m != nil {
					p.DataConnState, _ = strconv.Atoi(m[1])
					dataConnSeen = true
				}
			case strings.HasPrefix(t, "mPhysicalChannelConfigs=") && physLine == "":
				physLine = t
			case strings.HasPrefix(t, "mCellInfo=") && cellLine == "":
				cellLine = t
			case strings.HasPrefix(t, "mTelephonyDisplayInfo=") && p.OverrideNetwork == "":
				if m := reOverrideNet.FindStringSubmatch(t); m != nil && m[1] != "NONE" {
					p.OverrideNetwork = m[1]
				}
			}
			if p.ImsRegistered == nil {
				if m := reImsReg.FindStringSubmatch(t); m != nil {
					v := (m[1] == "true")
					p.ImsRegistered = &v
				}
			}
		}

		if svcLine != "" {
			if m := reVoiceReg.FindStringSubmatch(svcLine); m != nil {
				p.VoiceReg, _ = strconv.Atoi(m[1])
			}
			if m := reDataReg.FindStringSubmatch(svcLine); m != nil {
				p.DataReg, _ = strconv.Atoi(m[1])
			}
			if m := reChanNum.FindStringSubmatch(svcLine); m != nil {
				p.ChannelNum, _ = strconv.Atoi(m[1])
			}
			if m := reCellBWs.FindStringSubmatch(svcLine); m != nil && strings.TrimSpace(m[1]) != "" {
				for _, tok := range strings.Split(m[1], ",") {
					if v, err := strconv.Atoi(strings.TrimSpace(tok)); err == nil && v > 0 {
						p.BandwidthsKHz = append(p.BandwidthsKHz, v)
					}
				}
			}
			if m := reOpLong.FindStringSubmatch(svcLine); m != nil {
				op := strings.TrimSpace(m[1])
				if op != "" && op != "null" {
					p.Operator = op
				}
			}
			if m := reDataRat.FindStringSubmatch(svcLine); m != nil && m[1] != "UNKNOWN" {
				p.Tech = m[1]
			} else if m := reVoiceRat.FindStringSubmatch(svcLine); m != nil && m[1] != "UNKNOWN" {
				p.Tech = m[1]
			}
			if m := reUsingCA.FindStringSubmatch(svcLine); m != nil {
				p.IsCA = (m[1] == "true")
			}
			for _, m := range reRoamingReg.FindAllStringSubmatch(svcLine, -1) {
				if m[1] == "true" {
					p.Roaming = true
					break
				}
			}
			if !p.Roaming && reRoamingState.MatchString(svcLine) {
				p.Roaming = true
			}
			if m := reRplmn.FindStringSubmatch(svcLine); m != nil {
				p.PLMN = m[1]
			} else if m := reMccMnc.FindStringSubmatch(svcLine); m != nil {
				p.PLMN = m[1] + m[2]
			}
			if p.VoiceReg == 0 || p.DataReg == 0 {
				p.SimState = "ready"
			}
		}

		if sigLine != "" {
			if m := reNrSigBlock.FindStringSubmatch(sigLine); m != nil {
				blk := m[1]
				if x := reSsRsrp.FindStringSubmatch(blk); x != nil {
					if v := validIntPtr(x[1]); v != nil && *v >= -156 && *v <= -30 {
						p.NrRSRP = v
					}
				}
				if p.NrRSRP != nil {
					if x := reSsRsrq.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v >= -50 && *v <= 10 {
							p.NrRSRQ = v
						}
					}
					if x := reSsSinr.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v >= -30 && *v <= 50 {
							p.NrSINR = v
						}
					}
				}
			}
			if m := reLteSigBlock.FindStringSubmatch(sigLine); m != nil {
				blk := m[1]
				if x := reLteRsrp.FindStringSubmatch(blk); x != nil {
					if v := validIntPtr(x[1]); v != nil && *v >= -156 && *v <= -30 {
						p.LteRSRP = v
					}
				}
				if p.LteRSRP != nil {
					if x := reLteRssi.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v >= -127 && *v <= -1 {
							p.LteRSSI = v
						}
					}
					if x := reLteRsrq.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v >= -45 && *v <= 0 {
							p.LteRSRQ = v
						}
					}
					if x := reLteRssnr.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v >= -30 && *v <= 50 {
							p.LteSINR = v
						}
					}
				}
			}
		}

		// Parse PhysicalChannelConfigs for carriers (PCC / SCC / 5G-A 2CC+ / PCI / BW)
		if physLine != "" {
			for _, blk := range rePhysChBlock.FindAllString(physLine, -1) {
				role := "PCC"
				if m := rePhysStatus.FindStringSubmatch(blk); m != nil && strings.Contains(m[1], "Secondary") {
					role = "SCC"
				}
				rat := ""
				if m := rePhysRat.FindStringSubmatch(blk); m != nil {
					if strings.Contains(m[1], "NR") {
						rat = "NR"
					} else if strings.Contains(m[1], "LTE") {
						rat = "LTE"
					}
				}
				if rat == "" {
					continue
				}
				var bwMHz any
				if m := rePhysBwDL.FindStringSubmatch(blk); m != nil {
					if khz, _ := strconv.Atoi(m[1]); khz > 0 {
						bwMHz = float64(khz) / 1000.0
					}
				}
				if bwMHz == nil && role == "PCC" && len(p.BandwidthsKHz) > 0 {
					bwMHz = float64(p.BandwidthsKHz[0]) / 1000.0
				}
				ch := 0
				if m := rePhysChanDL.FindStringSubmatch(blk); m != nil {
					ch, _ = strconv.Atoi(m[1])
				}
				if ch == 0 && role == "PCC" && p.ChannelNum > 0 {
					ch = p.ChannelNum
				}
				band := 0
				if m := rePhysBand.FindStringSubmatch(blk); m != nil {
					band, _ = strconv.Atoi(m[1])
				}
				var freqMHz float64
				if rat == "NR" && ch > 0 {
					b2, f2 := nrArfcnToBandFreq(ch)
					if band == 0 {
						band = b2
					}
					freqMHz = f2
				} else if rat == "LTE" && ch > 0 {
					b2, f2 := lteEarfcnToBandFreq(ch)
					if band == 0 {
						band = b2
					}
					freqMHz = f2
				}
				var pciAny any
				if m := rePhysPCI.FindStringSubmatch(blk); m != nil {
					if pv, err := strconv.Atoi(m[1]); err == nil && pv >= 0 && pv <= 1007 {
						pciAny = pv
						if role == "PCC" && p.PCI == nil {
							v := pv
							p.PCI = &v
						}
					}
				}
				var bandName any
				if band > 0 {
					if rat == "NR" {
						bandName = fmt.Sprintf("n%d", band)
					} else {
						bandName = fmt.Sprintf("B%d", band)
					}
				}
				c := map[string]any{
					"rat":       rat,
					"role":      role,
					"band":      band,
					"band_name": bandName,
					"state":     "active",
				}
				if ch > 0 {
					c["arfcn"] = ch
				}
				if pciAny != nil {
					c["pci"] = pciAny
				}
				if bwMHz != nil {
					c["bw_mhz"] = bwMHz
				}
				if freqMHz > 0 {
					c["freq_mhz"] = freqMHz
				}
				p.Carriers = append(p.Carriers, c)
			}
		}

		// Fallback carrier from mServiceState if mPhysicalChannelConfigs had none.
		// Strictly obey p.Tech first so stale ssRsrp on pure LTE never fabricates a fake NR carrier.
		if len(p.Carriers) == 0 && (p.ChannelNum > 0 || p.NrRSRP != nil || p.LteRSRP != nil) {
			rat := ""
			switch {
			case strings.Contains(p.Tech, "NR"):
				rat = "NR"
			case strings.Contains(p.Tech, "LTE"):
				rat = "LTE"
			case p.Tech == "" && p.NrRSRP != nil && p.LteRSRP == nil:
				rat = "NR"
			case p.Tech == "" && p.LteRSRP != nil:
				rat = "LTE"
			}
			if rat != "" {
				var band int
				var freq float64
				if rat == "NR" {
					band, freq = nrArfcnToBandFreq(p.ChannelNum)
				} else {
					band, freq = lteEarfcnToBandFreq(p.ChannelNum)
				}
				c := map[string]any{"rat": rat, "role": "PCC", "band": band, "state": "active"}
				if band > 0 {
					if rat == "NR" {
						c["band_name"] = fmt.Sprintf("n%d", band)
					} else {
						c["band_name"] = fmt.Sprintf("B%d", band)
					}
				}
				if p.ChannelNum > 0 {
					c["arfcn"] = p.ChannelNum
				}
				if len(p.BandwidthsKHz) > 0 {
					c["bw_mhz"] = float64(p.BandwidthsKHz[0]) / 1000.0
				}
				if freq > 0 {
					c["freq_mhz"] = freq
				}
				p.Carriers = append(p.Carriers, c)
			}
		}

		// Parse neighboring cells from mCellInfo using balanced brace extraction (safe with nested braces)
		if cellLine != "" {
			if m := reCellInfoLine.FindStringSubmatch(cellLine); m != nil {
				body := m[1]
				for _, blk := range extractBalancedBlocks(body, "CellInfoNr:") {
					reg := ""
					if x := reCellReg.FindStringSubmatch(blk); x != nil {
						reg = x[1]
					}
					if reg == "YES" {
						if x := reCellPciVal.FindStringSubmatch(blk); x != nil && p.PCI == nil {
							if v := validIntPtr(x[1]); v != nil && *v <= 1007 {
								p.PCI = v
							}
						}
						continue
					}
					n := map[string]any{"rat": "nr"}
					if x := reCellPciVal.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v <= 1007 {
							n["pci"] = *v
						}
					}
					if x := reCellNrarfcn.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v > 0 {
							n["arfcn"] = *v
							if band, _ := nrArfcnToBandFreq(*v); band > 0 {
								n["band"] = band
							}
						}
					}
					if x := reSsRsrp.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v >= -156 && *v <= -30 {
							n["rsrp"] = *v
						}
					}
					if x := reSsRsrq.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v >= -50 && *v <= 10 {
							n["rsrq"] = *v
						}
					}
					if x := reSsSinr.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v >= -30 && *v <= 50 {
							n["sinr"] = *v
						}
					}
					if n["rsrp"] != nil || n["pci"] != nil {
						p.Neighbors = append(p.Neighbors, n)
					}
				}
				for _, blk := range extractBalancedBlocks(body, "CellInfoLte:") {
					reg := ""
					if x := reCellReg.FindStringSubmatch(blk); x != nil {
						reg = x[1]
					}
					if reg == "YES" {
						if x := reCellPciVal.FindStringSubmatch(blk); x != nil && p.PCI == nil {
							if v := validIntPtr(x[1]); v != nil && *v <= 503 {
								p.PCI = v
							}
						}
						continue
					}
					n := map[string]any{"rat": "lte"}
					if x := reCellPciVal.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v <= 503 {
							n["pci"] = *v
						}
					}
					if x := reCellEarfcn.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v > 0 {
							n["arfcn"] = *v
							n["earfcn"] = *v
							if band, _ := lteEarfcnToBandFreq(*v); band > 0 {
								n["band"] = band
							}
						}
					}
					if x := reLteRsrp.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v >= -156 && *v <= -30 {
							n["rsrp"] = *v
						}
					}
					if x := reLteRsrq.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v >= -45 && *v <= 5 {
							n["rsrq"] = *v
						}
					}
					if x := reLteRssnr.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil && *v >= -30 && *v <= 50 {
							n["sinr"] = *v
						}
					}
					if n["rsrp"] != nil || n["pci"] != nil {
						p.Neighbors = append(p.Neighbors, n)
					}
				}
			}
		}
	}
	return phones
}

type rmnetInfo struct {
	Name    string
	IPv4    string
	IPv6    string
	Up      bool
	RxBytes uint64
	TxBytes uint64
}

func readSysUint64(path string) uint64 {
	s := readTrim(path)
	if s == "" {
		return 0
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func scanRmnetIfaces() []rmnetInfo {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []rmnetInfo
	for _, ifc := range ifaces {
		if !strings.HasPrefix(ifc.Name, "rmnet_data") {
			continue
		}
		ri := rmnetInfo{
			Name:    ifc.Name,
			Up:      (ifc.Flags & net.FlagUp) != 0,
			RxBytes: readSysUint64(fmt.Sprintf("/sys/class/net/%s/statistics/rx_bytes", ifc.Name)),
			TxBytes: readSysUint64(fmt.Sprintf("/sys/class/net/%s/statistics/tx_bytes", ifc.Name)),
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP
			if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
				continue
			}
			if ip4 := ip.To4(); ip4 != nil {
				if ri.IPv4 == "" {
					ri.IPv4 = ip4.String()
				}
			} else if ip.To16() != nil && ri.IPv6 == "" {
				ri.IPv6 = ip.String()
			}
		}
		out = append(out, ri)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// extractActiveConnectivitySection slices dumpsys connectivity to only the live
// Current Networks / NetworkAgentInfos section, excluding LocalLogs / EventLog / historical dumps.
func extractActiveConnectivitySection(out string) string {
	if out == "" {
		return ""
	}
	start := 0
	if idx := strings.Index(out, "Active default network:"); idx >= 0 {
		start = idx
	} else if idx := strings.Index(out, "Current Networks:"); idx >= 0 {
		start = idx
	} else if idx := strings.Index(out, "NetworkAgentInfos:"); idx >= 0 {
		start = idx
	}
	sub := out[start:]
	for _, marker := range []string{"\nNetworkRequests:", "\nNetworkFactories:", "\nLocalLogs:", "\nEventLog:", "\nNetTransition Wakelock"} {
		if end := strings.Index(sub, marker); end > 0 {
			sub = sub[:end]
		}
	}
	return sub
}

func extractDelimitedSegment(s, startMark, endMark string) string {
	i := strings.Index(s, startMark)
	if i < 0 {
		return ""
	}
	sub := s[i+len(startMark):]
	if endMark != "" {
		if j := strings.Index(sub, endMark); j >= 0 {
			return sub[:j]
		}
	}
	return sub
}

func parseDnsAddressesFromLP(lpSeg string) []string {
	var dns []string
	seen := map[string]bool{}
	m := reDnsList.FindStringSubmatch(lpSeg)
	if m == nil {
		return nil
	}
	for _, tok := range strings.Split(m[1], ",") {
		ipStr := strings.TrimPrefix(strings.TrimSpace(tok), "/")
		if ipStr == "" || ipStr == "127.0.0.1" || ipStr == "::1" || seen[ipStr] {
			continue
		}
		if net.ParseIP(ipStr) != nil {
			seen[ipStr] = true
			dns = append(dns, ipStr)
		}
	}
	return dns
}

// parseConnectivityRoutesFull extracts the active CELLULAR INTERNET interface (never IMS/FOTA/XCAP),
// the overall physical default outbound interface (wlan0 when on Wi-Fi, rmnet_dataN when on cellular),
// and the active DNS servers directly from structured NetworkAgentInfo segments without substring traps.
func parseConnectivityRoutesFull(out string, rmnets []rmnetInfo) (cellIface, ipv4, ipv6, apn, defaultIface string, activeDNS []string) {
	byName := make(map[string]rmnetInfo, len(rmnets))
	for _, r := range rmnets {
		byName[r.Name] = r
	}

	reIfAny := reConnIfAny
	reApn := reConnApn

	type cellCand struct {
		rm    rmnetInfo
		apn   string
		dns   []string
		score int
	}
	var bestCell *cellCand
	bestDefScore := -1
	var bestDefDNS []string

	live := extractActiveConnectivitySection(out)
	activeNetID := ""
	if m := reActiveDefNet.FindStringSubmatch(live); m != nil {
		activeNetID = m[1]
	}

	if live != "" {
		parts := strings.Split(live, "NetworkAgentInfo")
		for _, rawBlk := range parts[1:] {
			// Isolate ONLY the NetworkAgentInfo summary itself; never swallow downstream NetworkRequest lines!
			blk := rawBlk
			for _, stop := range []string{"\n", "Nat464Xlat:", "Requests:", "NetworkRequest"} {
				if idx := strings.Index(blk, stop); idx >= 0 {
					blk = blk[:idx]
				}
			}
			// Support legacy multiline NetworkAgentInfo formatting (older AOSP dumps) if lp{{ or InterfaceName: wasn't on line 1
			if !strings.Contains(blk, "InterfaceName:") {
				blk = rawBlk
				for _, stop := range []string{"\n    Requests:", "\n      NetworkRequest", "\n    Nat464Xlat:", "NetworkRequest"} {
					if idx := strings.Index(blk, stop); idx >= 0 {
						blk = blk[:idx]
					}
				}
				if len(blk) > 3072 {
					blk = blk[:3072]
				}
			}

			lpSeg := extractDelimitedSegment(blk, "lp{{", "}}")
			if lpSeg == "" {
				lpSeg = blk
			}
			mIf := reIfAny.FindStringSubmatch(lpSeg)
			if mIf == nil {
				continue
			}
			ifName := mIf[1]

			netID := ""
			if mID := reNetAgentID.FindStringSubmatch(blk); mID != nil {
				netID = mID[1]
			}

			niSeg := extractDelimitedSegment(blk, "ni{", "}")
			ncSeg := extractDelimitedSegment(blk, "nc{[", "]}")
			if ncSeg == "" {
				ncSeg = extractDelimitedSegment(blk, "nc{", "}")
			}

			// Parse exact token sets for Transports (| separated) and Capabilities (& separated)
			// so NOT_SUSPENDED never matches SUSPENDED and NOT_VPN never matches VPN!
			transports := map[string]bool{}
			if mt := reTransportsList.FindStringSubmatch(ncSeg); mt != nil {
				for _, tok := range strings.Split(mt[1], "|") {
					if tok != "" {
						transports[tok] = true
					}
				}
			} else if mt := reTransportsList.FindStringSubmatch(blk); mt != nil {
				for _, tok := range strings.Split(mt[1], "|") {
					if tok != "" {
						transports[tok] = true
					}
				}
			}

			caps := map[string]bool{}
			if mc := reCapsList.FindStringSubmatch(ncSeg); mc != nil {
				for _, tok := range strings.Split(mc[1], "&") {
					if tok != "" {
						caps[tok] = true
					}
				}
			} else if mc := reCapsList.FindStringSubmatch(blk); mc != nil {
				for _, tok := range strings.Split(mc[1], "&") {
					if tok != "" {
						caps[tok] = true
					}
				}
			}

			hasInternet := caps["INTERNET"]
			isNotRestricted := caps["NOT_RESTRICTED"]
			isValidated := caps["VALIDATED"]
			isCellular := transports["CELLULAR"]
			isWifi := transports["WIFI"]
			isVpn := transports["VPN"] || strings.HasPrefix(ifName, "tun") || strings.HasPrefix(ifName, "wg")
			isSuspended := (niSeg != "" && strings.Contains(niSeg, "SUSPENDED")) ||
				(len(caps) > 0 && !caps["NOT_SUSPENDED"] && strings.Contains(ncSeg, "SUSPENDED"))
			niSearch := niSeg
			if niSearch == "" {
				niSearch = blk
			}
			isDisconnected := strings.Contains(niSearch, "DISCONNECTED") || isSuspended
			isConnected := !isDisconnected && (strings.Contains(niSearch, "CONNECTED/CONNECTED") || strings.Contains(niSearch, "state: CONNECTED") || reWordConnected.MatchString(niSearch))
			isActiveDef := activeNetID != "" && netID == activeNetID
			lpDNS := parseDnsAddressesFromLP(lpSeg)

			// Track active physical default outbound interface (ignore VPN tun0 so real physical rate shows)
			if hasInternet && isConnected && !isDisconnected && !isVpn {
				dScore := 100
				if isActiveDef {
					dScore += 200
				}
				if isWifi {
					dScore += 30
				} else if isCellular {
					dScore += 15
				}
				if isValidated {
					dScore += 10
				}
				if isNotRestricted {
					dScore += 10
				}
				if dScore > bestDefScore {
					bestDefScore = dScore
					defaultIface = ifName
					bestDefDNS = lpDNS
				}
			}

			if !strings.HasPrefix(ifName, "rmnet_data") {
				continue
			}
			rm, ok := byName[ifName]
			if !ok {
				rm = rmnetInfo{Name: ifName, Up: isConnected}
			}
			// Fallback: extract IPv4/IPv6 from dumpsys LinkAddresses if net.Interfaces() missed them
			if rm.IPv4 == "" || rm.IPv6 == "" {
				if idxLA := strings.Index(lpSeg, "LinkAddresses:"); idxLA >= 0 {
					laSeg := lpSeg[idxLA:]
					if endLA := strings.IndexByte(laSeg, ']'); endLA > 0 {
						laSeg = laSeg[:endLA+1]
					} else if len(laSeg) > 256 {
						laSeg = laSeg[:256]
					}
					for _, tok := range strings.FieldsFunc(laSeg, func(r rune) bool {
						return r == ' ' || r == ',' || r == '[' || r == ']' || r == '\t' || r == '\n'
					}) {
						if !strings.Contains(tok, "/") {
							continue
						}
						ipPart := strings.SplitN(tok, "/", 2)[0]
						ip := net.ParseIP(ipPart)
						if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
							continue
						}
						if ip4 := ip.To4(); ip4 != nil {
							if rm.IPv4 == "" {
								rm.IPv4 = ip4.String()
							}
						} else if ip.To16() != nil && rm.IPv6 == "" {
							rm.IPv6 = ip.String()
						}
					}
				}
			}
			if rm.IPv4 == "" && rm.IPv6 == "" && !(hasInternet && isConnected && !isDisconnected) {
				continue
			}
			isImsOrAux := !hasInternet && (caps["IMS"] || caps["EIMS"] || caps["XCAP"] || caps["FOTA"] || caps["MMS"])

			score := 0
			if isActiveDef {
				score += 50
			}
			if isCellular {
				score += 20
			}
			if hasInternet {
				score += 100
			}
			if isNotRestricted {
				score += 15
			}
			if isValidated {
				score += 10
			}
			if isConnected && !isDisconnected {
				score += 15
			} else if isDisconnected {
				score -= 60
			}
			if isImsOrAux {
				score -= 100
			}
			if rm.IPv4 != "" {
				score += 5
			}
			if rm.RxBytes+rm.TxBytes > 0 {
				score += 5
			}

			blkApn := ""
			if hasInternet && !isImsOrAux {
				if ma := reApn.FindStringSubmatch(niSearch); ma != nil && ma[1] != "none" && !strings.EqualFold(ma[1], "ims") {
					blkApn = ma[1]
				}
			}
			if bestCell == nil || score > bestCell.score || (score == bestCell.score && (rm.RxBytes+rm.TxBytes) > (bestCell.rm.RxBytes+bestCell.rm.TxBytes)) {
				bestCell = &cellCand{rm: rm, apn: blkApn, dns: lpDNS, score: score}
			}
		}
		if bestCell != nil && bestCell.score >= 100 {
			if defaultIface == "" {
				defaultIface = bestCell.rm.Name
			}
			dns := bestCell.dns
			if len(dns) == 0 {
				dns = bestDefDNS
			}
			return bestCell.rm.Name, bestCell.rm.IPv4, bestCell.rm.IPv6, bestCell.apn, defaultIface, dns
		}
		// If defaultIface is already a confirmed CELLULAR INTERNET rmnet_data* interface, use it directly.
		if strings.HasPrefix(defaultIface, "rmnet_data") {
			rm := byName[defaultIface]
			return defaultIface, rm.IPv4, rm.IPv6, "", defaultIface, bestDefDNS
		}
		// dumpsys connectivity returned live NetworkAgentInfos and found NO active CELLULAR INTERNET agent
		// (e.g. mobile data is off or only VoLTE IMS exists): do NOT mistakenly pick an idle IMS rmnet_data*.
		if len(parts) > 1 {
			return "", "", "", "", defaultIface, bestDefDNS
		}
	}

	// If Wi-Fi is active and no CELLULAR INTERNET agent exists, do NOT mistakenly pick an idle IMS rmnet_data* as active cellular!
	if defaultIface != "" && !strings.HasPrefix(defaultIface, "rmnet_data") {
		return "", "", "", "", defaultIface, bestDefDNS
	}

	// Fallback when dumpsys connectivity failed or omitted blocks: pick UP rmnet_data* with global IPv4 & highest traffic.
	pickBest := func(pred func(rmnetInfo) bool) (rmnetInfo, bool) {
		var chosen rmnetInfo
		found := false
		for _, r := range rmnets {
			if !pred(r) {
				continue
			}
			if !found || (r.RxBytes+r.TxBytes) > (chosen.RxBytes+chosen.TxBytes) {
				chosen = r
				found = true
			}
		}
		return chosen, found
	}
	if r, ok := pickBest(func(r rmnetInfo) bool { return r.Up && r.IPv4 != "" && r.IPv6 != "" }); ok {
		return r.Name, r.IPv4, r.IPv6, "", r.Name, nil
	}
	if r, ok := pickBest(func(r rmnetInfo) bool { return r.Up && r.IPv4 != "" }); ok {
		return r.Name, r.IPv4, r.IPv6, "", r.Name, nil
	}
	if r, ok := pickBest(func(r rmnetInfo) bool { return r.Up && r.IPv6 != "" && (r.RxBytes+r.TxBytes) > 0 }); ok {
		return r.Name, r.IPv4, r.IPv6, "", r.Name, nil
	}
	return "", "", "", "", defaultIface, bestDefDNS
}

func parseConnectivityRoutes(out string, rmnets []rmnetInfo) (cellIface, ipv4, ipv6, apn, defaultIface string) {
	cellIface, ipv4, ipv6, apn, defaultIface, _ = parseConnectivityRoutesFull(out, rmnets)
	return
}

func parseActiveCellularFromConnectivity(out string, rmnets []rmnetInfo) (iface, ipv4, ipv6, apn string) {
	iface, ipv4, ipv6, apn, _, _ = parseConnectivityRoutesFull(out, rmnets)
	return
}

func detectActiveCellular(rmnets []rmnetInfo) (iface, ipv4, ipv6, apn string) {
	rc, out, _ := runAndroidCmd(3*time.Second, "/system/bin/dumpsys", "connectivity")
	if rc != 0 {
		out = ""
	}
	iface, ipv4, ipv6, apn, _, _ = parseConnectivityRoutesFull(out, rmnets)
	return
}

func detectActiveCellularWithDefault(rmnets []rmnetInfo) (cellIface, ipv4, ipv6, apn, defaultIface string, activeDNS []string) {
	rc, out, _ := runAndroidCmd(3*time.Second, "/system/bin/dumpsys", "connectivity")
	if rc != 0 {
		out = ""
	}
	return parseConnectivityRoutesFull(out, rmnets)
}

type isubSlotInfo struct {
	SubID       int
	Slot        int
	HomePLMN    string
	DataRoaming *bool
	CarrierName string
	DisplayName string
	CountryISO  string
}

type isubSnapshot struct {
	ActiveDataSubID  int
	DefaultDataSubID int
	DefaultSmsSubID  int
	SlotSubID        [2]int
	Slots            [2]*isubSlotInfo
	BySub            map[int]*isubSlotInfo
}

var (
	reIsubLogicalSlot = regexp.MustCompile(`Logical SIM slot\s+(\d+):\s*subId=(\d+)`)
	reIsubActiveData  = regexp.MustCompile(`(?i)\b(?:mActiveDataSubId|activeDataSubId)=(-?\d+)`)
	reIsubDefaultData = regexp.MustCompile(`(?i)\b(?:mDefaultDataSubId|defaultDataSubId)=(-?\d+)`)
	reIsubDefaultSms  = regexp.MustCompile(`(?i)\b(?:mDefaultSmsSubId|defaultSmsSubId)=(-?\d+)`)
	reIsubInfoLine    = regexp.MustCompile(`(?m)\[SubscriptionInfo(?:Internal)?:[^\r\n]+`)
	reIsubKVId        = regexp.MustCompile(`\bid=(\d+)`)
	reIsubKVSlot      = regexp.MustCompile(`\bsimSlotIndex=(-?\d+)`)
	reIsubKVMcc       = regexp.MustCompile(`\bmcc=(\d{3})\b`)
	reIsubKVMnc       = regexp.MustCompile(`\bmnc=(\d{2,3})\b`)
	reIsubKVRoam      = regexp.MustCompile(`\bdataRoaming=(\d+)`)
	reIsubKVCarrier   = regexp.MustCompile(`\bcarrierName=([^\s\]]+)`)
	reIsubKVDisplay   = regexp.MustCompile(`\bdisplayName=([^\s\]]+)`)
	reIsubKVCountry   = regexp.MustCompile(`\bcountryIso=([a-zA-Z]{2})`)
)

// parseDumpsysIsub parses Android `dumpsys isub` output into authoritative per-slot
// subscription IDs, active data subscription, home MCC+MNC, and dataRoaming flags.
func parseDumpsysIsub(raw string) isubSnapshot {
	snap := isubSnapshot{
		BySub: map[int]*isubSlotInfo{},
	}
	if raw == "" {
		return snap
	}
	for _, m := range reIsubLogicalSlot.FindAllStringSubmatch(raw, -1) {
		slot, e1 := strconv.Atoi(m[1])
		subID, e2 := strconv.Atoi(m[2])
		if e1 == nil && e2 == nil && (slot == 0 || slot == 1) && subID > 0 {
			snap.SlotSubID[slot] = subID
		}
	}
	if m := reIsubActiveData.FindStringSubmatch(raw); m != nil {
		if v, err := strconv.Atoi(m[1]); err == nil && v > 0 {
			snap.ActiveDataSubID = v
		}
	}
	if m := reIsubDefaultData.FindStringSubmatch(raw); m != nil {
		if v, err := strconv.Atoi(m[1]); err == nil && v > 0 {
			snap.DefaultDataSubID = v
		}
	}
	if m := reIsubDefaultSms.FindStringSubmatch(raw); m != nil {
		if v, err := strconv.Atoi(m[1]); err == nil && v > 0 {
			snap.DefaultSmsSubID = v
		}
	}
	for _, blk := range reIsubInfoLine.FindAllString(raw, -1) {
		mID := reIsubKVId.FindStringSubmatch(blk)
		mSlot := reIsubKVSlot.FindStringSubmatch(blk)
		if mID == nil || mSlot == nil {
			continue
		}
		subID, e1 := strconv.Atoi(mID[1])
		slot, e2 := strconv.Atoi(mSlot[1])
		if e1 != nil || e2 != nil || subID <= 0 {
			continue
		}
		info := &isubSlotInfo{SubID: subID, Slot: slot}
		if mcc := reIsubKVMcc.FindStringSubmatch(blk); mcc != nil {
			if mnc := reIsubKVMnc.FindStringSubmatch(blk); mnc != nil {
				info.HomePLMN = mcc[1] + mnc[1]
			}
		}
		if mr := reIsubKVRoam.FindStringSubmatch(blk); mr != nil {
			v := (mr[1] == "1")
			info.DataRoaming = &v
		}
		if mc := reIsubKVCarrier.FindStringSubmatch(blk); mc != nil {
			info.CarrierName = mc[1]
		}
		if md := reIsubKVDisplay.FindStringSubmatch(blk); md != nil {
			info.DisplayName = md[1]
		}
		if mci := reIsubKVCountry.FindStringSubmatch(blk); mci != nil {
			info.CountryISO = strings.ToLower(mci[1])
		}
		snap.BySub[subID] = info
		if (slot == 0 || slot == 1) && (snap.Slots[slot] == nil || snap.SlotSubID[slot] == subID) {
			snap.Slots[slot] = info
			if snap.SlotSubID[slot] == 0 {
				snap.SlotSubID[slot] = subID
			}
		}
	}
	return snap
}

func readDumpsysIsub() isubSnapshot {
	rc, out, _ := runAndroidCmd(3*time.Second, "/system/bin/dumpsys", "isub")
	if rc != 0 {
		return isubSnapshot{BySub: map[int]*isubSlotInfo{}}
	}
	return parseDumpsysIsub(out)
}

// pickBestAndroidDB selects the real populated SQLite database among Android CE (/data/data)
// and DE (/data/user_de/0) candidates by preferring the largest existing DB (+ WAL size).
// HyperOS / Android 15-17 often leave a 4 KiB empty placeholder under user_de while storing
// real SMS/telephony data under /data/data (or vice versa).
func pickBestAndroidDB(candidates []string, fallback string) string {
	bestPath := ""
	var bestSize int64 = -1
	for _, p := range candidates {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			continue
		}
		sz := st.Size()
		if wst, werr := os.Stat(p + "-wal"); werr == nil && !wst.IsDir() {
			sz += wst.Size()
		}
		if bestPath == "" || sz > bestSize {
			bestPath = p
			bestSize = sz
		}
	}
	if bestPath != "" {
		return bestPath
	}
	return fallback
}

func telephonyDBPath() string {
	return pickBestAndroidDB([]string{
		"/data/user_de/0/com.android.providers.telephony/databases/telephony.db",
		"/data/data/com.android.providers.telephony/databases/telephony.db",
	}, "/data/user_de/0/com.android.providers.telephony/databases/telephony.db")
}

type simDBEntry struct {
	SubID  int
	Slot   int
	ICCID  string
	IMSI   string
	Number string
	Name   string
}

func readSimInfoFromDB(baseDir string) (bySlot [2]*simDBEntry, bySub map[int]simDBEntry) {
	bySub = map[int]simDBEntry{}
	dbPath := telephonyDBPath()
	rows, err := runContainerSQLiteJSON(baseDir, dbPath,
		"SELECT _id, sim_id, icc_id, imsi, number, display_name FROM siminfo WHERE sim_id IN (0, 1) ORDER BY sim_id ASC, _id DESC LIMIT 8;")
	if err != nil {
		rows, err = runContainerSQLiteJSON(baseDir, dbPath,
			"SELECT _id, sim_id, icc_id, number, display_name FROM siminfo WHERE sim_id IN (0, 1) ORDER BY sim_id ASC, _id DESC LIMIT 8;")
		if err != nil {
			return bySlot, bySub
		}
	}
	for _, r := range rows {
		subID := jsonInt(r["_id"], -1)
		slot := jsonInt(r["sim_id"], -1)
		if subID >= 0 && (slot == 0 || slot == 1) {
			e := simDBEntry{
				SubID:  subID,
				Slot:   slot,
				ICCID:  jsonStr(r["icc_id"]),
				IMSI:   jsonStr(r["imsi"]),
				Number: jsonStr(r["number"]),
				Name:   jsonStr(r["display_name"]),
			}
			bySub[subID] = e
			// Rows are ordered by _id DESC per slot: keep the newest row per physical slot deterministically.
			if bySlot[slot] == nil {
				cp := e
				bySlot[slot] = &cp
			}
		}
	}
	return bySlot, bySub
}

func readAirplaneModeOn() bool {
	if rc, out, _ := runAndroidCmd(2*time.Second, "/system/bin/settings", "get", "global", "airplane_mode_on"); rc == 0 {
		s := strings.TrimSpace(out)
		if s == "1" {
			return true
		}
		if s == "0" {
			return false
		}
	}
	return getprop("persist.radio.airplane_mode_on") == "1"
}

// readMobileDataSetting resolves Android / HyperOS mobile_data setting.
// HyperOS uses 0-based slot keys (mobile_data0 / mobile_data1) whereas AOSP uses mobile_data<subID>.
func readMobileDataSetting(activeSlot, subID int) (enabled bool, found bool) {
	// Detect HyperOS 0-based slot convention first: if mobile_data0 is explicitly "0" or "1",
	// mobile_data<slot> is authoritative for slot 0 and slot 1.
	if rc, out0, _ := runAndroidCmd(2*time.Second, "/system/bin/settings", "get", "global", "mobile_data0"); rc == 0 {
		v0 := strings.TrimSpace(out0)
		if v0 == "0" || v0 == "1" {
			if activeSlot == 0 {
				return v0 == "1", true
			}
			if rc1, out1, _ := runAndroidCmd(2*time.Second, "/system/bin/settings", "get", "global", fmt.Sprintf("mobile_data%d", activeSlot)); rc1 == 0 {
				if v1 := strings.TrimSpace(out1); v1 == "0" || v1 == "1" {
					return v1 == "1", true
				}
			}
		}
	}
	if subID > 0 {
		if rc, mdOut, _ := runAndroidCmd(2*time.Second, "/system/bin/settings", "get", "global", fmt.Sprintf("mobile_data%d", subID)); rc == 0 {
			if v := strings.TrimSpace(mdOut); v == "0" || v == "1" {
				return v == "1", true
			}
		}
	}
	if rc, mdOut, _ := runAndroidCmd(2*time.Second, "/system/bin/settings", "get", "global", "mobile_data"); rc == 0 {
		if v := strings.TrimSpace(mdOut); v == "0" || v == "1" {
			return v == "1", true
		}
	}
	return true, false
}

var (
	lastDataConnected bool
	lastDataSlot      = -1
)

func readAndroidModemSnap(baseDir string, force bool) *androidModemSnap {
	modemMu.Lock()
	if !force && modemCache != nil && time.Since(modemCacheAt) < modemCacheTTL {
		cp := *modemCache
		modemMu.Unlock()
		return &cp
	}
	modemMu.Unlock()

	fwModel := ""
	if plat := strings.ToUpper(getprop("ro.board.platform")); plat != "" {
		if plat == "SUN" || strings.Contains(plat, "8750") {
			fwModel = "Snapdragon X80 (SM8750)"
		} else {
			fwModel = "Qualcomm " + plat
		}
	}
	if fwModel == "" {
		fwModel = nonEmpty(getprop("ro.baseband"), "Snapdragon Modem")
	}
	fwRev := getprop("gsm.version.baseband")
	if idx := strings.IndexByte(fwRev, ','); idx > 0 {
		fwRev = strings.TrimSpace(fwRev[:idx])
	}
	if fwRev == "" {
		fwRev = getprop("ro.build.version.incremental")
	}

	snap := &androidModemSnap{
		TS:           time.Now().Unix(),
		ActiveSlot:   0,
		RadioPowered: !readAirplaneModeOn(),
		FWModel:      fwModel,
		FWRevision:   fwRev,
		IMEIs:        []any{nil, nil},
	}

	// SIM states from gsm.sim.state ("LOADED,LOADED" / "ABSENT,LOADED" etc.)
	simStates := strings.Split(getprop("gsm.sim.state"), ",")
	opAlphas := strings.Split(getprop("gsm.operator.alpha"), ",")
	opNums := strings.Split(getprop("gsm.operator.numeric"), ",")

	rc, regOut, _ := runAndroidCmd(4*time.Second, "/system/bin/dumpsys", "telephony.registry")
	if rc == 0 {
		snap.Phones = parseTelephonyRegistry(regOut)
	} else {
		snap.Phones[0].Slot = 0
		snap.Phones[1].Slot = 1
	}

	// 1. Authoritative slot <-> subId, HomePLMN, dataRoaming & activeDataSubId from `dumpsys isub`
	isub := readDumpsysIsub()
	for slot := 0; slot < 2; slot++ {
		p := &snap.Phones[slot]
		if isub.SlotSubID[slot] > 0 {
			p.SubID = isub.SlotSubID[slot]
		}
		if info := isub.Slots[slot]; info != nil {
			if info.SubID > 0 {
				p.SubID = info.SubID
			}
			if info.HomePLMN != "" {
				p.HomePLMN = info.HomePLMN
			}
			if info.DataRoaming != nil {
				v := *info.DataRoaming
				p.DataRoamingCfg = &v
			}
			if p.Operator == "" && info.CarrierName != "" {
				p.Operator = info.CarrierName
			}
		}
	}

	// 2. Merge SIM identity details from telephony.db siminfo (only fill missing SubID, never overwrite isub)
	bySlot, bySub := readSimInfoFromDB(baseDir)
	for slot := 0; slot < 2; slot++ {
		if info := bySlot[slot]; info != nil {
			p := &snap.Phones[slot]
			if p.SubID <= 0 {
				p.SubID = info.SubID
			}
			if info.ICCID != "" {
				p.ICCID = info.ICCID
			}
			if info.IMSI != "" {
				p.IMSI = info.IMSI
			}
			if info.Number != "" {
				p.MSISDN = info.Number
			}
		}
	}

	for s := 0; s < 2; s++ {
		p := &snap.Phones[s]
		if s < len(simStates) {
			st := strings.ToUpper(strings.TrimSpace(simStates[s]))
			switch st {
			case "LOADED", "READY":
				p.SimState = "ready"
			case "PUK_REQUIRED":
				p.SimState = "puk_locked"
			case "PIN_REQUIRED", "NETWORK_LOCKED":
				p.SimState = "locked"
			case "ABSENT", "NOT_READY":
				if p.SimState == "unknown" || st == "ABSENT" {
					p.SimState = "absent"
				}
			}
		}
		if p.Operator == "" && s < len(opAlphas) {
			p.Operator = strings.TrimSpace(opAlphas[s])
		}
		if p.PLMN == "" && s < len(opNums) {
			p.PLMN = strings.TrimSpace(opNums[s])
		}
		// Fill ICCID / IMSI / MSISDN via native QMI UIM (0x0B) & DMS (0x0024) when DB is empty
		if p.SimState != "absent" && (p.ICCID == "" || p.IMSI == "" || p.MSISDN == "") {
			qi := queryQmiSimIdent(s)
			if p.ICCID == "" && qi.ICCID != "" {
				p.ICCID = qi.ICCID
			}
			if p.IMSI == "" && qi.IMSI != "" {
				p.IMSI = qi.IMSI
			}
			if p.MSISDN == "" && qi.MSISDN != "" {
				p.MSISDN = qi.MSISDN
			}
		}
	}

	// Determine active data slot: prefer live DataConnState==2, then authoritative isub activeDataSubId/defaultDataSubId, then global settings
	activeFound := false
	for s := 0; s < 2; s++ {
		if snap.Phones[s].DataConnState == 2 {
			snap.ActiveSlot = s
			activeFound = true
			break
		}
	}
	if !activeFound {
		for _, wantSub := range []int{isub.ActiveDataSubID, isub.DefaultDataSubID} {
			if wantSub <= 0 {
				continue
			}
			for s := 0; s < 2; s++ {
				if snap.Phones[s].SubID == wantSub {
					snap.ActiveSlot = s
					activeFound = true
					break
				}
			}
			if activeFound {
				break
			}
		}
	}
	if !activeFound {
		for _, key := range []string{"multi_sim_data_call", "multi_sim_data_call_subscription"} {
			if rc2, subOut, _ := runAndroidCmd(2*time.Second, "/system/bin/settings", "get", "global", key); rc2 == 0 {
				if subID, err := strconv.Atoi(strings.TrimSpace(subOut)); err == nil {
					if info, ok := isub.BySub[subID]; ok && (info.Slot == 0 || info.Slot == 1) {
						snap.ActiveSlot = info.Slot
						activeFound = true
						break
					}
					if info, ok := bySub[subID]; ok {
						snap.ActiveSlot = info.Slot
						activeFound = true
						break
					}
				}
			}
		}
	}

	// Mobile data enabled setting: HyperOS uses mobile_data0/mobile_data1 (0-based slot), AOSP uses mobile_data<subID>.
	snap.DataEnabled = true
	if en, ok := readMobileDataSetting(snap.ActiveSlot, snap.Phones[snap.ActiveSlot].SubID); ok {
		snap.DataEnabled = en
	}

	rmnets := scanRmnetIfaces()
	iface, ip4, ip6, apn, defIface, connDNS := detectActiveCellularWithDefault(rmnets)
	snap.DefaultIface = defIface
	if len(connDNS) > 0 {
		snap.DataDNS = connDNS
	} else {
		snap.DataDNS = detectAndroidDNS()
	}
	if iface == "" && strings.HasPrefix(defIface, "rmnet_data") {
		iface = defIface
		for _, r := range rmnets {
			if r.Name == defIface {
				ip4, ip6 = r.IPv4, r.IPv6
				break
			}
		}
	}
	// Ground-truth override: parseConnectivityRoutesFull already excludes VoLTE IMS/XCAP/FOTA agents.
	// If Android ConnectivityService reports a live CELLULAR INTERNET rmnet_data* interface or
	// Telephony reports DataConnState==2 (CONNECTED) while radio is powered, mobile data IS enabled.
	if snap.RadioPowered && (iface != "" || strings.HasPrefix(defIface, "rmnet_data") || snap.Phones[snap.ActiveSlot].DataConnState == 2) {
		snap.DataEnabled = true
	}

	if !snap.DataEnabled || !snap.RadioPowered {
		// Never treat an idle VoLTE IMS rmnet interface as active internet data when mobile data or radio is off!
		snap.DataIface = ""
		snap.DataAPN = ""
		snap.DataState = "disabled"
	} else {
		snap.DataIface = iface
		snap.DataAPN = apn
		if iface != "" && (ip4 != "" || ip6 != "" || defIface == iface) {
			snap.DataState = "connected"
		} else if snap.Phones[snap.ActiveSlot].DataConnState == 2 && iface != "" {
			snap.DataState = "connected"
		} else {
			snap.DataState = "disconnected"
		}
		snap.Phones[snap.ActiveSlot].Iface = iface
		snap.Phones[snap.ActiveSlot].IPv4 = ip4
		snap.Phones[snap.ActiveSlot].IPv6 = ip6
	}

	// Populate dual-SIM IMEIs (cached: QMI DMS 0x0025 primary + Xiaomi/Android fallbacks)
	imeis := readAndroidIMEIs()
	for s := 0; s < 2; s++ {
		if imeis[s] != "" {
			snap.Phones[s].IMEI = imeis[s]
			snap.IMEIs[s] = imeis[s]
		}
	}

	modemMu.Lock()
	nowConnected := snap.DataState == "connected"
	if nowConnected {
		if !lastDataConnected || lastDataSlot != snap.ActiveSlot || dataSinceEpoch == 0 {
			dataSinceEpoch = snap.TS
		}
	} else {
		dataSinceEpoch = 0
	}
	lastDataConnected = nowConnected
	lastDataSlot = snap.ActiveSlot
	modemCache = snap
	modemCacheAt = time.Now()
	modemMu.Unlock()
	return snap
}

func isValidIMEI(s string) bool {
	if len(s) != 15 {
		return false
	}
	for i := 0; i < 15; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	// Reject trivial all-zeros or all-same digits
	same := true
	for i := 1; i < 15; i++ {
		if s[i] != s[0] {
			same = false
			break
		}
	}
	if same {
		return false
	}
	// Standard 15-digit Luhn check
	sum := 0
	for i := 0; i < 15; i++ {
		d := int(s[i] - '0')
		if i%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

func parseParcelStringDigits(raw string) string {
	var b strings.Builder
	for _, ln := range strings.Split(raw, "\n") {
		i := strings.IndexByte(ln, '\'')
		j := strings.LastIndexByte(ln, '\'')
		if i < 0 || j <= i {
			continue
		}
		for _, ch := range ln[i+1 : j] {
			if ch >= '0' && ch <= '9' {
				b.WriteRune(ch)
			}
		}
	}
	s := b.String()
	if len(s) >= 15 {
		for off := 0; off+15 <= len(s); off++ {
			cand := s[off : off+15]
			if isValidIMEI(cand) {
				return cand
			}
		}
	}
	return ""
}

func readAndroidIMEIs() [2]string {
	qmiIMEIMu.Lock()
	if qmiIMEILoaded {
		bothPresent := qmiIMEICache[0] != "" && qmiIMEICache[1] != ""
		partialFresh := (qmiIMEICache[0] != "" || qmiIMEICache[1] != "") && time.Since(qmiIMEICacheAt) < 60*time.Second
		if bothPresent || partialFresh {
			out := qmiIMEICache
			qmiIMEIMu.Unlock()
			return out
		}
	}
	qmiIMEIMu.Unlock()

	var out [2]string
	// 1. Primary: native QMI DMS GetDeviceIds (0x0025) over AF_QIPCRTR
	if q, err := queryQmiIMEIs(); err == nil {
		for s := 0; s < 2; s++ {
			if isValidIMEI(q[s]) {
				out[s] = q[s]
			}
		}
	}

	// 2. Fallback: Xiaomi / Qualcomm system properties
	propKeys := [2][]string{
		{"ro.ril.oem.imei1", "ro.ril.oem.imei", "persist.radio.imei1", "persist.radio.imei", "ril.gsm.imei1", "ro.ril.miui.imei0"},
		{"ro.ril.oem.imei2", "persist.radio.imei2", "ril.gsm.imei2", "ro.ril.miui.imei1"},
	}
	for s := 0; s < 2; s++ {
		if out[s] != "" {
			continue
		}
		for _, k := range propKeys[s] {
			v := strings.TrimSpace(getprop(k))
			if strings.Contains(v, ",") {
				parts := strings.Split(v, ",")
				if s < len(parts) && isValidIMEI(strings.TrimSpace(parts[s])) {
					out[s] = strings.TrimSpace(parts[s])
					break
				}
			} else if isValidIMEI(v) {
				out[s] = v
				break
			}
		}
	}

	// 3. Fallback: dumpsys iphonesubinfo (fast, root-readable on HyperOS)
	if out[0] == "" || out[1] == "" {
		rc, txt, _ := runAndroidCmd(3*time.Second, "/system/bin/dumpsys", "iphonesubinfo")
		if rc == 0 {
			re15 := reImei15Digits
			seen := map[string]bool{}
			if out[0] != "" {
				seen[out[0]] = true
			}
			if out[1] != "" {
				seen[out[1]] = true
			}
			var found []string
			for _, m := range re15.FindAllStringSubmatch(txt, -1) {
				cand := m[1]
				if isValidIMEI(cand) && !seen[cand] {
					seen[cand] = true
					found = append(found, cand)
				}
			}
			fi := 0
			for s := 0; s < 2 && fi < len(found); s++ {
				if out[s] == "" {
					out[s] = found[fi]
					fi++
				}
			}
		}
	}

	// 4. Fallback: service call iphonesubinfo (getImeiForSlot tx codes across Android 14-17)
	if out[0] == "" || out[1] == "" {
		for s := 0; s < 2; s++ {
			if out[s] != "" {
				continue
			}
			for _, code := range []string{"4", "3", "1"} {
				var rc int
				var txt string
				if code == "1" && s == 0 {
					rc, txt, _ = runAndroidCmd(2*time.Second, "/system/bin/service", "call", "iphonesubinfo", code, "s16", "com.android.shell")
				} else {
					rc, txt, _ = runAndroidCmd(2*time.Second, "/system/bin/service", "call", "iphonesubinfo", code, "i32", strconv.Itoa(s), "s16", "com.android.shell")
				}
				if rc == 0 {
					if imei := parseParcelStringDigits(txt); imei != "" && imei != out[1-s] {
						out[s] = imei
						break
					}
				}
			}
		}
	}

	qmiIMEIMu.Lock()
	if out[0] != "" || out[1] != "" {
		qmiIMEICache = out
		qmiIMEILoaded = true
		qmiIMEICacheAt = time.Now()
	}
	qmiIMEIMu.Unlock()
	return out
}

func invalidateModemCache() {
	modemMu.Lock()
	modemCache = nil
	modemMu.Unlock()
	qmiCacheMu.Lock()
	qmiLiveCache = map[int]qmiLiveCacheEntry{}
	qmiIdentCache = map[int]qmiSimIdentCacheEntry{}
	qmiUimCacheOK = false
	qmiCacheMu.Unlock()
}

func (b *BridgeServer) handleDmailInfo(force bool) map[string]any {
	s := readAndroidModemSnap(b.baseDir, force)
	simStates := make([]map[string]any, 0, 2)
	for i := 0; i < 2; i++ {
		p := s.Phones[i]
		simStates = append(simStates, map[string]any{
			"slot":     i,
			"sim":      i + 1,
			"state":    p.SimState,
			"operator": emptyToNil(p.Operator),
			"plmn":     emptyToNil(p.PLMN),
			"active":   i == s.ActiveSlot,
		})
	}
	ap := s.Phones[s.ActiveSlot]
	return map[string]any{
		"ok":                true,
		"available":         true,
		"radio_powered":     s.RadioPowered,
		"active_slot":       s.ActiveSlot,
		"state":             ap.SimState,
		"operator":          emptyToNil(ap.Operator),
		"plmn":              emptyToNil(ap.PLMN),
		"data_enabled":      s.DataEnabled,
		"data_state":        s.DataState,
		"data_interface":    s.DataIface,
		"default_interface": emptyToNil(s.DefaultIface),
		"data_apn":          emptyToNil(s.DataAPN),
		"data_address":      emptyToNil(ap.IPv4),
		"data_dns":          s.DataDNS,
		"data_since":        dataSinceEpoch,
		"sim_states":        simStates,
		"imeis":             s.IMEIs,
		"ims":               "registered",
	}
}

func (b *BridgeServer) handleQmiStatus(slot int) map[string]any {
	s := readAndroidModemSnap(b.baseDir, false)
	p := s.Phones[slot]
	dmail := b.handleDmailInfo(false)

	var ql *qmiLiveStatus
	if p.SimState != "absent" && s.RadioPowered {
		ql = queryQmiLiveStatus(slot, false)
	}

	regCode := 4
	roaming := p.Roaming
	if ql != nil && ql.Serving.Valid && ql.Serving.HasRoaming && ql.Serving.Roaming {
		roaming = true
	}
	if p.DataReg == 0 || p.VoiceReg == 0 {
		if roaming {
			regCode = 5
		} else {
			regCode = 1
		}
	} else if p.DataReg == 2 || p.VoiceReg == 2 {
		regCode = 2
	}
	if ql != nil && ql.Serving.Valid {
		if ql.Serving.Registration == 1 {
			if roaming {
				regCode = 5
			} else {
				regCode = 1
			}
		} else if regCode == 4 {
			regCode = int(ql.Serving.Registration)
		}
	}

	// Merge carriers first so RAT classification strictly follows real measured carriers.
	carriers := p.Carriers
	nrCount := 0
	lteCount := 0
	var caSummary any
	if ql != nil && len(ql.Carriers) > 0 {
		carriers = ql.Carriers
		nrCount = ql.NrCACount
		if ql.CASummary != "" {
			caSummary = ql.CASummary
		}
	} else {
		for _, c := range carriers {
			if c["rat"] == "NR" {
				nrCount++
			}
		}
	}
	hasNRCarrier := false
	hasLTECarrier := false
	nrBwMHz := 0.0
	lteBwMHz := 0.0
	totalBwMHz := 0.0
	for _, c := range carriers {
		bw := 0.0
		if f, ok := c["bw_mhz"].(float64); ok && f > 0 {
			bw = f
		} else if bwI, ok := c["bw_mhz"].(int); ok && bwI > 0 {
			bw = float64(bwI)
		}
		if c["rat"] == "NR" {
			hasNRCarrier = true
			nrBwMHz += bw
		} else if c["rat"] == "LTE" {
			hasLTECarrier = true
			lteCount++
			lteBwMHz += bw
		}
		totalBwMHz += bw
	}
	if hasNRCarrier && nrCount == 0 {
		for _, c := range carriers {
			if c["rat"] == "NR" {
				nrCount++
			}
		}
	}

	qmiHasNRSignal := ql != nil && (ql.Signal.NrRSRP != nil || (ql.CellLoc.HasNR && ql.CellLoc.NrRSRP < 0 && ql.CellLoc.NrRSRP > -160))
	qmiServingHasNR := false
	qmiServingHasLTE := false
	qmiServingHas3G := false
	qmiServingHas2G := false
	if ql != nil && ql.Serving.Valid && ql.Serving.Registration == 1 {
		for _, r := range ql.Serving.Radios {
			switch r {
			case nasRadio5GNR:
				qmiServingHasNR = true
			case nasRadioLTE:
				qmiServingHasLTE = true
			case nasRadioUMTS, nasRadioTDSCDMA:
				qmiServingHas3G = true
			case nasRadioGSM:
				qmiServingHas2G = true
			}
		}
	}

	// Strict 3GPP RAT decision:
	// - Pure LTE (e.g. SIM2 LTE B3) NEVER shows 5G even if stale Telephony fields or EN-DC ULI exist.
	// - Genuine 5G NSA (LTE anchor + active NR SCG carrier / live NR RSRP) shows 5G NSA.
	// - Genuine 5G SA shows 5G SA; 5G-A is strictly SA multi-carrier NR-CA or SA NR_ADVANCED.
	tech := ""
	switch {
	case hasNRCarrier || qmiServingHasNR || qmiHasNRSignal:
		tech = "5G"
	case hasLTECarrier || qmiServingHasLTE:
		tech = "4G"
	case qmiServingHas3G:
		tech = "3G"
	case qmiServingHas2G:
		tech = "2G"
	case strings.Contains(p.Tech, "NR"):
		tech = "5G"
	case strings.Contains(p.Tech, "LTE"):
		tech = "4G"
	case strings.Contains(p.Tech, "UMTS") || strings.Contains(p.Tech, "HSPA"):
		tech = "3G"
	case strings.Contains(p.Tech, "GSM") || strings.Contains(p.Tech, "EDGE"):
		tech = "2G"
	}

	// Merge signal: prefer live QMI NAS 0x004F + 0x0043, fill missing fields from dumpsys telephony.registry.
	// Only attach fallback p.NrRSRP when NR is actually active (never let stale ssRsrp pollute pure LTE).
	nrActive := hasNRCarrier || qmiServingHasNR || qmiHasNRSignal || (tech == "5G")
	sig := map[string]any{}
	nrSig := map[string]any{}
	if nrActive {
		if ql != nil {
			if ql.Signal.NrRSRP != nil {
				nrSig["rsrp"] = *ql.Signal.NrRSRP
			} else if ql.CellLoc.HasNR && ql.CellLoc.NrRSRP < 0 && ql.CellLoc.NrRSRP > -160 {
				nrSig["rsrp"] = ql.CellLoc.NrRSRP
			}
			if ql.Signal.NrRSRQ != nil {
				nrSig["rsrq"] = *ql.Signal.NrRSRQ
			} else if ql.CellLoc.HasNR && ql.CellLoc.NrRSRQ <= 10 && ql.CellLoc.NrRSRQ >= -50 {
				nrSig["rsrq"] = ql.CellLoc.NrRSRQ
			}
			if ql.Signal.NrSINR != nil {
				nrSig["sinr"] = *ql.Signal.NrSINR
			} else if ql.CellLoc.HasNR && ql.CellLoc.NrSNR >= -30 && ql.CellLoc.NrSNR <= 50 {
				nrSig["sinr"] = ql.CellLoc.NrSNR
			}
		}
		if nrSig["rsrp"] == nil && p.NrRSRP != nil {
			nrSig["rsrp"] = *p.NrRSRP
		}
		if nrSig["rsrq"] == nil && p.NrRSRQ != nil {
			nrSig["rsrq"] = *p.NrRSRQ
		}
		if nrSig["sinr"] == nil && p.NrSINR != nil {
			nrSig["sinr"] = *p.NrSINR
		}
		if len(nrSig) > 0 {
			sig["nr"] = nrSig
		}
	}

	lteSig := map[string]any{}
	if ql != nil {
		if ql.Signal.LteRSRP != nil {
			lteSig["rsrp"] = *ql.Signal.LteRSRP
		}
		if ql.Signal.LteRSRQ != nil {
			lteSig["rsrq"] = *ql.Signal.LteRSRQ
		}
		if ql.Signal.LteSINR != nil {
			lteSig["sinr"] = *ql.Signal.LteSINR
		}
		if ql.Signal.LteRSSI != nil {
			lteSig["rssi"] = *ql.Signal.LteRSSI
		}
	}
	if lteSig["rsrp"] == nil && p.LteRSRP != nil {
		lteSig["rsrp"] = *p.LteRSRP
	}
	if lteSig["rsrq"] == nil && p.LteRSRQ != nil {
		lteSig["rsrq"] = *p.LteRSRQ
	}
	if lteSig["sinr"] == nil && p.LteSINR != nil {
		lteSig["sinr"] = *p.LteSINR
	}
	if lteSig["rssi"] == nil && p.LteRSSI != nil {
		lteSig["rssi"] = *p.LteRSSI
	}
	if len(lteSig) > 0 {
		sig["lte"] = lteSig
	}

	if caSummary == nil {
		if hasNRCarrier && !hasLTECarrier && nrCount >= 2 {
			if nrBwMHz > 0 {
				caSummary = fmt.Sprintf("%dCC NR-CA · %.0f MHz", nrCount, nrBwMHz)
			} else {
				caSummary = fmt.Sprintf("%dCC NR-CA", nrCount)
			}
		} else if hasNRCarrier && hasLTECarrier {
			if totalBwMHz > 0 {
				caSummary = fmt.Sprintf("EN-DC (%dNR+%dLTE) · %.0f MHz", nrCount, lteCount, totalBwMHz)
			} else {
				caSummary = fmt.Sprintf("EN-DC (%dNR+%dLTE)", nrCount, lteCount)
			}
		} else if lteCount >= 2 && !hasNRCarrier {
			if lteBwMHz > 0 {
				caSummary = fmt.Sprintf("%dCC LTE-CA · %.0f MHz", lteCount, lteBwMHz)
			} else {
				caSummary = fmt.Sprintf("%dCC LTE-CA", lteCount)
			}
		}
	}

	// Merge cell_location & neighbors
	cellLoc := map[string]any{}
	neighbors := make([]map[string]any, 0, len(p.Neighbors))
	if ql != nil && len(ql.CellLoc.Neighbors) > 0 {
		neighbors = append(neighbors, ql.CellLoc.Neighbors...)
	}
	seenNb := map[string]bool{}
	for _, n := range neighbors {
		seenNb[fmt.Sprintf("%v:%v:%v", n["rat"], n["arfcn"], n["pci"])] = true
	}
	for _, n := range p.Neighbors {
		k := fmt.Sprintf("%v:%v:%v", n["rat"], n["arfcn"], n["pci"])
		if !seenNb[k] {
			seenNb[k] = true
			neighbors = append(neighbors, n)
		}
	}
	if len(neighbors) > 0 {
		cellLoc["neighbors"] = neighbors
	}

	if nrActive && (hasNRCarrier || (ql != nil && ql.CellLoc.HasNR) || len(nrSig) > 0) {
		nrCl := map[string]any{}
		if ql != nil && ql.CellLoc.HasNR {
			if ql.CellLoc.NrARFCN > 0 {
				nrCl["arfcn"] = int(ql.CellLoc.NrARFCN)
			}
			nrCl["pci"] = int(ql.CellLoc.NrPCI)
			if ql.CellLoc.NrGCI > 0 {
				nrCl["gci"] = ql.CellLoc.NrGCI
			}
			if ql.CellLoc.NrRSRP < 0 && ql.CellLoc.NrRSRP > -160 {
				nrCl["rsrp"] = ql.CellLoc.NrRSRP
			}
			if ql.CellLoc.NrRSRQ <= 10 && ql.CellLoc.NrRSRQ >= -50 {
				nrCl["rsrq"] = ql.CellLoc.NrRSRQ
			}
			if ql.CellLoc.NrSNR >= -30 && ql.CellLoc.NrSNR <= 50 {
				nrCl["sinr"] = ql.CellLoc.NrSNR
			}
		}
		if nrCl["arfcn"] == nil && ql != nil && ql.SysInfo.HasNrARFCN {
			nrCl["arfcn"] = int(ql.SysInfo.NrARFCN)
		}
		if nrCl["arfcn"] == nil && p.ChannelNum > 0 && strings.Contains(p.Tech, "NR") {
			nrCl["arfcn"] = p.ChannelNum
		}
		if nrCl["pci"] == nil && ql != nil && ql.SysInfo.HasNrPCI {
			nrCl["pci"] = int(ql.SysInfo.NrPCI)
		}
		if nrCl["pci"] == nil && ql != nil && ql.Phy.HasPCI && (!ql.Phy.HasRadio || ql.Phy.Radio == nasRadio5GNR) {
			nrCl["pci"] = int(ql.Phy.PCI)
		}
		if nrCl["pci"] == nil && p.PCI != nil && (strings.Contains(p.Tech, "NR") || !hasLTECarrier) {
			nrCl["pci"] = *p.PCI
		}
		if nrCl["rsrp"] == nil && nrSig["rsrp"] != nil {
			nrCl["rsrp"] = nrSig["rsrp"]
		}
		if nrCl["rsrq"] == nil && nrSig["rsrq"] != nil {
			nrCl["rsrq"] = nrSig["rsrq"]
		}
		if nrCl["sinr"] == nil && nrSig["sinr"] != nil {
			nrCl["sinr"] = nrSig["sinr"]
		}
		if len(nrCl) > 0 {
			cellLoc["nr"] = nrCl
		}
	}
	if tech == "4G" || hasLTECarrier || len(lteSig) > 0 || (ql != nil && ql.CellLoc.HasLTE) {
		lteCl := map[string]any{}
		if ql != nil && ql.CellLoc.HasLTE {
			if ql.CellLoc.LteEARFCN > 0 {
				lteCl["earfcn"] = int(ql.CellLoc.LteEARFCN)
			}
			lteCl["pci"] = int(ql.CellLoc.LtePCI)
			if ql.CellLoc.LteGCI > 0 {
				lteCl["gci"] = int(ql.CellLoc.LteGCI)
			}
		}
		if lteCl["earfcn"] == nil && p.ChannelNum > 0 && strings.Contains(p.Tech, "LTE") {
			lteCl["earfcn"] = p.ChannelNum
		}
		if lteCl["pci"] == nil && p.PCI != nil && !hasNRCarrier {
			lteCl["pci"] = *p.PCI
		}
		if len(lteCl) > 0 {
			cellLoc["lte"] = lteCl
		}
	}

	plmn := p.PLMN
	if plmn == "" && ql != nil && ql.Serving.PLMN != "" {
		plmn = ql.Serving.PLMN
	}
	serving := map[string]any{
		"registration_code": regCode,
		"roaming":           roaming,
		"operator":          emptyToNil(p.Operator),
		"plmn":              emptyToNil(plmn),
		"technology":        emptyToNil(tech),
		"nr5g_state":        nil,
	}
	if ql != nil {
		if ql.SysInfo.HasNr5gAvail {
			serving["nr5g_avail"] = fmt.Sprintf("Some(%d)", ql.SysInfo.Nr5gAvail)
		}
		if ql.SysInfo.HasDcnrRestrict {
			serving["dcnr_restricted"] = fmt.Sprintf("Some(%d)", ql.SysInfo.DcnrRestrict)
		}
		if nrActive {
			if ql.CellLoc.HasNR && ql.CellLoc.NrTAC > 0 {
				serving["nr_tac"] = int(ql.CellLoc.NrTAC)
				serving["tac_hex"] = fmt.Sprintf("%x", ql.CellLoc.NrTAC)
			} else if ql.SysInfo.HasNrTAC && ql.SysInfo.NrTAC > 0 {
				serving["nr_tac"] = int(ql.SysInfo.NrTAC)
				serving["tac_hex"] = fmt.Sprintf("%x", ql.SysInfo.NrTAC)
			}
			if ql.CellLoc.HasNR && ql.CellLoc.NrGCI > 0 {
				serving["nr_cell_id"] = ql.CellLoc.NrGCI
				serving["cid_hex"] = fmt.Sprintf("%x", ql.CellLoc.NrGCI)
			} else if ql.SysInfo.HasNrCellID && ql.SysInfo.NrCellID > 0 {
				serving["nr_cell_id"] = int(ql.SysInfo.NrCellID)
				serving["cid_hex"] = fmt.Sprintf("%x", ql.SysInfo.NrCellID)
			}
		}
		if ql.CellLoc.HasLTE && ql.CellLoc.LteTAC > 0 {
			serving["lte_tac"] = int(ql.CellLoc.LteTAC)
			if serving["tac_hex"] == nil {
				serving["tac_hex"] = fmt.Sprintf("%x", ql.CellLoc.LteTAC)
			}
		} else if ql.SysInfo.HasLteTAC && ql.SysInfo.LteTAC > 0 {
			serving["lte_tac"] = int(ql.SysInfo.LteTAC)
			if serving["tac_hex"] == nil {
				serving["tac_hex"] = fmt.Sprintf("%x", ql.SysInfo.LteTAC)
			}
		} else if ql.Serving.LTETAC != nil {
			serving["lte_tac"] = int(*ql.Serving.LTETAC)
		}
		if ql.CellLoc.HasLTE && ql.CellLoc.LteGCI > 0 {
			serving["lte_cell_id"] = int(ql.CellLoc.LteGCI)
			if serving["cid_hex"] == nil {
				serving["cid_hex"] = fmt.Sprintf("%x", ql.CellLoc.LteGCI)
			}
		} else if ql.SysInfo.HasLteCellID && ql.SysInfo.LteCellID > 0 {
			serving["lte_cell_id"] = int(ql.SysInfo.LteCellID)
		}
	}
	if hasNRCarrier || (tech == "5G" && qmiHasNRSignal) {
		if hasLTECarrier {
			serving["nr5g_state"] = "NSA"
		} else {
			serving["nr5g_state"] = "SA"
		}
		if serving["nr5g_avail"] == nil {
			serving["nr5g_avail"] = "Some(1)"
		}
	}

	phy := map[string]any{}
	if ql != nil && ql.Phy.HasPCI {
		phy["pci"] = int(ql.Phy.PCI)
	} else if p.PCI != nil {
		phy["pci"] = *p.PCI
	}
	if ql != nil && ql.Phy.HasBW {
		if mhz, ok := qmiDlBandwidthMHz(ql.Phy.BWCode); ok {
			phy["bw_mhz"] = mhz
		}
	} else if len(p.BandwidthsKHz) > 0 {
		phy["bw_mhz"] = float64(p.BandwidthsKHz[0]) / 1000.0
	}
	if ql != nil && ql.Phy.HasRadio {
		switch ql.Phy.Radio {
		case nasRadio5GNR:
			phy["rat"] = "NR5G"
		case nasRadioLTE:
			phy["rat"] = "LTE"
		}
	} else if p.Tech != "" {
		phy["rat"] = p.Tech
	}

	// Per-slot RF power: combine global airplane mode with QMI UIM per-slot Powered state
	// so turning off a single SIM's radio updates cfun=0 instead of staying stuck at 1.
	cfun := 1
	if !s.RadioPowered {
		cfun = 0
	} else if uimSt, ok := queryQmiUimCardStatusCached(3 * time.Second); ok {
		if (uimSt[slot].Present || uimSt[slot].State == "POWER_DOWN") && !uimSt[slot].Powered {
			cfun = 0
		}
	}

	ident := map[string]any{
		"imei":          emptyToNil(p.IMEI),
		"imsi":          emptyToNil(p.IMSI),
		"iccid":         emptyToNil(p.ICCID),
		"msisdn":        emptyToNil(p.MSISDN),
		"msisdn_source": "android",
	}

	// Strict 3GPP rule: 5G-A ONLY applies to pure 5G SA (multi-carrier NR-CA or SA NR_ADVANCED).
	// NEVER set is_5ga on 5G NSA (EN-DC) or pure LTE-CA.
	is5ga := hasNRCarrier && !hasLTECarrier && (nrCount >= 2 || p.OverrideNetwork == "NR_ADVANCED")
	if is5ga && caSummary == nil {
		if nrCount >= 2 {
			caSummary = fmt.Sprintf("%dCC NR-CA", nrCount)
		} else {
			caSummary = "5G-A"
		}
	}

	var nrRRC, lteRRC any
	if ql != nil {
		if ql.NrRRCName != "" {
			nrRRC = ql.NrRRCName
		}
		if ql.LteRRCName != "" {
			lteRRC = ql.LteRRCName
		}
	}

	var totalBwAny any
	if hasNRCarrier && !hasLTECarrier && nrBwMHz > 0 {
		totalBwAny = nrBwMHz
	} else if hasLTECarrier && !hasNRCarrier && lteBwMHz > 0 {
		totalBwAny = lteBwMHz
	} else if totalBwMHz > 0 {
		totalBwAny = totalBwMHz
	}

	return map[string]any{
		"ok":            true,
		"ts":            s.TS,
		"slot":          slot,
		"sim_state":     p.SimState,
		"cfun":          cfun,
		"serving":       serving,
		"signal":        sig,
		"cell_location": cellLoc,
		"phy_channel":   phy,
		"carriers":      carriers,
		"nr_ca_count":   nrCount,
		"lte_ca_count":  lteCount,
		"total_bw_mhz":  totalBwAny,
		"ca_summary":    caSummary,
		"is_5ga":        is5ga,
		"nr_rrc":        nrRRC,
		"lte_rrc":       lteRRC,
		"wds": map[string]any{
			"apn": emptyToNil(s.DataAPN),
		},
		"firmware": map[string]any{
			"manufacturer": detectFirmwareManufacturer(),
			"model":        s.FWModel,
			"revision":     s.FWRevision,
			"sw_version":   s.FWRevision,
		},
		"ident": ident,
		"imeis": s.IMEIs,
		"dmail": map[string]any{
			"available":         true,
			"attached":          p.DataReg == 0 || (ql != nil && ql.Serving.PSAttach == 1),
			"active_slot":       s.ActiveSlot,
			"data_enabled":      s.DataEnabled,
			"data_state":        s.DataState,
			"data_interface":    s.DataIface,
			"default_interface": emptyToNil(s.DefaultIface),
			"data_apn":          emptyToNil(s.DataAPN),
			"data_dns":          s.DataDNS,
			"data_since":        dataSinceEpoch,
			"sim_states":        dmail["sim_states"],
		},
	}
}

func (b *BridgeServer) handleSimSlots() map[string]any {
	s := readAndroidModemSnap(b.baseDir, false)
	rmnets := scanRmnetIfaces()
	rmMap := map[string]rmnetInfo{}
	for _, r := range rmnets {
		rmMap[r.Name] = r
	}
	slots := make([]map[string]any, 0, 2)
	for i := 0; i < 2; i++ {
		dev := fmt.Sprintf("rmnet_data%d", i)
		if i == s.ActiveSlot && s.DataIface != "" {
			dev = s.DataIface
		}
		ri, ok := rmMap[dev]
		oper := "down"
		if ok && ri.Up {
			oper = "up"
		}
		slots = append(slots, map[string]any{
			"slot":          i,
			"sim":           i + 1,
			"device":        dev,
			"iface_present": ok,
			"operstate":     oper,
			"state":         s.Phones[i].SimState,
			"operator":      emptyToNil(s.Phones[i].Operator),
			"plmn":          emptyToNil(s.Phones[i].PLMN),
			"active":        i == s.ActiveSlot,
		})
	}
	return map[string]any{
		"ok":             true,
		"active_slot":    s.ActiveSlot,
		"data_connected": s.DataState == "connected",
		"data_enabled":   s.DataEnabled,
		"slots":          slots,
	}
}

func (b *BridgeServer) handleSimRadioGet() map[string]any {
	s := readAndroidModemSnap(b.baseDir, false)
	en := []bool{s.RadioPowered, s.RadioPowered}
	sup := []bool{true, true}
	if uimSt, err := queryQmiUimCardStatus(); err == nil {
		for i := 0; i < 2; i++ {
			if uimSt[i].Present || uimSt[i].State == "POWER_DOWN" {
				en[i] = s.RadioPowered && uimSt[i].Powered
				sup[i] = true
			} else if uimSt[i].State == "ABSENT" && s.Phones[i].SimState == "absent" {
				en[i] = false
				sup[i] = false
			} else {
				en[i] = s.RadioPowered && s.Phones[i].SimState != "absent"
			}
		}
	} else {
		for i := 0; i < 2; i++ {
			if s.Phones[i].SimState == "absent" {
				en[i] = false
				sup[i] = false
			}
		}
	}
	return map[string]any{
		"ok":             1,
		"enabled":        en,
		"supported":      sup,
		"dsds_supported": false,
		"dsds_enabled":   true,
	}
}

func (b *BridgeServer) handleSimPinGet(slot int) map[string]any {
	if uimSt, err := queryQmiUimCardStatus(); err == nil {
		st := uimSt[slot]
		if !st.Present && st.State == "ABSENT" {
			return map[string]any{
				"ok":      1,
				"slot":    slot,
				"state":   "ABSENT",
				"enabled": nil,
				"retries": map[string]any{},
			}
		}
		retries := map[string]any{}
		if st.PinRetries >= 0 {
			retries["pin"] = map[string]any{"remaining": st.PinRetries, "total": 3}
		}
		if st.PukRetries >= 0 {
			retries["puk"] = map[string]any{"remaining": st.PukRetries, "total": 10}
		}
		var enabled any
		if st.PinEnabled != nil {
			enabled = *st.PinEnabled
		}
		return map[string]any{
			"ok":      1,
			"slot":    slot,
			"state":   st.State,
			"enabled": enabled,
			"retries": retries,
		}
	}
	s := readAndroidModemSnap(b.baseDir, false)
	st := s.Phones[slot].SimState
	switch st {
	case "absent":
		return map[string]any{"ok": 1, "slot": slot, "state": "ABSENT", "enabled": nil, "retries": map[string]any{}}
	case "puk_locked":
		return map[string]any{"ok": 1, "slot": slot, "state": "SIM PUK", "enabled": true, "retries": map[string]any{}}
	case "locked":
		return map[string]any{"ok": 1, "slot": slot, "state": "SIM PIN", "enabled": true, "retries": map[string]any{}}
	case "ready":
		return map[string]any{"ok": 1, "slot": slot, "state": "READY", "enabled": nil, "retries": map[string]any{}}
	default:
		return map[string]any{"ok": 0, "error": "暂未读取到 SIM 卡状态"}
	}
}

func (b *BridgeServer) handleSimPinOp(slot int, op, pin, newPin, puk string) map[string]any {
	op = strings.ToLower(strings.TrimSpace(op))
	pin = strings.TrimSpace(pin)
	newPin = strings.TrimSpace(newPin)
	puk = strings.TrimSpace(puk)

	var err error
	switch op {
	case "unlock", "verify":
		err = qmiUimVerifyPin(slot, pin)
	case "enable":
		err = qmiUimSetPinProtection(slot, true, pin)
	case "disable":
		err = qmiUimSetPinProtection(slot, false, pin)
	case "change":
		err = qmiUimChangePin(slot, pin, newPin)
	case "unblock":
		err = qmiUimUnblockPin(slot, puk, newPin)
	default:
		return map[string]any{"ok": 0, "error": "不支持的 SIM PIN 操作: " + op}
	}
	if err != nil {
		return map[string]any{"ok": 0, "error": err.Error()}
	}
	invalidateModemCache()
	res := b.handleSimPinGet(slot)
	if res["ok"] == 0 {
		return map[string]any{"ok": 1, "slot": slot, "op": op}
	}
	res["op"] = op
	return res
}

func (b *BridgeServer) handleDataSet(on bool) map[string]any {
	arg := "disable"
	val := "0"
	if on {
		arg = "enable"
		val = "1"
	}
	rc, out, errStr := runAndroidCmd(10*time.Second, "/system/bin/svc", "data", arg)
	if rc != 0 {
		return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out, "svc data failed")}
	}
	// Keep settings keys consistent with svc data across both HyperOS (mobile_data<slot>) and AOSP (mobile_data<subID>).
	snap := readAndroidModemSnap(b.baseDir, false)
	_, _, _ = runAndroidCmd(3*time.Second, "/system/bin/settings", "put", "global", "mobile_data", val)
	if rc0, out0, _ := runAndroidCmd(2*time.Second, "/system/bin/settings", "get", "global", "mobile_data0"); rc0 == 0 {
		if v0 := strings.TrimSpace(out0); v0 == "0" || v0 == "1" {
			_, _, _ = runAndroidCmd(3*time.Second, "/system/bin/settings", "put", "global", fmt.Sprintf("mobile_data%d", snap.ActiveSlot), val)
		}
	}
	if subID := snap.Phones[snap.ActiveSlot].SubID; subID > 0 && subID != snap.ActiveSlot {
		_, _, _ = runAndroidCmd(3*time.Second, "/system/bin/settings", "put", "global", fmt.Sprintf("mobile_data%d", subID), val)
	}
	invalidateModemCache()
	return map[string]any{"ok": true, "enabled": on}
}

func (b *BridgeServer) handleDataReconnect() map[string]any {
	rc1, out1, err1 := runAndroidCmd(10*time.Second, "/system/bin/svc", "data", "disable")
	time.Sleep(2 * time.Second)
	rc2, out2, err2 := runAndroidCmd(10*time.Second, "/system/bin/svc", "data", "enable")
	invalidateModemCache()
	if rc2 != 0 {
		return map[string]any{"ok": false, "error": lastLine(err2+"\n"+out2+"\n"+err1+"\n"+out1, "数据重连失败")}
	}
	_ = rc1
	return map[string]any{"ok": true, "reconnected": true}
}

func (b *BridgeServer) handleDataSimSet(slot int) map[string]any {
	s := readAndroidModemSnap(b.baseDir, true)
	subID := s.Phones[slot].SubID
	if subID <= 0 {
		return map[string]any{"ok": false, "error": fmt.Sprintf("未找到卡槽 %d 的有效订阅 ID，请在系统设置切换默认上网卡", slot+1)}
	}
	subStr := strconv.Itoa(subID)
	anyOK := false
	var lastErr string
	// 1. Primary on Android 14-17: `cmd phone set-default-data-sub-id` triggers Telephony framework switch immediately.
	if rc, out, errStr := runAndroidCmd(8*time.Second, "/system/bin/cmd", "phone", "set-default-data-sub-id", subStr); rc == 0 {
		anyOK = true
	} else {
		lastErr = lastLine(errStr+"\n"+out, "")
	}
	// 2. Sync global settings keys used by Xiaomi/Qualcomm Telephony stack
	for _, key := range []string{"multi_sim_data_call", "multi_sim_data_call_subscription"} {
		if rc, out, errStr := runAndroidCmd(6*time.Second, "/system/bin/settings", "put", "global", key, subStr); rc == 0 {
			anyOK = true
		} else if lastErr == "" {
			lastErr = lastLine(errStr+"\n"+out, "")
		}
	}
	if !anyOK {
		return map[string]any{"ok": false, "error": nonEmpty(lastErr, "切换默认上网卡失败")}
	}
	invalidateModemCache()
	return map[string]any{"ok": true, "slot": slot, "sub_id": subID}
}

func setGlobalAirplaneMode(airplaneOn bool) error {
	mode := "disable"
	val := "0"
	state := "false"
	if airplaneOn {
		mode = "enable"
		val = "1"
		state = "true"
	}
	// Primary on Android 14-17: cmd connectivity airplane-mode (works without protected-broadcast rejection)
	rc, out, errStr := runAndroidCmd(10*time.Second, "/system/bin/cmd", "connectivity", "airplane-mode", mode)
	if rc == 0 {
		return nil
	}
	// Fallback: settings + am broadcast
	rc2, out2, err2 := runAndroidCmd(6*time.Second, "/system/bin/settings", "put", "global", "airplane_mode_on", val)
	rc3, out3, err3 := runAndroidCmd(8*time.Second, "/system/bin/am", "broadcast", "-a", "android.intent.action.AIRPLANE_MODE", "--ez", "state", state)
	if rc2 == 0 || rc3 == 0 {
		return nil
	}
	return fmt.Errorf("%s", lastLine(errStr+"\n"+out+"\n"+err3+"\n"+out3+"\n"+err2+"\n"+out2, "切换飞行模式失败"))
}

func (b *BridgeServer) handleRadioSet(slot int, hasSlot bool, on bool) map[string]any {
	if hasSlot {
		// Per-slot SIM radio control via native QMI UIM PowerDown/PowerUp (does NOT drop Wi-Fi hotspot or the other SIM!)
		if on && readAirplaneModeOn() {
			_ = setGlobalAirplaneMode(false)
			time.Sleep(800 * time.Millisecond)
		}
		if err := qmiUimSetSlotPower(slot, on); err != nil {
			return map[string]any{"ok": false, "error": fmt.Sprintf("SIM%d 射频切换失败: %v", slot+1, err)}
		}
		invalidateModemCache()
		return map[string]any{"ok": true, "slot": slot, "enabled": on, "mode": "qmi-uim-power"}
	}
	if err := setGlobalAirplaneMode(!on); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	invalidateModemCache()
	return map[string]any{"ok": true, "enabled": on, "mode": "airplane-mode"}
}

func (b *BridgeServer) handleModemReset() map[string]any {
	if err := qmiModemSoftReset(); err == nil {
		invalidateModemCache()
		return map[string]any{"ok": true, "method": "qmi-dms-lpm", "message": "已通过 QMI DMS 完成基带软复位（Wi-Fi 热点未中断）"}
	} else {
		// Fallback: brief global airplane-mode toggle
		if err2 := setGlobalAirplaneMode(true); err2 != nil {
			return map[string]any{"ok": false, "error": fmt.Sprintf("QMI 软复位失败 (%v)，回退飞行模式也失败 (%v)", err, err2)}
		}
		time.Sleep(1500 * time.Millisecond)
		if err3 := setGlobalAirplaneMode(false); err3 != nil {
			return map[string]any{"ok": false, "error": fmt.Sprintf("已进入飞行模式但恢复失败: %v", err3)}
		}
		invalidateModemCache()
		return map[string]any{"ok": true, "method": "airplane-toggle", "message": "已通过飞行模式切换重置基带"}
	}
}

func (b *BridgeServer) handleRoamingGet(slot int) map[string]any {
	s := readAndroidModemSnap(b.baseDir, false)
	p := s.Phones[slot]
	subID := p.SubID
	if p.DataRoamingCfg != nil {
		return map[string]any{
			"ok":      1,
			"slot":    slot,
			"sub_id":  subID,
			"enabled": *p.DataRoamingCfg,
			"known":   true,
		}
	}
	keys := []string{}
	if subID > 0 {
		keys = append(keys, fmt.Sprintf("data_roaming%d", subID))
	}
	if slot == s.ActiveSlot || len(keys) == 0 {
		keys = append(keys, "data_roaming")
	}
	enabled := false
	found := false
	for _, k := range keys {
		if rc, out, _ := runAndroidCmd(3*time.Second, "/system/bin/settings", "get", "global", k); rc == 0 {
			v := strings.TrimSpace(out)
			if v == "1" {
				enabled = true
				found = true
				break
			} else if v == "0" {
				enabled = false
				found = true
				break
			}
		}
	}
	return map[string]any{
		"ok":      1,
		"slot":    slot,
		"sub_id":  subID,
		"enabled": enabled,
		"known":   found,
	}
}

func (b *BridgeServer) handleRoamingSet(slot int, on bool) map[string]any {
	s := readAndroidModemSnap(b.baseDir, true)
	subID := s.Phones[slot].SubID
	val := "0"
	if on {
		val = "1"
	}
	anyOK := false
	var lastErr string
	// 1. Authoritative Android SubscriptionManager table (immediately notifies Telephony & HyperOS Settings)
	if subID > 0 {
		uri := fmt.Sprintf("content://telephony/siminfo/%d", subID)
		if rc, out, errStr := runAndroidCmd(5*time.Second, "/system/bin/content", "update", "--uri", uri, "--bind", "data_roaming:i:"+val); rc == 0 {
			anyOK = true
		} else {
			lastErr = lastLine(errStr+"\n"+out, "")
		}
	}
	// 2. Sync global settings keys
	keys := []string{}
	if subID > 0 {
		keys = append(keys, fmt.Sprintf("data_roaming%d", subID))
	}
	if slot == s.ActiveSlot || len(keys) == 0 {
		keys = append(keys, "data_roaming")
	}
	for _, k := range keys {
		if rc, out, errStr := runAndroidCmd(5*time.Second, "/system/bin/settings", "put", "global", k, val); rc == 0 {
			anyOK = true
		} else if lastErr == "" {
			lastErr = lastLine(errStr+"\n"+out, "settings put failed")
		}
	}
	if !anyOK {
		return map[string]any{"ok": 0, "error": nonEmpty(lastErr, "设置数据漫游失败")}
	}
	invalidateModemCache()
	return b.handleRoamingGet(slot)
}

func detectFirmwareManufacturer() string {
	mfg := strings.TrimSpace(getprop("ro.product.manufacturer"))
	if mfg == "" {
		return "Qualcomm"
	}
	if strings.EqualFold(mfg, "Qualcomm") {
		return "Qualcomm"
	}
	return "Qualcomm / " + mfg
}

func (b *BridgeServer) bandLocksPath() string {
	return filepath.Join(b.stateDir(), "band-locks.json")
}

func (b *BridgeServer) loadBandLockEntryLocked(slot int) map[string]any {
	def := map[string]any{"auto_apply": true, "mode": "", "endc": "", "lte": "", "nr": ""}
	raw := readJSONMap(b.bandLocksPath())
	if raw == nil {
		return def
	}
	slots, _ := raw["slots"].(map[string]any)
	if slots == nil {
		return def
	}
	entry, _ := slots[strconv.Itoa(slot)].(map[string]any)
	if entry == nil {
		return def
	}
	if v, ok := entry["auto_apply"].(bool); ok {
		def["auto_apply"] = v
	}
	for _, k := range []string{"mode", "endc", "lte", "nr"} {
		if v, ok := entry[k].(string); ok {
			def[k] = v
		}
	}
	return def
}

func (b *BridgeServer) loadBandLockEntry(slot int) map[string]any {
	bandLocksMu.Lock()
	defer bandLocksMu.Unlock()
	return b.loadBandLockEntryLocked(slot)
}

func (b *BridgeServer) saveBandLockEntry(slot int, patch map[string]any) error {
	bandLocksMu.Lock()
	defer bandLocksMu.Unlock()
	raw := readJSONMap(b.bandLocksPath())
	if raw == nil {
		raw = map[string]any{"version": 1, "slots": map[string]any{}}
	}
	slots, _ := raw["slots"].(map[string]any)
	if slots == nil {
		slots = map[string]any{}
	}
	cur := b.loadBandLockEntryLocked(slot)
	for k, v := range patch {
		cur[k] = v
	}
	slots[strconv.Itoa(slot)] = cur
	raw["version"] = 1
	raw["slots"] = slots
	return writeJSONAtomic(b.bandLocksPath(), raw)
}

func (b *BridgeServer) replayBandLocks() {
	// Wait for QRTR QMI NAS service to become ready after boot (up to 25s)
	ready := false
	for i := 0; i < 12; i++ {
		qmiOpMu.Lock()
		nas, err := openNasForSlot(0)
		if err == nil {
			nas.close()
			ready = true
		}
		qmiOpMu.Unlock()
		if ready {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if !ready {
		fmt.Fprintln(os.Stderr, "bixi-owrtd: replayBandLocks skipped (QRTR NAS not ready)")
		return
	}
	for slot := 0; slot < 2; slot++ {
		entry := b.loadBandLockEntry(slot)
		autoApply, _ := entry["auto_apply"].(bool)
		if !autoApply {
			continue
		}
		for _, kind := range []string{"mode", "endc", "lte", "nr"} {
			val, _ := entry[kind].(string)
			val = strings.TrimSpace(val)
			if val == "" {
				continue
			}
			var lastErr string
			ok := false
			for attempt := 0; attempt < 3; attempt++ {
				res := b.handleLockSet(slot, kind, val)
				if bOK, _ := res["ok"].(bool); bOK {
					ok = true
					break
				}
				lastErr = jsonStr(res["error"])
				time.Sleep(time.Duration(1<<attempt) * time.Second)
			}
			if !ok {
				fmt.Fprintf(os.Stderr, "bixi-owrtd: replayBandLocks slot=%d %s=%s failed: %s\n", slot, kind, val, lastErr)
			}
		}
	}
}

func formatModeFromPrefs(p qmiSelPrefs) (label, endc, work, desc, gran string) {
	gran = p.nrModeDesc()
	if p.HasMode {
		work = fmt.Sprintf("0x%04x", p.ModePref)
		desc = describeRatMode(p.ModePref)
		switch {
		case p.ModePref == ratModeLTEOnly:
			label = "4g"
		case p.ModePref == ratModeNROnly:
			label = "nr_only"
		case (p.ModePref & ratModeNR5G) != 0:
			switch gran {
			case "SA Only":
				label = "sa"
			case "NSA Only":
				label = "nsa"
			default:
				label = "auto"
			}
		default:
			label = "auto"
		}
	} else {
		label = "auto"
	}
	if label == "4g" || label == "nr_only" {
		endc = "0"
	} else if gran == "SA + NSA" || gran == "NSA Only" {
		endc = "1"
	} else {
		endc = "0"
	}
	return
}

func (b *BridgeServer) handleLockGet(slot int) map[string]any {
	entry := b.loadBandLockEntry(slot)
	autoApplyInt := 1
	if v, ok := entry["auto_apply"].(bool); ok && !v {
		autoApplyInt = 0
	}

	var caps qmiBandCaps
	capsCSV := map[string]string{"lte": "", "nr": ""}
	if c, err := queryQmiBandCaps(slot); err == nil {
		caps = c
		capsCSV["lte"] = formatBandsCSV(caps.LTEBands)
		capsCSV["nr"] = formatBandsCSV(caps.NRBands)
	}

	qmiOpMu.Lock()
	nas, err := openNasForSlot(slot)
	if err != nil {
		qmiOpMu.Unlock()
		return map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("QRTR QMI NAS 连接失败: %v", err),
		}
	}
	resp, prefsErr := nas.call(&qmiMessage{ID: nasMsgGetSelPref}, 5*time.Second)
	var cells []string
	if prefsErr == nil {
		cells = queryQmiCellLocks(nas)
	}
	nas.close()
	qmiOpMu.Unlock()

	if prefsErr != nil {
		return map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("读取 QMI 频段偏好失败: %v", prefsErr),
		}
	}

	prefs := parseQmiSelPrefs(resp)
	label, endc, work, desc, gran := formatModeFromPrefs(prefs)
	extLTE := prefs.extLteBands()
	lte64 := prefs.lte64Bands()
	nrSA := prefs.nrSABands()
	nrNSA := prefs.nrNSABands()
	nrComb := prefs.nrCombinedBands()

	lteSelected := pickEffectiveLteBands(caps.LTEBands, extLTE, lte64)
	nrSelected := pickEffectiveNrBands(caps.NRBands, nrSA, nrNSA, nrComb)

	lteCSV := formatBandsCSV(lteSelected)
	nrLocked := formatBandsCSV(nrSelected)
	if cells == nil {
		cells = []string{}
	}
	firstCell := ""
	if len(cells) > 0 {
		firstCell = cells[0]
	}

	// Probe honest IMS state from Android Telephony snapshot (never hardcode "registered").
	imsState := "managed"
	s := readAndroidModemSnap(b.baseDir, false)
	if s.Phones[slot].SimState == "absent" {
		imsState = "absent"
	} else if !s.RadioPowered {
		imsState = "radio_off"
	} else if s.Phones[slot].ImsRegistered != nil {
		if *s.Phones[slot].ImsRegistered {
			imsState = "registered"
		} else {
			imsState = "unregistered"
		}
	}

	return map[string]any{
		"ok":         true,
		"ts":         time.Now().Unix(),
		"card":       slot,
		"auto_apply": autoApplyInt,
		"mode": map[string]any{
			"label": label,
			"work":  work,
			"gran":  gran,
			"m1":    "",
			"prim":  "0",
			"desc":  desc,
		},
		"endc": endc,
		"lte": map[string]any{
			"locked": lteCSV,
			"saved":  jsonStr(entry["lte"]),
			"raw":    fmt.Sprintf("ext=%s;b64=%s", formatBandsCSV(extLTE), formatBandsCSV(lte64)),
		},
		"nr": map[string]any{
			"locked": nrLocked,
			"saved":  jsonStr(entry["nr"]),
			"raw":    fmt.Sprintf("sa=%s;nsa=%s;comb=%s", formatBandsCSV(nrSA), formatBandsCSV(nrNSA), formatBandsCSV(nrComb)),
		},
		"ssp_tlvs": prefs.RawTLVs,
		"cell":     firstCell,
		"cells":    cells,
		"write_caps": map[string]string{
			"lte": capsCSV["lte"],
			"nr":  capsCSV["nr"],
		},
		"caps": map[string]string{
			"lte": capsCSV["lte"],
			"nr":  capsCSV["nr"],
		},
		"ims_managed": true,
		"ims_state":   imsState,
		"volte":       nil,
		"vonr":        nil,
	}
}

func bandSubsetScore(cur, hw []uint16, maxBand uint16) (isProperSubset bool, matched int) {
	if len(cur) == 0 || len(hw) == 0 {
		return false, 0
	}
	set := make(map[uint16]bool, len(cur))
	for _, b := range cur {
		if maxBand == 0 || b <= maxBand {
			set[b] = true
		}
	}
	hwCount := 0
	missing := false
	for _, hb := range hw {
		if maxBand > 0 && hb > maxBand {
			continue
		}
		hwCount++
		if set[hb] {
			matched++
		} else {
			missing = true
		}
	}
	if hwCount == 0 {
		return false, 0
	}
	return missing && matched > 0, matched
}

func pickEffectiveLteBands(hw, extLTE, lte64 []uint16) []uint16 {
	if sub, _ := bandSubsetScore(extLTE, hw, 0); sub {
		return extLTE
	}
	if sub, _ := bandSubsetScore(lte64, hw, 64); sub {
		return lte64
	}
	if len(extLTE) > 0 {
		return extLTE
	}
	return lte64
}

func pickEffectiveNrBands(hw, nrSA, nrNSA, nrComb []uint16) []uint16 {
	var best []uint16
	bestScore := 0
	for _, cand := range [][]uint16{nrSA, nrNSA, nrComb} {
		if sub, score := bandSubsetScore(cand, hw, 0); sub {
			if best == nil || score < bestScore {
				best = cand
				bestScore = score
			}
		}
	}
	if best != nil {
		return best
	}
	for _, cand := range [][]uint16{nrSA, nrNSA, nrComb} {
		if len(cand) > 0 {
			return cand
		}
	}
	return nil
}

func (b *BridgeServer) handleLockSet(slot int, kind, val string) map[string]any {
	k := strings.ToLower(strings.TrimSpace(kind))
	v := strings.TrimSpace(val)

	if k == "auto_apply" {
		on, ok := parseBoolArg(v)
		if !ok {
			return map[string]any{"ok": false, "error": "auto_apply 须为 on/off"}
		}
		if err := b.saveBandLockEntry(slot, map[string]any{"auto_apply": on}); err != nil {
			return map[string]any{"ok": false, "error": "保存自动重放配置失败: " + err.Error()}
		}
		ai := 0
		if on {
			ai = 1
		}
		return map[string]any{"ok": true, "kind": k, "val": v, "auto_apply": ai}
	}

	if k == "volte" || k == "vonr" {
		return map[string]any{"ok": false, "error": "请在 Android 系统 SIM 卡设置中开关 VoLTE/VoNR"}
	}

	// Always read hardware caps when touching LTE/NR/reset so PreferExtL & default lists match X80 accurately.
	var hwCaps qmiBandCaps
	needCaps := k == "reset" || k == "lte" || k == "nr" || k == "nr_sa" || k == "nr_nsa"
	if needCaps {
		if c, err := queryQmiBandCaps(slot); err == nil {
			hwCaps = c
		}
	}

	earlyResp, applyErr := func() (map[string]any, error) {
		qmiOpMu.Lock()
		defer qmiOpMu.Unlock()

		nas, err := openNasForSlot(slot)
		if err != nil {
			return map[string]any{"ok": false, "error": fmt.Sprintf("QRTR QMI NAS 连接失败: %v", err)}, nil
		}
		defer nas.close()

		var applyErr error
		switch k {
		case "mode":
			mAuto := ratModeAutoAll
			mNo2G := ratModeUMTS | ratModeLTE | ratModeNR5G
			m4G := ratModeLTEOnly
			m5GLTE := ratModeNR5GLTE
			m5GOnly := ratModeNROnly
			nrBoth := nasNrModeBoth
			nrSA := nasNrModeSAOnly
			nrNSA := nasNrModeNSAOnly
			savedMode := ""
			switch strings.ToLower(v) {
			case "auto", "5g", "134":
				applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &mAuto, NRMode: &nrBoth})
				savedMode = ""
			case "auto_no2g", "no2g", "152":
				applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &mNo2G, NRMode: &nrBoth})
				savedMode = "auto_no2g"
			case "4g", "lte":
				applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &m4G})
				savedMode = "4g"
			case "sa":
				applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &m5GLTE, NRMode: &nrSA})
				savedMode = "sa"
			case "nr_only", "5g_only", "nr_sa":
				applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &m5GOnly, NRMode: &nrSA})
				savedMode = "nr_only"
			case "nsa":
				applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &m5GLTE, NRMode: &nrNSA})
				savedMode = "nsa"
			default:
				return map[string]any{"ok": false, "error": "不支持的网络模式: " + v}, nil
			}
			if applyErr == nil {
				_ = b.saveBandLockEntry(slot, map[string]any{"mode": savedMode, "endc": ""})
			}

		case "endc":
			curMode := ratModeAutoAll
			if resp, perr := nas.call(&qmiMessage{ID: nasMsgGetSelPref}, 4*time.Second); perr == nil {
				cur := parseQmiSelPrefs(resp)
				if cur.HasMode && cur.ModePref != 0 {
					curMode = cur.ModePref
				}
			}
			nrBoth := nasNrModeBoth
			nrSA := nasNrModeSAOnly
			switch strings.ToLower(v) {
			case "on", "1", "true":
				targetMode := curMode | ratModeNR5G | ratModeLTE
				applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &targetMode, NRMode: &nrBoth})
				if applyErr == nil {
					patch := map[string]any{"endc": "on"}
					// Avoid conflicting replay where saved mode="4g" or "nr_only" fights EN-DC on reboot
					if prev := b.loadBandLockEntry(slot); jsonStr(prev["mode"]) == "4g" || jsonStr(prev["mode"]) == "nr_only" {
						patch["mode"] = ""
					}
					_ = b.saveBandLockEntry(slot, patch)
				}
			case "off", "0", "false":
				// Preserve existing 2G/3G/4G mode bits; if already on 4G-only, do NOT switch into 5G SA!
				if (curMode & ratModeNR5G) == 0 {
					applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &curMode})
				} else {
					applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &curMode, NRMode: &nrSA})
				}
				if applyErr == nil {
					_ = b.saveBandLockEntry(slot, map[string]any{"endc": "off"})
				}
			default:
				return map[string]any{"ok": false, "error": "endc 须为 on 或 off"}, nil
			}

		case "lte":
			var bands []uint16
			savedVal := ""
			low := strings.ToLower(v)
			if low == "" || low == "auto" || low == "default" || low == "all" {
				bands = hwCaps.LTEBands
				if len(bands) == 0 {
					bands = []uint16{1, 2, 3, 4, 5, 7, 8, 12, 17, 18, 19, 20, 26, 28, 34, 38, 39, 40, 41, 42, 48, 66}
				}
			} else {
				var perr error
				bands, perr = parseBandsCSV(v)
				if perr != nil || len(bands) == 0 {
					return map[string]any{"ok": false, "error": "无效的 LTE 频段列表: " + v}, nil
				}
				savedVal = formatBandsCSV(bands)
			}
			// Always prefer 256-bit Extended LTE TLV 0x24 (with automatic sync to 0x15 & fallback on legacy modems)
			applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{
				ExtLTE:     bandsToMaskWords(bands, 4),
				PreferExtL: true,
			})
			if applyErr == nil {
				_ = b.saveBandLockEntry(slot, map[string]any{"lte": savedVal})
			}

		case "nr", "nr_sa", "nr_nsa":
			var bands []uint16
			savedVal := ""
			low := strings.ToLower(v)
			if low == "" || low == "auto" || low == "default" || low == "all" {
				bands = hwCaps.NRBands
				if len(bands) == 0 {
					bands = []uint16{1, 3, 5, 8, 28, 41, 77, 78, 79}
				}
			} else {
				var perr error
				bands, perr = parseBandsCSV(v)
				if perr != nil || len(bands) == 0 {
					return map[string]any{"ok": false, "error": "无效的 NR 频段列表: " + v}, nil
				}
				savedVal = formatBandsCSV(bands)
			}
			mask := bandsToMaskWords(bands, 8)
			switch k {
			case "nr":
				applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{NRAll: mask})
				if applyErr == nil {
					_ = b.saveBandLockEntry(slot, map[string]any{"nr": savedVal})
				}
			case "nr_sa":
				applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{NRSA: mask})
			case "nr_nsa":
				applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{NRNSA: mask})
			}

		case "cell":
			low := strings.ToLower(v)
			switch {
			case low == "" || low == "auto" || low == "off" || low == "all":
				err1 := clearQmiLteCellLock(nas)
				err2 := clearQmiNrCellLock(nas)
				if err1 != nil && err2 != nil {
					applyErr = fmt.Errorf("LTE: %v; NR: %v", err1, err2)
				} else if err1 != nil {
					applyErr = err1
				} else {
					applyErr = err2
				}
			case low == "lte" || low == "off-lte":
				applyErr = clearQmiLteCellLock(nas)
			case low == "nr" || low == "off-nr":
				applyErr = clearQmiNrCellLock(nas)
			case strings.HasPrefix(low, "lte:"):
				parts := strings.Split(strings.TrimPrefix(low, "lte:"), ",")
				if len(parts) != 2 {
					return map[string]any{"ok": false, "error": "LTE 锁小区格式须为 lte:EARFCN,PCI"}, nil
				}
				earfcn, e1 := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 32)
				pci, e2 := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 16)
				if e1 != nil || e2 != nil || pci > 503 {
					return map[string]any{"ok": false, "error": "LTE PCI 须为 0..503"}, nil
				}
				applyErr = setQmiLteCellLock(nas, uint32(earfcn), uint16(pci))
			case strings.HasPrefix(low, "nr:"):
				parts := strings.Split(strings.TrimPrefix(low, "nr:"), ",")
				if len(parts) < 1 || len(parts) > 4 {
					return map[string]any{"ok": false, "error": "NR 锁小区格式无效，请检查频点与 PCI"}, nil
				}
				arfcn, e1 := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 32)
				if e1 != nil || arfcn == 0 {
					return map[string]any{"ok": false, "error": "无效的 NR ARFCN 频点"}, nil
				}
				bandInt, _ := nrArfcnToBandFreq(int(arfcn))
				band := uint16(bandInt)
				if len(parts) >= 4 && strings.TrimSpace(parts[3]) != "" {
					bs := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(parts[3])), "n")
					if parsed, err := strconv.ParseUint(bs, 10, 16); err == nil {
						band = uint16(parsed)
					}
				}
				scs := defaultNrScsForBand(int(band), uint32(arfcn))
				if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
					if parsed, err := strconv.ParseUint(strings.TrimSpace(parts[2]), 10, 32); err == nil {
						scs = uint32(parsed)
					}
				}
				pciStr := ""
				if len(parts) >= 2 {
					pciStr = strings.TrimSpace(parts[1])
				}
				if pciStr == "" || pciStr == "any" || pciStr == "-" {
					applyErr = setQmiNrCellLockARFCN(nas, uint32(arfcn), scs)
				} else {
					pci, e2 := strconv.ParseUint(pciStr, 10, 16)
					if e2 != nil || pci > 1007 {
						return map[string]any{"ok": false, "error": "NR PCI 须为 0..1007"}, nil
					}
					if band == 0 {
						return map[string]any{"ok": false, "error": "无法从该 ARFCN 自动识别 NR 频段，请在页面中手动选择频段后重试"}, nil
					}
					applyErr = setQmiNrCellLockPCI(nas, uint32(arfcn), uint16(pci), scs, band)
				}
			default:
				return map[string]any{"ok": false, "error": "不支持的小区锁格式: " + v}, nil
			}

		case "reset":
			mAuto := ratModeAutoAll
			nrBoth := nasNrModeBoth
			lteBands := hwCaps.LTEBands
			if len(lteBands) == 0 {
				lteBands = []uint16{1, 2, 3, 4, 5, 7, 8, 12, 17, 18, 19, 20, 26, 28, 34, 38, 39, 40, 41, 42, 48, 66}
			}
			nrBands := hwCaps.NRBands
			if len(nrBands) == 0 {
				nrBands = []uint16{1, 3, 5, 8, 28, 41, 77, 78, 79}
			}
			upd := qmiSelUpdate{
				ModePref:   &mAuto,
				ExtLTE:     bandsToMaskWords(lteBands, 4),
				NRAll:      bandsToMaskWords(nrBands, 8),
				NRMode:     &nrBoth,
				PreferExtL: true,
			}
			if hwCaps.LegacyMask != 0 {
				lm := hwCaps.LegacyMask
				upd.BandPref = &lm
			}
			applyErr = applyQmiSelUpdate(nas, upd)
			var cellErrs []string
			if e1 := clearQmiLteCellLock(nas); e1 != nil && !isQmiNoEffect(e1) {
				cellErrs = append(cellErrs, "LTE解锁: "+e1.Error())
			}
			if e2 := clearQmiNrCellLock(nas); e2 != nil && !isQmiNoEffect(e2) {
				cellErrs = append(cellErrs, "NR解锁: "+e2.Error())
			}
			if applyErr == nil {
				_ = b.saveBandLockEntry(slot, map[string]any{"mode": "", "endc": "", "lte": "", "nr": ""})
				if len(cellErrs) > 0 {
					applyErr = fmt.Errorf("频段已重置，但小区解锁返回错误: %s", strings.Join(cellErrs, "; "))
				}
			}

		default:
			return map[string]any{"ok": false, "error": "不支持的锁频类型: " + k}, nil
		}
		return nil, applyErr
	}()

	if earlyResp != nil {
		return earlyResp
	}
	if applyErr != nil {
		return map[string]any{"ok": false, "error": applyErr.Error()}
	}
	invalidateModemCache()
	return map[string]any{"ok": true, "kind": k, "val": v, "output": "ok"}
}

func (b *BridgeServer) apnStorePath() string {
	return filepath.Join(b.stateDir(), "apn.json")
}

func defaultApnProfiles() []map[string]any {
	return []map[string]any{
		{"id": "automatic", "name": "SIM 默认", "apn": "", "pdptype": "IPV4V6", "roaming": "IPV4V6", "auth": "none", "username": "", "attach": "0", "has_password": false, "preset": true, "user_edited": false},
		{"id": "cmnet", "name": "中国移动 (CMNET)", "apn": "cmnet", "pdptype": "IPV4V6", "roaming": "IPV4V6", "auth": "none", "username": "", "attach": "0", "has_password": false, "preset": true, "user_edited": false},
		{"id": "unicom_3gnet", "name": "中国联通 (3GNET)", "apn": "3gnet", "pdptype": "IPV4V6", "roaming": "IPV4V6", "auth": "none", "username": "", "attach": "0", "has_password": false, "preset": true, "user_edited": false},
		{"id": "ctnet", "name": "中国电信 (CTNET)", "apn": "ctnet", "pdptype": "IPV4V6", "roaming": "IPV4V6", "auth": "none", "username": "", "attach": "0", "has_password": false, "preset": true, "user_edited": false},
		{"id": "cbnet", "name": "中国广电 (CBNET)", "apn": "cbnet", "pdptype": "IPV4V6", "roaming": "IPV4V6", "auth": "none", "username": "", "attach": "0", "has_password": false, "preset": true, "user_edited": false},
	}
}

func isDefaultInternetApnType(apnType string) bool {
	t := strings.ToLower(strings.TrimSpace(apnType))
	if t == "" || t == "*" {
		return true
	}
	for _, tok := range strings.Split(t, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "default" || tok == "*" {
			return true
		}
	}
	return false
}

func androidAuthCodeToStr(code int) string {
	switch code {
	case 1:
		return "pap"
	case 2:
		return "chap"
	case 3:
		return "papchap"
	default:
		return "none"
	}
}

func strToAndroidAuthCode(s string) int {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pap", "1":
		return 1
	case "chap", "2":
		return 2
	case "papchap", "both", "pap_chap", "3":
		return 3
	default:
		return 0
	}
}

func queryPreferredApnID(subID int) (int, string) {
	uri := "content://telephony/carriers/preferapn"
	if subID > 0 {
		uri = fmt.Sprintf("content://telephony/carriers/preferapn/subId/%d", subID)
	}
	rc, out, _ := runAndroidCmd(3*time.Second, "/system/bin/content", "query", "--uri", uri, "--projection", "_id:apn")
	if rc != 0 || strings.Contains(out, "No result found") {
		return 0, ""
	}
	reID := reCarrierRowID
	reApn := reCarrierApn
	id := 0
	apn := ""
	if m := reID.FindStringSubmatch(out); m != nil {
		id, _ = strconv.Atoi(m[1])
	}
	if m := reApn.FindStringSubmatch(out); m != nil && m[1] != "NULL" {
		apn = m[1]
	}
	return id, apn
}

func parseAndroidRowID(idStr string) (int, bool) {
	s := strings.TrimSpace(idStr)
	s = strings.TrimPrefix(s, "android_")
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func simHomePLMN(p androidPhoneSnap) string {
	if s := strings.TrimSpace(p.HomePLMN); rePlmnDigits.MatchString(s) {
		return s
	}
	if s := strings.TrimSpace(p.PLMN); rePlmnDigits.MatchString(s) {
		return s
	}
	return ""
}

func (b *BridgeServer) handleApnGet(slot int, hasSlot bool) map[string]any {
	s := readAndroidModemSnap(b.baseDir, false)
	if !hasSlot {
		slot = s.ActiveSlot
	}
	p := s.Phones[slot]
	subID := p.SubID
	plmn := simHomePLMN(p)

	prefID, prefApn := queryPreferredApnID(subID)
	profiles := []map[string]any{}

	queryCond := "apn IS NOT NULL AND apn != '' AND COALESCE(carrier_enabled, 1) != 0 AND COALESCE(edited, 0) != 2 AND (type IS NULL OR type = '' OR type = '*' OR LOWER(type) LIKE '%default%')"
	var rows []map[string]any
	var err error
	if plmn != "" {
		rows, err = runContainerSQLiteJSON(b.baseDir, telephonyDBPath(),
			fmt.Sprintf("SELECT _id, name, apn, protocol, roaming_protocol, authtype, user, password, type, numeric, user_edited FROM carriers WHERE numeric='%s' AND %s ORDER BY user_edited DESC, _id ASC LIMIT 30;", plmn, queryCond))
	}
	if err != nil || len(rows) == 0 {
		rows, err = runContainerSQLiteJSON(b.baseDir, telephonyDBPath(),
			fmt.Sprintf("SELECT _id, name, apn, protocol, roaming_protocol, authtype, user, password, type, numeric, user_edited FROM carriers WHERE current=1 AND %s ORDER BY user_edited DESC, _id ASC LIMIT 30;", queryCond))
	}
	curPdp := "IPV4V6"
	if err == nil && len(rows) > 0 {
		for _, r := range rows {
			apnType := jsonStr(r["type"])
			if !isDefaultInternetApnType(apnType) {
				continue
			}
			rowID := jsonInt(r["_id"], 0)
			apnName := jsonStr(r["apn"])
			pdp := strings.ToUpper(nonEmpty(jsonStr(r["protocol"]), "IPV4V6"))
			roamPdp := strings.ToUpper(nonEmpty(jsonStr(r["roaming_protocol"]), pdp))
			isCur := false
			if prefID > 0 {
				isCur = rowID == prefID
			} else if s.DataAPN != "" && slot == s.ActiveSlot {
				isCur = strings.EqualFold(apnName, s.DataAPN)
			}
			if isCur {
				curPdp = pdp
			}
			profiles = append(profiles, map[string]any{
				"id":           fmt.Sprintf("android_%d", rowID),
				"row_id":       rowID,
				"name":         nonEmpty(jsonStr(r["name"]), apnName),
				"apn":          apnName,
				"pdptype":      pdp,
				"roaming":      roamPdp,
				"auth":         androidAuthCodeToStr(jsonInt(r["authtype"], 0)),
				"username":     jsonStr(r["user"]),
				"attach":       "0",
				"has_password": strings.TrimSpace(jsonStr(r["password"])) != "",
				"user_edited":  jsonInt(r["user_edited"], 0) != 0,
				"current":      isCur,
			})
		}
	}
	if len(profiles) == 0 {
		profiles = defaultApnProfiles()
	}
	hasCur := false
	for _, prof := range profiles {
		if prof["current"] == true {
			hasCur = true
			break
		}
	}
	if !hasCur && len(profiles) > 0 {
		profiles[0]["current"] = true
	}

	curApn := prefApn
	if slot == s.ActiveSlot && s.DataAPN != "" {
		curApn = s.DataAPN
	}
	curID := ""
	if prefID > 0 {
		curID = fmt.Sprintf("android_%d", prefID)
	}
	return map[string]any{
		"ok":         1,
		"slot":       slot,
		"sub_id":     subID,
		"plmn":       emptyToNil(plmn),
		"data_sim":   s.ActiveSlot,
		"connected":  s.DataState == "connected" && slot == s.ActiveSlot,
		"connecting": false,
		"remembered": prefID > 0,
		"current": map[string]any{
			"id":      curID,
			"apn":     curApn,
			"pdptype": curPdp,
		},
		"profiles": profiles,
	}
}

func (b *BridgeServer) handleApnSet(req map[string]any) map[string]any {
	apnMu.Lock()
	defer apnMu.Unlock()

	s := readAndroidModemSnap(b.baseDir, false)
	slot, hasSlot := parseSlotArg(req["slot"], s.ActiveSlot)
	if !hasSlot {
		slot = s.ActiveSlot
	}
	p := s.Phones[slot]
	subID := p.SubID
	plmn := simHomePLMN(p)
	prefURI := "content://telephony/carriers/preferapn"
	if subID > 0 {
		prefURI = fmt.Sprintf("content://telephony/carriers/preferapn/subId/%d", subID)
	}

	op := strings.ToLower(strings.TrimSpace(jsonStr(req["op"])))
	if op == "" {
		if jsonStr(req["id"]) != "" && jsonStr(req["apn"]) == "" {
			op = "select"
		} else {
			op = "add"
		}
	}

	switch op {
	case "auto", "reset":
		rc, out, errStr := runAndroidCmd(6*time.Second, "/system/bin/content", "delete", "--uri", prefURI)
		if rc != 0 {
			return map[string]any{"ok": 0, "error": lastLine(errStr+"\n"+out, "恢复默认 APN 失败")}
		}
	case "select", "apply":
		idStr := jsonStr(req["id"])
		if strings.EqualFold(idStr, "automatic") {
			rc, out, errStr := runAndroidCmd(6*time.Second, "/system/bin/content", "delete", "--uri", prefURI)
			if rc != 0 {
				return map[string]any{"ok": 0, "error": lastLine(errStr+"\n"+out, "恢复默认 APN 失败")}
			}
			break
		}
		rowID, ok := parseAndroidRowID(idStr)
		if !ok {
			// Support selecting built-in fallback preset IDs by inserting into carriers first
			var preset map[string]any
			for _, dp := range defaultApnProfiles() {
				if jsonStr(dp["id"]) == idStr && jsonStr(dp["apn"]) != "" {
					preset = dp
					break
				}
			}
			if preset == nil || len(plmn) < 5 {
				return map[string]any{"ok": 0, "error": "无效的 APN ID: " + idStr}
			}
			apnVal := jsonStr(preset["apn"])
			nameVal := jsonStr(preset["name"])
			args := []string{
				"insert", "--uri", "content://telephony/carriers",
				"--bind", "name:s:" + nameVal,
				"--bind", "apn:s:" + apnVal,
				"--bind", "numeric:s:" + plmn,
				"--bind", "mcc:s:" + plmn[:3],
				"--bind", "mnc:s:" + plmn[3:],
				"--bind", "type:s:default,supl",
				"--bind", "protocol:s:IPV4V6",
				"--bind", "roaming_protocol:s:IPV4V6",
				"--bind", "authtype:i:0",
				"--bind", "current:i:1",
				"--bind", "carrier_enabled:i:1",
				"--bind", "user_edited:i:1",
			}
			rcIns, outIns, errIns := runAndroidCmd(8*time.Second, "/system/bin/content", args...)
			reRow := reCarrierUriRow
			m := reRow.FindStringSubmatch(outIns)
			if rcIns != 0 || m == nil {
				return map[string]any{"ok": 0, "error": lastLine(errIns+"\n"+outIns, "创建预设 APN 失败")}
			}
			rowID, _ = strconv.Atoi(m[1])
		}
		rc, out, errStr := runAndroidCmd(6*time.Second, "/system/bin/content", "insert", "--uri", prefURI, "--bind", fmt.Sprintf("apn_id:l:%d", rowID))
		if rc != 0 {
			rc, out, errStr = runAndroidCmd(6*time.Second, "/system/bin/content", "update", "--uri", prefURI, "--bind", fmt.Sprintf("apn_id:l:%d", rowID))
		}
		if rc != 0 {
			return map[string]any{"ok": 0, "error": lastLine(errStr+"\n"+out, "切换 APN 失败")}
		}
	case "add", "create":
		apnVal := strings.TrimSpace(jsonStr(req["apn"]))
		nameVal := nonEmpty(jsonStr(req["name"]), apnVal)
		if apnVal == "" {
			return map[string]any{"ok": 0, "error": "APN 名称不能为空"}
		}
		if len(plmn) < 5 {
			return map[string]any{"ok": 0, "error": "未读取到当前 SIM 卡 PLMN（MCC/MNC），无法写入系统 APN 库"}
		}
		mcc := plmn[:3]
		mnc := plmn[3:]
		pdp := nonEmpty(strings.ToUpper(jsonStr(req["pdptype"])), "IPV4V6")
		roamPdp := nonEmpty(strings.ToUpper(jsonStr(req["roaming"])), pdp)
		authCode := strToAndroidAuthCode(jsonStr(req["auth"]))
		userVal := strings.TrimSpace(jsonStr(req["username"]))
		passVal := jsonStr(req["password"])

		args := []string{
			"insert", "--uri", "content://telephony/carriers",
			"--bind", "name:s:" + nameVal,
			"--bind", "apn:s:" + apnVal,
			"--bind", "numeric:s:" + plmn,
			"--bind", "mcc:s:" + mcc,
			"--bind", "mnc:s:" + mnc,
			"--bind", "type:s:default,supl",
			"--bind", "protocol:s:" + pdp,
			"--bind", "roaming_protocol:s:" + roamPdp,
			"--bind", fmt.Sprintf("authtype:i:%d", authCode),
			"--bind", "user:s:" + userVal,
			"--bind", "password:s:" + passVal,
			"--bind", "current:i:1",
			"--bind", "carrier_enabled:i:1",
			"--bind", "user_edited:i:1",
		}
		rc, out, errStr := runAndroidCmd(8*time.Second, "/system/bin/content", args...)
		if rc != 0 {
			return map[string]any{"ok": 0, "error": lastLine(errStr+"\n"+out, "新增 APN 失败")}
		}
		// Only activate immediately when caller explicitly passes apply=true (matches UI promise: save edits list only).
		applyNow, hasApply := parseBoolArg(req["apply"])
		if hasApply && applyNow {
			reRow := reCarrierUriRow
			if m := reRow.FindStringSubmatch(out); m != nil {
				_, _, _ = runAndroidCmd(6*time.Second, "/system/bin/content", "insert", "--uri", prefURI, "--bind", "apn_id:l:"+m[1])
			}
		}
	case "edit", "update":
		rowID, ok := parseAndroidRowID(jsonStr(req["id"]))
		if !ok {
			return map[string]any{"ok": 0, "error": "无效的 APN ID"}
		}
		apnVal := strings.TrimSpace(jsonStr(req["apn"]))
		nameVal := nonEmpty(jsonStr(req["name"]), apnVal)
		if apnVal == "" {
			return map[string]any{"ok": 0, "error": "APN 名称不能为空"}
		}
		pdp := nonEmpty(strings.ToUpper(jsonStr(req["pdptype"])), "IPV4V6")
		roamPdp := nonEmpty(strings.ToUpper(jsonStr(req["roaming"])), pdp)
		authCode := strToAndroidAuthCode(jsonStr(req["auth"]))
		args := []string{
			"update", "--uri", fmt.Sprintf("content://telephony/carriers/%d", rowID),
			"--bind", "name:s:" + nameVal,
			"--bind", "apn:s:" + apnVal,
			"--bind", "protocol:s:" + pdp,
			"--bind", "roaming_protocol:s:" + roamPdp,
			"--bind", fmt.Sprintf("authtype:i:%d", authCode),
			"--bind", "user:s:" + strings.TrimSpace(jsonStr(req["username"])),
			"--bind", "user_edited:i:1",
		}
		if passVal, hasPass := req["password"].(string); hasPass {
			args = append(args, "--bind", "password:s:"+passVal)
		}
		rc, out, errStr := runAndroidCmd(8*time.Second, "/system/bin/content", args...)
		if rc != 0 {
			return map[string]any{"ok": 0, "error": lastLine(errStr+"\n"+out, "修改 APN 失败")}
		}
	case "delete", "remove":
		rowID, ok := parseAndroidRowID(jsonStr(req["id"]))
		if !ok {
			return map[string]any{"ok": 0, "error": "无效的 APN ID"}
		}
		prefID, _ := queryPreferredApnID(subID)
		if prefID > 0 && rowID == prefID {
			return map[string]any{"ok": 0, "error": "当前正在使用的接入点不可删除"}
		}
		if rows, rerr := runContainerSQLiteJSON(b.baseDir, telephonyDBPath(),
			fmt.Sprintf("SELECT user_edited FROM carriers WHERE _id=%d LIMIT 1;", rowID)); rerr == nil && len(rows) > 0 {
			if jsonInt(rows[0]["user_edited"], 0) == 0 {
				return map[string]any{"ok": 0, "error": "系统预置运营商 APN 不可删除，仅支持删除自定义条目"}
			}
		}
		rc, out, errStr := runAndroidCmd(6*time.Second, "/system/bin/content", "delete", "--uri", fmt.Sprintf("content://telephony/carriers/%d", rowID))
		if rc != 0 {
			return map[string]any{"ok": 0, "error": lastLine(errStr+"\n"+out, "删除 APN 失败")}
		}
	default:
		return map[string]any{"ok": 0, "error": "不支持的 APN 操作: " + op}
	}

	invalidateModemCache()
	return b.handleApnGet(slot, true)
}

func emptyToNil(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.TrimSpace(s)
}

func nonEmpty(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return strings.TrimSpace(s)
}

func lastLine(s, def string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t != "" {
			return t
		}
	}
	return def
}

func jsonStr(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case json.Number:
		return x.String()
	default:
		return fmt.Sprintf("%v", v)
	}
}

func jsonInt(v any, def int) int {
	if v == nil {
		return def
	}
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n
		}
	}
	return def
}

func jsonInt64(v any, def int64) int64 {
	if v == nil {
		return def
	}
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int:
		return int64(x)
	case int64:
		return x
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n
		}
	}
	return def
}

// runContainerSQLiteJSON invokes the container's musl sqlite3 binary in read-only mode
// directly from host context (zero CGO, zero host sqlite3 dependency, safe with WAL).
func runContainerSQLiteJSON(baseDir, dbPath, query string) ([]map[string]any, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	rootfs := filepath.Join(baseDir, "rootfs")
	ld := filepath.Join(rootfs, "lib", "ld-musl-aarch64.so.1")
	sq := filepath.Join(rootfs, "usr", "bin", "sqlite3")
	if _, err := os.Stat(ld); err != nil {
		return nil, fmt.Errorf("container musl loader missing")
	}
	if _, err := os.Stat(sq); err != nil {
		return nil, fmt.Errorf("container sqlite3 missing")
	}
	libPath := filepath.Join(rootfs, "lib") + ":" + filepath.Join(rootfs, "usr", "lib")
	// Use -readonly with a 2s busy timeout so concurrent TelephonyProvider WAL writes never spuriously fail.
	rc, out, errStr := runAndroidCmd(5*time.Second, ld, "--library-path", libPath, sq, "-readonly", "-cmd", ".timeout 2000", "-json", dbPath, query)
	if rc != 0 {
		// Fallback for WAL/SHM readonly lock failures: retry with immutable URI read-only mode.
		uri := "file:" + dbPath + "?immutable=1"
		rc2, out2, errStr2 := runAndroidCmd(5*time.Second, ld, "--library-path", libPath, sq, "-json", uri, query)
		if rc2 != 0 {
			return nil, fmt.Errorf("sqlite3 rc=%d: %s", rc, lastLine(errStr+"\n"+errStr2, "query failed"))
		}
		out = out2
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return nil, nil
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return nil, err
	}
	return rows, nil
}
