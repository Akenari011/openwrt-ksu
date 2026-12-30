package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const realMixFlip2RegistrySample = `
  Phone Id=0
    mServiceState={mVoiceRegState=0(IN_SERVICE), mDataRegState=0(IN_SERVICE), mChannelNumber=627264, duplexMode()=2, mCellBandwidths=[], mOperatorAlphaLong=中国联通, mOperatorAlphaShort=中国联通, isManualNetworkSelection=false(automatic), getRilVoiceRadioTechnology=20(NR_SA), getRilDataRadioTechnology=20(NR_SA), mCssIndicator=unsupported, mIsEmergencyOnly=false, isUsingCarrierAggregation=false, mArfcnRsrpBoost=0, mNetworkRegistrationInfos=[NetworkRegistrationInfo{ domain=PS transportType=WWAN registrationState=HOME networkRegistrationState=HOME roamingType=NOT_ROAMING accessNetworkTechnology=NR rejectCause=0 cellIdentity=CellIdentityNr:{ mMcc = 460 mMnc = 01 mAlphaLong = 中国联通 mAlphaShort = 中国联通 } rRplmn=46001}], mIsDataRoamingFromRegistration=false}
    mSignalStrength=SignalStrength:{mCdma=invalid,mGsm=invalid,mWcdma=invalid,mTdscdma=invalid,mLte=invalid,mNr=CellSignalStrengthNr:{ csiRsrp = 2147483647 ssRsrp = -91 ssRsrq = -12 ssSinr = 28 miuiLevel = 4 level = 1 },primary=CellSignalStrengthNr,mNrAsPrimaryInNrNsa=false}
    mDataConnectionState=2
    mCellInfo=[CellInfoNr:{ mRegistered=YES mTimeStamp=2962433972796ns mCellConnectionStatus=0 CellIdentityNr:{ mMcc = 460 mMnc = 01 } CellSignalStrengthNr:{ ssRsrp = -84 ssRsrq = -10 ssSinr = 28 } }]
    mPhysicalChannelConfigs=[{mConnectionStatus=PrimaryServing,mCellBandwidthDownlinkKhz=100000,mCellBandwidthUplinkKhz=0,mNetworkType=NR,mFrequencyRange=MID,mDownlinkChannelNumber=627264,mUplinkChannelNumber=0,mPhysicalCellId=123,mBand=78}]
  Phone Id=1
    mServiceState={mVoiceRegState=0(IN_SERVICE), mDataRegState=0(IN_SERVICE), mChannelNumber=1850, duplexMode()=1, mCellBandwidths=[20000], mOperatorAlphaLong=中国联通, mOperatorAlphaShort=中国联通, getRilVoiceRadioTechnology=14(LTE), getRilDataRadioTechnology=14(LTE), rRplmn=46001, mIsDataRoamingFromRegistration=true}
    mSignalStrength=SignalStrength:{mLte=CellSignalStrengthLte: rssi=-57 rsrp=-80 rsrq=-4 rssnr=17 cqi=2147483647,mNr=invalid,primary=CellSignalStrengthLte}
    mDataConnectionState=0
    mCellInfo=[CellInfoLte:{mRegistered=YES CellIdentityLte:{ mBandwidth=20000 mMcc=460 mMnc=11 } CellSignalStrengthLte: rssi=-51 rsrp=-71 rsrq=-4 rssnr=2147483647}, CellInfoLte:{mRegistered=NO CellIdentityLte:{ mBandwidth=2147483647 } CellSignalStrengthLte: rssi=-57 rsrp=-86 rsrq=-15 rssnr=2147483647}]
    mPhysicalChannelConfigs=[{mConnectionStatus=PrimaryServing,mCellBandwidthDownlinkKhz=20000,mCellBandwidthUplinkKhz=0,mNetworkType=LTE,mDownlinkChannelNumber=0,mPhysicalCellId=330,mBand=0}]
`

