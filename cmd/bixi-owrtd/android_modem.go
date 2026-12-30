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
)

type androidPhoneSnap struct {
	Slot              int
	SubID             int
	SimState          string // ready, locked, absent, unknown
	Operator          string
	PLMN              string
	VoiceReg          int
	DataReg           int
	DataConnState     int
	Roaming           bool
	Tech              string // NR_SA, LTE, etc.
	ChannelNum        int
	BandwidthsKHz     []int
	IsCA              bool
	OverrideNetwork   string
	NrRSRP            *int
	NrRSRQ            *int
	NrSINR            *int
	LteRSRP           *int
	LteRSRQ           *int
	LteSINR           *int
	LteRSSI           *int
	PCI               *int
	Carriers          []map[string]any
	Neighbors         []map[string]any
	Iface             string
	IPv4              string
	IPv6              string
	IMEI              string
	IMSI              string
	ICCID             string
	MSISDN            string
}

type androidModemSnap struct {
	TS            int64
	ActiveSlot    int
	DataEnabled   bool
	DataState     string
	DataIface     string
	DataAPN       string
	DataDNS       []string
	RadioPowered  bool
	Phones        [2]androidPhoneSnap
	IMEIs         []any
	FWModel       string
	FWRevision    string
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
	// Also parse active DNS from dumpsys connectivity if net.dns* empty
	if len(out) == 0 {
		rc, txt, _ := runAndroidCmd(3*time.Second, "/system/bin/dumpsys", "connectivity")
		if rc == 0 {
			re := regexp.MustCompile(`DnsAddresses:\s*\[\s*([^\]]+)\]`)
			for _, m := range re.FindAllStringSubmatch(txt, 4) {
				for _, tok := range strings.Split(m[1], ",") {
					add(strings.TrimPrefix(strings.TrimSpace(tok), "/"))
				}
			}
		}
	}
	return out
}