func TestParseRealMixFlip2TelephonyRegistry(t *testing.T) {
	phones := parseTelephonyRegistry(realMixFlip2RegistrySample)

	p0 := phones[0]
	if p0.Tech != "NR_SA" || p0.Operator != "中国联通" || p0.PLMN != "46001" {
		t.Fatalf("unexpected slot 0 basics: %+v", p0)
	}
	if p0.ChannelNum != 627264 || p0.NrRSRP == nil || *p0.NrRSRP != -91 || p0.NrSINR == nil || *p0.NrSINR != 28 {
		t.Fatalf("unexpected slot 0 NR signal: %+v", p0)
	}
	if len(p0.Carriers) != 1 || p0.Carriers[0]["band_name"] != "n78" || p0.Carriers[0]["bw_mhz"] != 100.0 {
		t.Fatalf("unexpected slot 0 carrier: %+v", p0.Carriers)
	}

	p1 := phones[1]
	if p1.Tech != "LTE" || !p1.Roaming || p1.ChannelNum != 1850 {
		t.Fatalf("unexpected slot 1 basics: %+v", p1)
	}
	if p1.LteRSRP == nil || *p1.LteRSRP != -80 || p1.PCI == nil || *p1.PCI != 330 {
		t.Fatalf("unexpected slot 1 LTE signal/PCI: %+v", p1)
	}
	if len(p1.Carriers) != 1 || p1.Carriers[0]["band_name"] != "B3" || p1.Carriers[0]["bw_mhz"] != 20.0 {
		t.Fatalf("unexpected slot 1 carrier: %+v", p1.Carriers)
	}
	if len(p1.Neighbors) != 1 || p1.Neighbors[0]["rsrp"] != -86 {
		t.Fatalf("unexpected slot 1 neighbors: %+v", p1.Neighbors)
	}
}

func TestBandConversions(t *testing.T) {
	b, f := nrArfcnToBandFreq(627264)
	if b != 78 || f < 3400 || f > 3420 {
		t.Fatalf("expected n78 ~3408.96 MHz, got band=%d freq=%.2f", b, f)
	}
	b41, _ := nrArfcnToBandFreq(504990)
	if b41 != 41 {
		t.Fatalf("expected n41, got %d", b41)
	}
	lb, lf := lteEarfcnToBandFreq(1850)
	if lb != 3 || lf != 1870.0 {
		t.Fatalf("expected B3 1870.0 MHz, got band=%d freq=%.1f", lb, lf)
	}
}

func TestBridgeUnixSocketRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	b := NewBridgeServer(tmp)
	b.allowSelfUIDForTest = true
	if err := b.Start(); err != nil {
		t.Fatalf("bridge start: %v", err)
	}
	defer b.Close()

	call := func(req string) map[string]any {
		conn, err := net.Dial("unix", b.sockPath)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		_, _ = conn.Write([]byte(req + "\n"))
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(line, &out); err != nil {
			t.Fatalf("unmarshal %q: %v", string(line), err)
		}
		return out
	}

	resp := call(`{"action":"ping"}`)
	if resp["ok"] != true || resp["backend"] != "android-hyperos" {
		t.Fatalf("unexpected ping response: %+v", resp)
	}
	ttl := call(`{"action":"ttl_get"}`)
	if jsonInt(ttl["ok"], 0) != 1 || ttl["backend"] != "iptables" {
		t.Fatalf("unexpected ttl_get response: %+v", ttl)
	}
	idle := call(`{"action":"hotspot_idle_set","minutes":30}`)
	if idle["ok"] != true || jsonInt(idle["minutes"], 0) != 30 {
		t.Fatalf("unexpected hotspot_idle_set response: %+v", idle)
	}
	bad := call(`{"action":"nonexistent"}`)
	if bad["ok"] != false {
		t.Fatalf("expected unsupported action error: %+v", bad)
	}
}

func TestExtractTarGzBlocksTraversal(t *testing.T) {
	tmp := t.TempDir()
	tgz := filepath.Join(tmp, "evil.tar.gz")
	f, err := os.Create(tgz)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	payload := []byte("owned")
	_ = tw.WriteHeader(&tar.Header{Name: "../../etc/evil", Mode: 0o644, Size: int64(len(payload))})
	_, _ = tw.Write(payload)
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	dst := filepath.Join(tmp, "out")
	_ = os.MkdirAll(dst, 0o755)
	err = extractTarGz(tgz, dst)
	if err == nil || !strings.Contains(err.Error(), "unsafe tar path") {
		t.Fatalf("expected traversal rejection, got %v", err)
	}
}

func TestCopyTreeFileAndDir(t *testing.T) {
	tmp := t.TempDir()
	// Single regular file (e.g. bundled .apk or /etc/shadow)
	srcFile := filepath.Join(tmp, "sample.apk")
	if err := os.WriteFile(srcFile, []byte("apk-binary-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	dstFile := filepath.Join(tmp, "stage", "sample.apk")
	if err := copyTree(srcFile, dstFile); err != nil {
		t.Fatalf("copyTree single file failed: %v", err)
	}
	fi, err := os.Stat(dstFile)
	if err != nil {
		t.Fatalf("stat copied file: %v", err)
	}
	if fi.IsDir() {
		t.Fatalf("copied file became a directory!")
	}
	got, err := os.ReadFile(dstFile)
	if err != nil || string(got) != "apk-binary-payload" {
		t.Fatalf("unexpected file content: %q err=%v", string(got), err)
	}

	// Directory tree with nested file + symlink
	srcDir := filepath.Join(tmp, "tree")
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "cfg"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("cfg", filepath.Join(srcDir, "sub", "cfg.lnk")); err != nil {
		t.Fatal(err)
	}
	dstDir := filepath.Join(tmp, "tree_out")
	if err := copyTree(srcDir, dstDir); err != nil {
		t.Fatalf("copyTree dir failed: %v", err)
	}
	got2, err := os.ReadFile(filepath.Join(dstDir, "sub", "cfg"))
	if err != nil || string(got2) != "ok" {
		t.Fatalf("unexpected nested content: %q err=%v", string(got2), err)
	}
	lnk, err := os.Readlink(filepath.Join(dstDir, "sub", "cfg.lnk"))
	if err != nil || lnk != "cfg" {
		t.Fatalf("unexpected symlink target: %q err=%v", lnk, err)
	}
}

func TestQmiWireAndMasks(t *testing.T) {
	// Round-trip QMI message encode/decode with multiple TLVs
	lteWords := bandsToMaskWords([]uint16{1, 3, 41, 66}, 4)
	nrWords := bandsToMaskWords([]uint16{1, 28, 78, 79}, 8)
	orig := (&qmiMessage{Kind: qmiKindResponse, Txn: 7, ID: nasMsgGetSelPref}).
		with(0x11, []byte{byte(ratModeNR5GLTE & 0xff), byte(ratModeNR5GLTE >> 8)}).
		with(0x23, encodeMaskWordsLE(lteWords)).
		with(0x2b, []byte{byte(nasNrModeSAOnly), 0, 0, 0}).
		with(0x2c, encodeMaskWordsLE(nrWords)).
		with(0x2d, encodeMaskWordsLE(nrWords))
	raw := orig.encode()
	dec, err := decodeQmiMessage(raw)
	if err != nil {
		t.Fatalf("decodeQmiMessage failed: %v", err)
	}
	prefs := parseQmiSelPrefs(dec)
	if formatBandsCSV(prefs.lteBands()) != "1,3,41,66" {
		t.Fatalf("unexpected LTE bands: %q", formatBandsCSV(prefs.lteBands()))
	}
	if formatBandsCSV(prefs.nrSABands()) != "1,28,78,79" {
		t.Fatalf("unexpected NR SA bands: %q", formatBandsCSV(prefs.nrSABands()))
	}
	if prefs.nrModeDesc() != "SA Only" {
		t.Fatalf("unexpected NR mode desc: %q", prefs.nrModeDesc())
	}
	label, endc, _, _, _ := formatModeFromPrefs(prefs)
	if label != "sa" || endc != "0" {
		t.Fatalf("unexpected mode label/endc: %q / %q", label, endc)
	}
}

func TestIMEIValidationAndParcel(t *testing.T) {
	// Standard valid 15-digit Luhn IMEI (synthetic test value)
	if !isValidIMEI("356938035643809") {
		t.Fatal("expected valid Luhn IMEI")
	}
	if isValidIMEI("000000000000000") || isValidIMEI("123456789012345") {
		t.Fatal("expected invalid IMEI rejection")
	}
	parcel := "Result: Parcel(\n" +
		"  0x00000000: 00000000 0000000f 00350033 00390036 '........3.5.6.9.'\n" +
		"  0x00000010: 00380033 00330030 00360035 00330034 '3.8.0.3.5.6.4.3.'\n" +
		"  0x00000020: 00300038 00000039                   '8.0.9...        ')\n"
	if got := parseParcelStringDigits(parcel); got != "356938035643809" {
		t.Fatalf("unexpected parsed parcel IMEI: %q", got)
	}
}

func TestUnicastPeerMacFilter(t *testing.T) {
	if !isUnicastPeerMac("02:aa:bb:cc:dd:ee") {
		t.Fatal("expected locally-administered unicast MAC to pass")
	}
	if isUnicastPeerMac("ff:ff:ff:ff:ff:ff") || isUnicastPeerMac("01:00:5e:00:00:fb") || isUnicastPeerMac("33:33:00:00:00:01") || isUnicastPeerMac("00:00:00:00:00:00") {
		t.Fatal("expected broadcast/multicast/zero MAC to be rejected")
	}
}

func TestQmiLiveParsersAndCarrierMerge(t *testing.T) {
	// 1. RF Band Info (0x0031): n78 (enum 269) ARFCN 633984 + BW 17 (NR 100 MHz)
	extBand := make([]byte, 1+7)
	extBand[0] = 1
	extBand[1] = nasRadio5GNR
	binary.LittleEndian.PutUint16(extBand[2:4], 269)
	binary.LittleEndian.PutUint32(extBand[4:8], 633984)
	bwTLV := make([]byte, 1+5)
	bwTLV[0] = 1
	bwTLV[1] = nasRadio5GNR
	binary.LittleEndian.PutUint32(bwTLV[2:6], 17)
	rfMsg := (&qmiMessage{ID: nasMsgGetRfBandInfo}).with(0x11, extBand).with(0x12, bwTLV)
	rf := parseQmiRfBandInfo(rfMsg)
	if len(rf) != 1 || rf[0].Channel != 633984 || !rf[0].HasBW || rf[0].BWCode != 17 {
		t.Fatalf("unexpected rf band parse: %+v", rf)
	}

	// 2. ARFCN List (0x00D2): NR RRC Connected (1) + 2CC NR-CA [633984, 627264]
	rrc := make([]byte, 4)
	binary.LittleEndian.PutUint32(rrc, 1)
	srv := make([]byte, 1+8)
	srv[0] = 2
	binary.LittleEndian.PutUint32(srv[1:5], 633984)
	binary.LittleEndian.PutUint32(srv[5:9], 627264)
	arMsg := (&qmiMessage{ID: nasMsgGetArfcnList}).with(0x1b, rrc).with(0x1c, srv)
	ar := parseQmiArfcnList(arMsg)
	if !ar.HasNrRRC || ar.NrRRC != 1 || len(ar.NrServing) != 2 || ar.NrServing[1] != 627264 {
		t.Fatalf("unexpected arfcn list parse: %+v", ar)
	}

	// 3. PHY Channel Info (0x0148): NR PCI 331 + BW 17 (100 MHz)
	phyVal := make([]byte, 8)
	binary.LittleEndian.PutUint32(phyVal[0:4], 331)
	binary.LittleEndian.PutUint32(phyVal[4:8], 17)
	phyMsg := (&qmiMessage{ID: nasMsgGetPhyChannelInfo}).with(0x10, []byte{nasRadio5GNR}).with(0x11, phyVal)
	phy := parseQmiPhyChannelInfo(phyMsg)
	if !phy.HasPCI || phy.PCI != 331 || !phy.HasBW || phy.BWCode != 17 {
		t.Fatalf("unexpected phy channel parse: %+v", phy)
	}

	// 4. Signal Info (0x004F): NR RSRP -88 dBm, SNR 22.5 dB, RSRQ -11 dB
	nrSig := make([]byte, 4)
	rsrpRaw, snrRaw, rsrqRaw := int16(-88), int16(225), int16(-11)
	binary.LittleEndian.PutUint16(nrSig[0:2], uint16(rsrpRaw))
	binary.LittleEndian.PutUint16(nrSig[2:4], uint16(snrRaw))
	nrRsrq := make([]byte, 2)
	binary.LittleEndian.PutUint16(nrRsrq[0:2], uint16(rsrqRaw))
	sig := parseQmiSignalInfo((&qmiMessage{ID: nasMsgGetSignalInfo}).with(0x17, nrSig).with(0x18, nrRsrq))
	if sig.NrRSRP == nil || *sig.NrRSRP != -88 || sig.NrSINR == nil || *sig.NrSINR != 22.5 || sig.NrRSRQ == nil || *sig.NrRSRQ != -11 {
		t.Fatalf("unexpected signal parse: %+v", sig)
	}

	// 5. Merge effective carriers -> must synthesize PCC (633984, PCI 331, 100 MHz) + SCC1 (627264, n78)
	st := &qmiLiveStatus{OK: true, RfBands: rf, Arfcn: ar, Phy: phy, Signal: sig}
	buildEffectiveQmiCarriers(st)
	if st.NrCACount != 2 || len(st.Carriers) != 2 {
		t.Fatalf("expected 2CC NR-CA, got count=%d carriers=%+v", st.NrCACount, st.Carriers)
	}
	if st.Carriers[0]["role"] != "PCC" || st.Carriers[0]["pci"] != 331 || st.Carriers[0]["bw_mhz"] != float64(100) {
		t.Fatalf("unexpected PCC carrier: %+v", st.Carriers[0])
	}
	if st.Carriers[1]["role"] != "SCC1" || st.Carriers[1]["band"] != 78 || st.Carriers[1]["arfcn"] != 627264 {
		t.Fatalf("unexpected SCC1 carrier: %+v", st.Carriers[1])
	}
	if !strings.Contains(st.CASummary, "2CC NR-CA") {
		t.Fatalf("expected 2CC NR-CA summary, got %q", st.CASummary)
	}

	// 6. LTE Cphy CA (0x00AC): PCell B3 + Activated SCell B1
	pcell := make([]byte, 10)
	binary.LittleEndian.PutUint16(pcell[0:2], 120)
	binary.LittleEndian.PutUint16(pcell[2:4], 1850)
	binary.LittleEndian.PutUint32(pcell[4:8], 5)   // 20 MHz
	binary.LittleEndian.PutUint16(pcell[8:10], 122) // LTE B3
	scells := make([]byte, 1+15)
	scells[0] = 1
	binary.LittleEndian.PutUint16(scells[1:3], 220)
	binary.LittleEndian.PutUint16(scells[3:5], 100)
	binary.LittleEndian.PutUint32(scells[5:9], 5)
	binary.LittleEndian.PutUint16(scells[9:11], 120) // LTE B1
	binary.LittleEndian.PutUint32(scells[11:15], 2)  // Activated
	scells[15] = 1
	caCells := parseQmiLteCphyCaInfo((&qmiMessage{ID: nasMsgGetLteCphyCaInfo}).with(0x13, pcell).with(0x15, scells))
	if len(caCells) != 2 || !caCells[0].Primary || caCells[1].State != 2 {
		t.Fatalf("unexpected LTE CA cells: %+v", caCells)
	}
	stLTE := &qmiLiveStatus{OK: true, LteCaCells: caCells}
	buildEffectiveQmiCarriers(stLTE)
	if stLTE.LteCACount != 2 || !strings.Contains(stLTE.CASummary, "2CC LTE-CA") {
		t.Fatalf("expected 2CC LTE-CA, got count=%d summary=%q", stLTE.LteCACount, stLTE.CASummary)
	}
}

func TestQmiUimAndMultiPciCellLock(t *testing.T) {
	// Synthetic EF_ICCID (89860123456789012345) swapped-nibble BCD
	rawIccid := []byte{0x98, 0x68, 0x10, 0x32, 0x54, 0x76, 0x98, 0x10, 0x32, 0x54}
	if got := decodeBcdIccid(rawIccid); got != "89860123456789012345" {
		t.Fatalf("unexpected ICCID: %q", got)
	}
	// Synthetic EF_IMSI (460011234567890): len=8, parity+d1=0x49, then swapped nibbles
	rawImsi := []byte{0x08, 0x49, 0x06, 0x10, 0x21, 0x43, 0x65, 0x87, 0x09}
	if got := decodeEfImsi(rawImsi); got != "460011234567890" {
		t.Fatalf("unexpected IMSI: %q", got)
	}

	// NR Multi-PCI lock (type=3, TLV 0x13): 1 freq, 2 PCIs (331, 332), ARFCN 633984
	tbuf := make([]byte, 4)
	binary.LittleEndian.PutUint32(tbuf, nasNrCellTypeMultiPCI)
	mv := make([]byte, 1+1+4+2+4+64)
	mv[0] = 1
	mv[1] = 2
	binary.LittleEndian.PutUint16(mv[2:4], 331)
	binary.LittleEndian.PutUint16(mv[4:6], 332)
	binary.LittleEndian.PutUint16(mv[6:8], 1<<1) // SCS 30 kHz mask
	binary.LittleEndian.PutUint32(mv[8:12], 633984)
	got := parseQmiNrCellLockResp((&qmiMessage{ID: nasMsgGetNrCellLock}).with(0x10, tbuf).with(0x13, mv))
	if len(got) != 2 || got[0] != "nr:633984,331" || got[1] != "nr:633984,332" {
		t.Fatalf("unexpected Multi-PCI lock parse: %+v", got)
	}
}

func TestPickEffectiveBandMasks(t *testing.T) {
	hwLTE := []uint16{1, 3, 5, 8, 41, 66}
	fullExt := []uint16{1, 3, 5, 8, 41, 66, 71}
	full64 := []uint16{1, 3, 5, 8, 41}

	if got := formatBandsCSV(pickEffectiveLteBands(hwLTE, fullExt, full64)); got != "1,3,5,8,41,66,71" {
		t.Fatalf("expected full ExtLTE on auto, got %q", got)
	}
	if got := formatBandsCSV(pickEffectiveLteBands(hwLTE, fullExt, []uint16{1, 3})); got != "1,3" {
		t.Fatalf("expected narrowed LTE64 lock 1,3, got %q", got)
	}
	if got := formatBandsCSV(pickEffectiveLteBands(hwLTE, []uint16{1, 3, 66}, []uint16{1, 3})); got != "1,3,66" {
		t.Fatalf("expected ExtLTE lock 1,3,66, got %q", got)
	}

	hwNR := []uint16{1, 28, 41, 77, 78}
	fullNR := []uint16{1, 28, 41, 77, 78, 79}
	if got := formatBandsCSV(pickEffectiveNrBands(hwNR, fullNR, fullNR, []uint16{78})); got != "78" {
		t.Fatalf("expected NR combined lock 78, got %q", got)
	}
	if got := formatBandsCSV(pickEffectiveNrBands(hwNR, fullNR, []uint16{41, 78}, fullNR)); got != "41,78" {
		t.Fatalf("expected NR NSA lock 41,78, got %q", got)
	}
}