// nrArfcnToBandFreq converts 5G NR ARFCN to approximate (band, freqMHz) for common global/China NR bands.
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
	case arfcn >= 361000 && arfcn <= 376000:
		band = 3
	case arfcn >= 173800 && arfcn <= 178800:
		band = 5
	case arfcn >= 185000 && arfcn <= 192000:
		band = 8
	case arfcn >= 151600 && arfcn <= 160600:
		band = 28
	case arfcn >= 499200 && arfcn <= 537999:
		band = 41
	case arfcn >= 620000 && arfcn <= 653333:
		band = 78
	case arfcn >= 620000 && arfcn <= 680000:
		band = 77
	case arfcn >= 693334 && arfcn <= 733333:
		band = 79
	}
	return band, freq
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
		{3, 1200, 1949, 1805.0},
		{5, 2400, 2649, 869.0},
		{7, 2750, 3449, 2620.0},
		{8, 3450, 3799, 925.0},
		{20, 6150, 6449, 791.0},
		{28, 9210, 9659, 758.0},
		{34, 36200, 36349, 2010.0},
		{38, 37750, 38249, 2570.0},
		{39, 38250, 38649, 1880.0},
		{40, 38650, 39649, 2300.0},
		{41, 39650, 41589, 2496.0},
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
	reRoamingReg     = regexp.MustCompile(`mIsDataRoamingFromRegistration=(true|false)`)
	reRplmn          = regexp.MustCompile(`rRplmn=(\d{5,6})`)
	reMccMnc         = regexp.MustCompile(`mMcc\s*=\s*(\d{3})\s+mMnc\s*=\s*(\d{2,3})`)
	reNrSigBlock     = regexp.MustCompile(`CellSignalStrengthNr:\{([^}]+)\}`)
	reLteSigBlock    = regexp.MustCompile(`CellSignalStrengthLte:([^,}]+(?:,[^}]+)?)(?:,mNr=|}|android\.telephony)`)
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
	reCellInfoNr     = regexp.MustCompile(`CellInfoNr:\{[^}]*CellIdentityNr:\{[^}]*\}[^}]*CellSignalStrengthNr:\{[^}]*\}[^}]*\}`)
	reCellInfoLte    = regexp.MustCompile(`CellInfoLte:\{[^}]*CellIdentityLte:\{[^}]*\}[^}]*CellSignalStrengthLte:[^}]+`)
	reCellReg        = regexp.MustCompile(`mRegistered=(YES|NO)`)
	reCellPciVal     = regexp.MustCompile(`mPci\s*=\s*(\d+)`)
	reCellNrarfcn    = regexp.MustCompile(`mNrarfcn\s*=\s*(\d+)`)
	reCellEarfcn     = regexp.MustCompile(`mEarfcn\s*=\s*(\d+)`)
	reCellBwVal      = regexp.MustCompile(`mBandwidth\s*=\s*(\d+)`)
	reOverrideNet    = regexp.MustCompile(`overrideNetwork=([A-Za-z0-9_]+)`)
)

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

		var svcLine, sigLine, physLine, cellLine string
		for _, ln := range strings.Split(sec, "\n") {
			t := strings.TrimSpace(ln)
			switch {
			case strings.HasPrefix(t, "mServiceState=") && svcLine == "":
				svcLine = t
			case strings.HasPrefix(t, "mSignalStrength=") && sigLine == "":
				sigLine = t
			case strings.HasPrefix(t, "mDataConnectionState="):
				if m := reDataConn.FindStringSubmatch(t); m != nil {
					p.DataConnState, _ = strconv.Atoi(m[1])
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
			if m := reRoamingReg.FindStringSubmatch(svcLine); m != nil {
				p.Roaming = (m[1] == "true")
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
					p.NrRSRP = validIntPtr(x[1])
				}
				if x := reSsRsrq.FindStringSubmatch(blk); x != nil {
					p.NrRSRQ = validIntPtr(x[1])
				}
				if x := reSsSinr.FindStringSubmatch(blk); x != nil {
					p.NrSINR = validIntPtr(x[1])
				}
			}
			if m := reLteSigBlock.FindStringSubmatch(sigLine); m != nil {
				blk := m[1]
				if x := reLteRssi.FindStringSubmatch(blk); x != nil {
					p.LteRSSI = validIntPtr(x[1])
				}
				if x := reLteRsrp.FindStringSubmatch(blk); x != nil {
					p.LteRSRP = validIntPtr(x[1])
				}
				if x := reLteRsrq.FindStringSubmatch(blk); x != nil {
					p.LteRSRQ = validIntPtr(x[1])
				}
				if x := reLteRssnr.FindStringSubmatch(blk); x != nil {
					p.LteSINR = validIntPtr(x[1])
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
					if pv, _ := strconv.Atoi(m[1]); pv > 0 && pv < 1008 {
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

		// Fallback carrier from mServiceState if mPhysicalChannelConfigs had none
		if len(p.Carriers) == 0 && (p.ChannelNum > 0 || p.NrRSRP != nil || p.LteRSRP != nil) {
			rat := ""
			if strings.Contains(p.Tech, "NR") || p.NrRSRP != nil {
				rat = "NR"
			} else if strings.Contains(p.Tech, "LTE") || p.LteRSRP != nil {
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

		// Parse neighboring cells from mCellInfo
		if cellLine != "" {
			if m := reCellInfoLine.FindStringSubmatch(cellLine); m != nil {
				body := m[1]
				for _, blk := range reCellInfoNr.FindAllString(body, -1) {
					reg := ""
					if x := reCellReg.FindStringSubmatch(blk); x != nil {
						reg = x[1]
					}
					if reg == "YES" {
						if x := reCellPciVal.FindStringSubmatch(blk); x != nil && p.PCI == nil {
							if v := validIntPtr(x[1]); v != nil {
								p.PCI = v
							}
						}
						continue
					}
					n := map[string]any{"rat": "nr"}
					if x := reCellPciVal.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil {
							n["pci"] = *v
						}
					}
					if x := reCellNrarfcn.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil {
							n["arfcn"] = *v
							if band, _ := nrArfcnToBandFreq(*v); band > 0 {
								n["band"] = band
							}
						}
					}
					if x := reSsRsrp.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil {
							n["rsrp"] = *v
						}
					}
					if x := reSsRsrq.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil {
							n["rsrq"] = *v
						}
					}
					if x := reSsSinr.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil {
							n["sinr"] = *v
						}
					}
					if n["rsrp"] != nil || n["pci"] != nil {
						p.Neighbors = append(p.Neighbors, n)
					}
				}
				for _, blk := range reCellInfoLte.FindAllString(body, -1) {
					reg := ""
					if x := reCellReg.FindStringSubmatch(blk); x != nil {
						reg = x[1]
					}
					if reg == "YES" {
						if x := reCellPciVal.FindStringSubmatch(blk); x != nil && p.PCI == nil {
							if v := validIntPtr(x[1]); v != nil {
								p.PCI = v
							}
						}
						continue
					}
					n := map[string]any{"rat": "lte"}
					if x := reCellPciVal.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil {
							n["pci"] = *v
						}
					}
					if x := reCellEarfcn.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil {
							n["arfcn"] = *v
							n["earfcn"] = *v
							if band, _ := lteEarfcnToBandFreq(*v); band > 0 {
								n["band"] = band
							}
						}
					}
					if x := reLteRsrp.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil {
							n["rsrp"] = *v
						}
					}
					if x := reLteRsrq.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil {
							n["rsrq"] = *v
						}
					}
					if x := reLteRssnr.FindStringSubmatch(blk); x != nil {
						if v := validIntPtr(x[1]); v != nil {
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
	Name string
	IPv4 string
	IPv6 string
	Up   bool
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
		ri := rmnetInfo{Name: ifc.Name, Up: (ifc.Flags & net.FlagUp) != 0}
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

func detectActiveCellular(rmnets []rmnetInfo) (iface, ipv4, ipv6, apn string) {
	// Parse dumpsys connectivity for active CELLULAR LinkProperties
	rc, out, _ := runAndroidCmd(3*time.Second, "/system/bin/dumpsys", "connectivity")
	if rc == 0 {
		reBlock := regexp.MustCompile(`LinkProperties\s*\{\s*InterfaceName:\s*(rmnet_data\d+)[^}]*\}`)
		reApn := regexp.MustCompile(`ExtraInfo:\s*"?([A-Za-z0-9._-]+)"?`)
		if m := reApn.FindStringSubmatch(out); m != nil && m[1] != "none" {
			apn = m[1]
		}
		for _, m := range reBlock.FindAllStringSubmatch(out, -1) {
			name := m[1]
			for _, r := range rmnets {
				if r.Name == name && (r.IPv4 != "" || r.IPv6 != "") {
					return r.Name, r.IPv4, r.IPv6, apn
				}
			}
		}
	}
	// Fallback: pick rmnet_data* with global IPv4+IPv6 or IPv4
	for _, r := range rmnets {
		if r.IPv4 != "" && r.IPv6 != "" {
			return r.Name, r.IPv4, r.IPv6, apn
		}
	}
	for _, r := range rmnets {
		if r.IPv4 != "" {
			return r.Name, r.IPv4, r.IPv6, apn
		}
	}
	for _, r := range rmnets {
		if r.IPv6 != "" {
			return r.Name, r.IPv4, r.IPv6, apn
		}
	}
	return "rmnet_data0", "", "", apn
}

func telephonyDBPath() string {
	for _, p := range []string{
		"/data/user_de/0/com.android.providers.telephony/databases/telephony.db",
		"/data/data/com.android.providers.telephony/databases/telephony.db",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "/data/user_de/0/com.android.providers.telephony/databases/telephony.db"
}

func readSimInfoFromDB(baseDir string) map[int]struct {
	Slot   int
	ICCID  string
	IMSI   string
	Number string
	Name   string
} {
	res := map[int]struct {
		Slot   int
		ICCID  string
		IMSI   string
		Number string
		Name   string
	}{}
	dbPath := telephonyDBPath()
	rows, err := runContainerSQLiteJSON(baseDir, dbPath,
		"SELECT _id, sim_id, icc_id, imsi, number, display_name FROM siminfo WHERE sim_id >= 0 ORDER BY sim_id ASC LIMIT 4;")
	if err != nil {
		rows, err = runContainerSQLiteJSON(baseDir, dbPath,
			"SELECT _id, sim_id, icc_id, number, display_name FROM siminfo WHERE sim_id >= 0 ORDER BY sim_id ASC LIMIT 4;")
		if err != nil {
			return res
		}
	}
	for _, r := range rows {
		subID := jsonInt(r["_id"], -1)
		slot := jsonInt(r["sim_id"], -1)
		if subID >= 0 && (slot == 0 || slot == 1) {
			res[subID] = struct {
				Slot   int
				ICCID  string
				IMSI   string
				Number string
				Name   string
			}{
				Slot:   slot,
				ICCID:  jsonStr(r["icc_id"]),
				IMSI:   jsonStr(r["imsi"]),
				Number: jsonStr(r["number"]),
				Name:   jsonStr(r["display_name"]),
			}
		}
	}
	return res
}

func readAndroidModemSnap(baseDir string, force bool) *androidModemSnap {
	modemMu.Lock()
	if !force && modemCache != nil && time.Since(modemCacheAt) < modemCacheTTL {
		cp := *modemCache
		modemMu.Unlock()
		return &cp
	}
	modemMu.Unlock()

	snap := &androidModemSnap{
		TS:           time.Now().Unix(),
		ActiveSlot:   0,
		RadioPowered: getprop("persist.radio.airplane_mode_on") != "1",
		DataDNS:      detectAndroidDNS(),
		FWModel:      getprop("ro.product.marketname"),
		FWRevision:   getprop("ro.build.version.incremental"),
		IMEIs:        []any{nil, nil},
	}
	if snap.FWModel == "" {
		snap.FWModel = "Xiaomi MIX Flip 2"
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

	// Merge SIM properties & telephony.db siminfo (located under /data/user_de/0 on Android 14-17)
	simInfo := readSimInfoFromDB(baseDir)
	for subID, info := range simInfo {
		if info.Slot == 0 || info.Slot == 1 {
			p := &snap.Phones[info.Slot]
			p.SubID = subID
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
			case "PIN_REQUIRED", "PUK_REQUIRED", "NETWORK_LOCKED":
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

	// Determine active data slot from mDataConnectionState==2 (CONNECTED) or settings
	activeFound := false
	for s := 0; s < 2; s++ {
		if snap.Phones[s].DataConnState == 2 {
			snap.ActiveSlot = s
			activeFound = true
			break
		}
	}
	if !activeFound {
		_, subOut, _ := runAndroidCmd(2*time.Second, "/system/bin/settings", "get", "global", "multi_sim_data_call")
		if subID, err := strconv.Atoi(strings.TrimSpace(subOut)); err == nil {
			if info, ok := simInfo[subID]; ok {
				snap.ActiveSlot = info.Slot
			}
		}
	}

	// Mobile data enabled setting
	_, mdOut, _ := runAndroidCmd(2*time.Second, "/system/bin/settings", "get", "global", "mobile_data")
	snap.DataEnabled = strings.TrimSpace(mdOut) != "0"

	rmnets := scanRmnetIfaces()
	iface, ip4, ip6, apn := detectActiveCellular(rmnets)
	snap.DataIface = iface
	snap.DataAPN = apn
	if ip4 != "" || ip6 != "" || snap.Phones[snap.ActiveSlot].DataConnState == 2 {
		snap.DataState = "connected"
	} else if snap.DataEnabled {
		snap.DataState = "disconnected"
	} else {
		snap.DataState = "disabled"
	}
	snap.Phones[snap.ActiveSlot].Iface = iface
	snap.Phones[snap.ActiveSlot].IPv4 = ip4
	snap.Phones[snap.ActiveSlot].IPv6 = ip6

	// Populate dual-SIM IMEIs (cached: QMI DMS 0x0025 primary + Xiaomi/Android fallbacks)
	imeis := readAndroidIMEIs()
	for s := 0; s < 2; s++ {
		if imeis[s] != "" {
			snap.Phones[s].IMEI = imeis[s]
			snap.IMEIs[s] = imeis[s]
		}
	}

	modemMu.Lock()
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
	if qmiIMEILoaded && (qmiIMEICache[0] != "" || qmiIMEICache[1] != "") {
		out := qmiIMEICache
		qmiIMEIMu.Unlock()
		return out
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
			re15 := regexp.MustCompile(`\b(\d{15})\b`)
			var found []string
			seen := map[string]bool{}
			for _, m := range re15.FindAllStringSubmatch(txt, -1) {
				cand := m[1]
				if isValidIMEI(cand) && !seen[cand] {
					seen[cand] = true
					found = append(found, cand)
				}
			}
			for s := 0; s < 2 && s < len(found); s++ {
				if out[s] == "" {
					out[s] = found[s]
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
					if imei := parseParcelStringDigits(txt); imei != "" {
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
	}
	qmiIMEIMu.Unlock()
	return out
}

func invalidateModemCache() {
	modemMu.Lock()
	modemCache = nil
	modemMu.Unlock()
	qmiOpMu.Lock()
	qmiLiveCache = map[int]qmiLiveCacheEntry{}
	qmiOpMu.Unlock()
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
		"ok":             true,
		"available":      true,
		"radio_powered":  s.RadioPowered,
		"active_slot":    s.ActiveSlot,
		"state":          ap.SimState,
		"operator":       emptyToNil(ap.Operator),
		"plmn":           emptyToNil(ap.PLMN),
		"data_enabled":   s.DataEnabled,
		"data_state":     s.DataState,
		"data_interface": s.DataIface,
		"data_apn":       emptyToNil(s.DataAPN),
		"data_address":   emptyToNil(ap.IPv4),
		"data_dns":       s.DataDNS,
		"data_since":     dataSinceEpoch,
		"sim_states":     simStates,
		"imeis":          s.IMEIs,
		"ims":            "registered",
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
		if ql.Serving.HasRoaming {
			roaming = ql.Serving.Roaming
		}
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

	tech := ""
	switch {
	case strings.Contains(p.Tech, "NR"):
		tech = "5G"
	case strings.Contains(p.Tech, "LTE"):
		tech = "4G"
	case strings.Contains(p.Tech, "UMTS") || strings.Contains(p.Tech, "HSPA"):
		tech = "3G"
	case strings.Contains(p.Tech, "GSM") || strings.Contains(p.Tech, "EDGE"):
		tech = "2G"
	}
	if ql != nil && ql.Serving.Valid && ql.Serving.Registration == 1 {
		for _, r := range ql.Serving.Radios {
			switch r {
			case nasRadio5GNR:
				tech = "5G"
			case nasRadioLTE:
				if tech != "5G" {
					tech = "4G"
				}
			case nasRadioUMTS, nasRadioTDSCDMA:
				if tech == "" || tech == "2G" {
					tech = "3G"
				}
			case nasRadioGSM:
				if tech == "" {
					tech = "2G"
				}
			}
		}
	}

	// Merge signal: prefer live QMI NAS 0x004F + 0x0043, fill missing fields from dumpsys telephony.registry
	sig := map[string]any{}
	nrSig := map[string]any{}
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

	// Merge carriers: prefer live QMI NAS (0x0031 + 0x00D2 + 0x0148 + 0x00AC), fall back to dumpsys
	carriers := p.Carriers
	nrCount := 0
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
		if nrCount >= 2 {
			caSummary = fmt.Sprintf("%dCC NR-CA", nrCount)
		}
	}
	// If QMI 0x0031/0x00D2 reported NR carrier(s), ensure tech reflects 5G
	hasNRCarrier := false
	hasLTECarrier := false
	for _, c := range carriers {
		if c["rat"] == "NR" {
			hasNRCarrier = true
		} else if c["rat"] == "LTE" {
			hasLTECarrier = true
		}
	}
	if hasNRCarrier {
		tech = "5G"
	}

	// Merge cell_location & neighbors
	cellLoc := map[string]any{}
	neighbors := make([]map[string]any, 0, len(p.Neighbors))
	if ql != nil && len(ql.CellLoc.Neighbors) > 0 {
		neighbors = append(neighbors, ql.CellLoc.Neighbors...)
	}
	// Append dumpsys neighbors not already present (e.g. NR neighbors when 0x0043 only returns LTE neighbors)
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

	if tech == "5G" || hasNRCarrier || len(nrSig) > 0 || (ql != nil && ql.CellLoc.HasNR) {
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
		if nrCl["pci"] == nil && p.PCI != nil {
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
	if tech == "5G" || hasNRCarrier {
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

	cfun := 1
	if !s.RadioPowered {
		cfun = 0
	}

	ident := map[string]any{
		"imei":          emptyToNil(p.IMEI),
		"imsi":          emptyToNil(p.IMSI),
		"iccid":         emptyToNil(p.ICCID),
		"msisdn":        emptyToNil(p.MSISDN),
		"msisdn_source": "android",
	}

	is5ga := nrCount >= 2 || (hasNRCarrier && (p.OverrideNetwork == "NR_ADVANCED" || p.IsCA))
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
		"ca_summary":    caSummary,
		"is_5ga":        is5ga,
		"nr_rrc":        nrRRC,
		"lte_rrc":       lteRRC,
		"wds": map[string]any{
			"apn": emptyToNil(s.DataAPN),
		},
		"firmware": map[string]any{
			"manufacturer": "Xiaomi",
			"model":        s.FWModel,
			"revision":     s.FWRevision,
			"sw_version":   s.FWRevision,
		},
		"ident": ident,
		"imeis": s.IMEIs,
		"dmail": map[string]any{
			"available":      true,
			"attached":       p.DataReg == 0 || (ql != nil && ql.Serving.PSAttach == 1),
			"active_slot":    s.ActiveSlot,
			"data_enabled":   s.DataEnabled,
			"data_state":     s.DataState,
			"data_interface": s.DataIface,
			"data_apn":       emptyToNil(s.DataAPN),
			"data_dns":       s.DataDNS,
			"data_since":     dataSinceEpoch,
			"sim_states":     dmail["sim_states"],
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
	return map[string]any{"ok": true, "active_slot": s.ActiveSlot, "slots": slots}
}

func (b *BridgeServer) handleSimRadioGet() map[string]any {
	s := readAndroidModemSnap(b.baseDir, false)
	on := s.RadioPowered
	return map[string]any{
		"ok":             1,
		"enabled":        []bool{on, on},
		"supported":      []bool{true, true},
		"dsds_supported": false,
		"dsds_enabled":   true,
	}
}

func (b *BridgeServer) handleSimPinGet(slot int) map[string]any {
	s := readAndroidModemSnap(b.baseDir, false)
	st := s.Phones[slot].SimState
	switch st {
	case "absent":
		return map[string]any{"ok": 0, "error": "未检测到 SIM 卡"}
	case "locked":
		return map[string]any{"ok": 1, "state": "SIM PIN", "enabled": true, "retries": map[string]any{}}
	case "ready":
		return map[string]any{"ok": 1, "state": "READY", "enabled": nil, "retries": map[string]any{}}
	default:
		return map[string]any{"ok": 0, "error": "暂未读取到 SIM 卡状态"}
	}
}

func (b *BridgeServer) handleDataSet(on bool) map[string]any {
	arg := "disable"
	if on {
		arg = "enable"
	}
	rc, out, errStr := runAndroidCmd(10*time.Second, "/system/bin/svc", "data", arg)
	if rc != 0 {
		return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out, "svc data failed")}
	}
	invalidateModemCache()
	return map[string]any{"ok": true, "enabled": on}
}

func (b *BridgeServer) handleDataSimSet(slot int) map[string]any {
	s := readAndroidModemSnap(b.baseDir, true)
	subID := s.Phones[slot].SubID
	if subID <= 0 {
		return map[string]any{"ok": false, "error": fmt.Sprintf("未找到卡槽 %d 的有效订阅 ID，请在系统设置切换默认上网卡", slot+1)}
	}
	rc, out, errStr := runAndroidCmd(8*time.Second, "/system/bin/settings", "put", "global", "multi_sim_data_call", strconv.Itoa(subID))
	if rc != 0 {
		return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out, "切换上网卡失败")}
	}
	invalidateModemCache()
	return map[string]any{"ok": true, "slot": slot, "sub_id": subID}
}

func (b *BridgeServer) handleRadioSet(on bool) map[string]any {
	val := "1"
	state := "true"
	if on {
		val = "0"
		state = "false"
	}
	_, _, _ = runAndroidCmd(6*time.Second, "/system/bin/settings", "put", "global", "airplane_mode_on", val)
	rc, out, errStr := runAndroidCmd(8*time.Second, "/system/bin/am", "broadcast", "-a", "android.intent.action.AIRPLANE_MODE", "--ez", "state", state)
	if rc != 0 {
		return map[string]any{"ok": false, "error": lastLine(errStr+"\n"+out, "切换飞行模式失败")}
	}
	invalidateModemCache()
	return map[string]any{"ok": true, "enabled": on}
}

func (b *BridgeServer) bandLocksPath() string {
	return filepath.Join(b.stateDir(), "band-locks.json")
}

func (b *BridgeServer) loadBandLockEntry(slot int) map[string]any {
	raw := readJSONMap(b.bandLocksPath())
	if raw == nil {
		return map[string]any{"auto_apply": true, "lte": "", "nr": ""}
	}
	slots, _ := raw["slots"].(map[string]any)
	if slots == nil {
		return map[string]any{"auto_apply": true, "lte": "", "nr": ""}
	}
	entry, _ := slots[strconv.Itoa(slot)].(map[string]any)
	if entry == nil {
		return map[string]any{"auto_apply": true, "lte": "", "nr": ""}
	}
	out := map[string]any{"auto_apply": true, "lte": "", "nr": ""}
	if v, ok := entry["auto_apply"].(bool); ok {
		out["auto_apply"] = v
	}
	if v, ok := entry["lte"].(string); ok {
		out["lte"] = v
	}
	if v, ok := entry["nr"].(string); ok {
		out["nr"] = v
	}
	return out
}

func (b *BridgeServer) saveBandLockEntry(slot int, patch map[string]any) error {
	raw := readJSONMap(b.bandLocksPath())
	if raw == nil {
		raw = map[string]any{"version": 1, "slots": map[string]any{}}
	}
	slots, _ := raw["slots"].(map[string]any)
	if slots == nil {
		slots = map[string]any{}
	}
	cur := b.loadBandLockEntry(slot)
	for k, v := range patch {
		cur[k] = v
	}
	slots[strconv.Itoa(slot)] = cur
	raw["version"] = 1
	raw["slots"] = slots
	return writeJSONAtomic(b.bandLocksPath(), raw)
}

func (b *BridgeServer) replayBandLocks() {
	for slot := 0; slot < 2; slot++ {
		entry := b.loadBandLockEntry(slot)
		autoApply, _ := entry["auto_apply"].(bool)
		if !autoApply {
			continue
		}
		for _, kind := range []string{"lte", "nr"} {
			if val, ok := entry[kind].(string); ok && strings.TrimSpace(val) != "" {
				_ = b.handleLockSet(slot, kind, val)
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
			label = "sa"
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
	if gran == "SA + NSA" || gran == "NSA Only" {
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

	return map[string]any{
		"ok":         true,
		"ts":         time.Now().Unix(),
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
			"raw":    fmt.Sprintf("ext=%s;b64=%s", formatBandsCSV(extLTE), formatBandsCSV(lte64)),
		},
		"nr": map[string]any{
			"locked": nrLocked,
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
		"ims_state":   "registered",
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
		return map[string]any{"ok": false, "error": "原厂 HyperOS 请在系统 SIM 卡设置中开关 VoLTE/VoNR"}
	}

	// Fetch hardware caps ahead of locking NAS mutex when needed for default/reset
	var hwCaps qmiBandCaps
	needCaps := k == "reset" || ((k == "lte" || k == "nr" || k == "nr_sa" || k == "nr_nsa") && (v == "" || strings.EqualFold(v, "auto") || strings.EqualFold(v, "default") || strings.EqualFold(v, "all")))
	if needCaps {
		if c, err := queryQmiBandCaps(slot); err == nil {
			hwCaps = c
		}
	}

	qmiOpMu.Lock()
	nas, err := openNasForSlot(slot)
	if err != nil {
		qmiOpMu.Unlock()
		return map[string]any{"ok": false, "error": fmt.Sprintf("QRTR QMI NAS 连接失败: %v", err)}
	}
	defer func() {
		nas.close()
		qmiOpMu.Unlock()
	}()

	var applyErr error
	switch k {
	case "mode":
		mAuto := ratModeAutoAll
		m4G := ratModeLTEOnly
		m5GLTE := ratModeNR5GLTE
		m5GOnly := ratModeNROnly
		nrBoth := nasNrModeBoth
		nrSA := nasNrModeSAOnly
		nrNSA := nasNrModeNSAOnly
		switch strings.ToLower(v) {
		case "auto", "5g":
			applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &mAuto, NRMode: &nrBoth})
		case "4g", "lte":
			applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &m4G})
		case "sa":
			applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &m5GLTE, NRMode: &nrSA})
		case "nr_only", "5g_only", "nr_sa":
			applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &m5GOnly, NRMode: &nrSA})
		case "nsa":
			applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &m5GLTE, NRMode: &nrNSA})
		default:
			return map[string]any{"ok": false, "error": "不支持的网络模式: " + v}
		}

	case "endc":
		m5GLTE := ratModeNR5GLTE
		nrBoth := nasNrModeBoth
		nrSA := nasNrModeSAOnly
		switch strings.ToLower(v) {
		case "on", "1", "true":
			applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &m5GLTE, NRMode: &nrBoth})
		case "off", "0", "false":
			applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{ModePref: &m5GLTE, NRMode: &nrSA})
		default:
			return map[string]any{"ok": false, "error": "endc 须为 on 或 off"}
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
				return map[string]any{"ok": false, "error": "无效的 LTE 频段列表: " + v}
			}
			savedVal = formatBandsCSV(bands)
		}
		applyErr = applyQmiSelUpdate(nas, qmiSelUpdate{
			ExtLTE:     bandsToMaskWords(bands, 4),
			PreferExtL: len(hwCaps.LTEBands) > 0 && hwCaps.LTEBands[len(hwCaps.LTEBands)-1] > 64,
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
				return map[string]any{"ok": false, "error": "无效的 NR 频段列表: " + v}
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
			if err1 != nil {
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
				return map[string]any{"ok": false, "error": "LTE 锁小区格式须为 lte:EARFCN,PCI"}
			}
			earfcn, e1 := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 32)
			pci, e2 := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 16)
			if e1 != nil || e2 != nil || pci > 503 {
				return map[string]any{"ok": false, "error": "LTE PCI 须为 0..503"}
			}
			applyErr = setQmiLteCellLock(nas, uint32(earfcn), uint16(pci))
		case strings.HasPrefix(low, "nr:"):
			parts := strings.Split(strings.TrimPrefix(low, "nr:"), ",")
			if len(parts) < 1 || len(parts) > 4 {
				return map[string]any{"ok": false, "error": "NR 锁小区格式须为 nr:ARFCN[,PCI[,SCS[,BAND]]]"}
			}
			arfcn, e1 := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 32)
			if e1 != nil || arfcn == 0 {
				return map[string]any{"ok": false, "error": "无效的 NR ARFCN 频点"}
			}
			scs := uint32(30)
			if arfcn >= 2016667 {
				scs = 120
			}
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
					return map[string]any{"ok": false, "error": "NR PCI 须为 0..1007"}
				}
				bandInt, _ := nrArfcnToBandFreq(int(arfcn))
				band := uint16(bandInt)
				if len(parts) >= 4 && strings.TrimSpace(parts[3]) != "" {
					bs := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(parts[3])), "n")
					if parsed, err := strconv.ParseUint(bs, 10, 16); err == nil {
						band = uint16(parsed)
					}
				}
				if band == 0 {
					return map[string]any{"ok": false, "error": "无法自动推断 NR 频段，请使用 nr:ARFCN,PCI,SCS,BAND"}
				}
				applyErr = setQmiNrCellLockPCI(nas, uint32(arfcn), uint16(pci), scs, band)
			}
		default:
			return map[string]any{"ok": false, "error": "不支持的小区锁格式: " + v}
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
			PreferExtL: len(lteBands) > 0 && lteBands[len(lteBands)-1] > 64,
		}
		if hwCaps.LegacyMask != 0 {
			lm := hwCaps.LegacyMask
			upd.BandPref = &lm
		}
		applyErr = applyQmiSelUpdate(nas, upd)
		_ = clearQmiLteCellLock(nas)
		_ = clearQmiNrCellLock(nas)
		if applyErr == nil {
			_ = b.saveBandLockEntry(slot, map[string]any{"lte": "", "nr": ""})
		}

	default:
		return map[string]any{"ok": false, "error": "不支持的锁频类型: " + k}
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
		{"id": "automatic", "name": "SIM 默认", "apn": "", "pdptype": "IPV4V6", "roaming": "IPV4V6", "auth": "none", "username": "", "attach": "0", "has_password": false},
		{"id": "cmnet", "name": "中国移动 (CMNET)", "apn": "cmnet", "pdptype": "IPV4V6", "roaming": "IPV4V6", "auth": "none", "username": "", "attach": "0", "has_password": false},
		{"id": "unicom_3gnet", "name": "中国联通 (3GNET)", "apn": "3gnet", "pdptype": "IPV4V6", "roaming": "IPV4V6", "auth": "none", "username": "", "attach": "0", "has_password": false},
		{"id": "ctnet", "name": "中国电信 (CTNET)", "apn": "ctnet", "pdptype": "IPV4V6", "roaming": "IPV4V6", "auth": "none", "username": "", "attach": "0", "has_password": false},
		{"id": "cbnet", "name": "中国广电 (CBNET)", "apn": "cbnet", "pdptype": "IPV4V6", "roaming": "IPV4V6", "auth": "none", "username": "", "attach": "0", "has_password": false},
	}
}

func (b *BridgeServer) handleApnGet() map[string]any {
	s := readAndroidModemSnap(b.baseDir, false)
	profiles := defaultApnProfiles()
	// Best-effort read current carrier APNs from Android telephony.db
	if rows, err := runContainerSQLiteJSON(b.baseDir,
		telephonyDBPath(),
		"SELECT _id, name, apn, protocol, roaming_protocol, type, current FROM carriers WHERE current=1 AND apn IS NOT NULL AND apn != '' LIMIT 12;"); err == nil && len(rows) > 0 {
		profiles = nil
		for _, r := range rows {
			apnName := jsonStr(r["apn"])
			profiles = append(profiles, map[string]any{
				"id":           fmt.Sprintf("android_%d", jsonInt(r["_id"], 0)),
				"name":         jsonStr(r["name"]),
				"apn":          apnName,
				"pdptype":      nonEmpty(jsonStr(r["protocol"]), "IPV4V6"),
				"roaming":      nonEmpty(jsonStr(r["roaming_protocol"]), "IPV4V6"),
				"auth":         "none",
				"username":     "",
				"attach":       "0",
				"has_password": false,
				"current":      strings.EqualFold(apnName, s.DataAPN),
			})
		}
	}
	if len(profiles) > 0 {
		hasCur := false
		for _, p := range profiles {
			if p["current"] == true {
				hasCur = true
			}
		}
		if !hasCur {
			profiles[0]["current"] = true
		}
	}
	return map[string]any{
		"ok":         1,
		"data_sim":   s.ActiveSlot,
		"connected":  s.DataState == "connected",
		"connecting": false,
		"remembered": false,
		"current": map[string]any{
			"apn":     s.DataAPN,
			"pdptype": "IPV4V6",
		},
		"profiles": profiles,
	}
}

func (b *BridgeServer) handleApnSet() map[string]any {
	return map[string]any{"ok": 0, "error": "原厂 HyperOS 请在「系统设置 → 移动网络 → 接入点名称 (APN)」中修改"}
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
	// Use URI immutable/ro mode? On Android WAL mode, normal -readonly works cleanly without mutating DB.
	rc, out, errStr := runAndroidCmd(5*time.Second, ld, "--library-path", libPath, sq, "-readonly", "-json", dbPath, query)
	if rc != 0 {
		return nil, fmt.Errorf("sqlite3 rc=%d: %s", rc, lastLine(errStr, "query failed"))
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
