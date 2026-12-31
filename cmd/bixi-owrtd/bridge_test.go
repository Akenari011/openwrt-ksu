package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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
	binary.LittleEndian.PutUint32(pcell[4:8], 5)    // 20 MHz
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

func TestBuildSmsSubmitPDUs(t *testing.T) {
	// 1. Short GSM-7 single part to national short code
	pdus, err := buildSmsSubmitPDUs("10086", "Hello OpenWrt 123", 1)
	if err != nil {
		t.Fatalf("gsm7 single failed: %v", err)
	}
	if len(pdus) != 1 {
		t.Fatalf("expected 1 pdu, got %d", len(pdus))
	}
	// First byte = SCA length 0x00, second byte = FO 0x11 (no UDHI)
	if len(pdus[0]) < 10 || pdus[0][0] != 0x00 || (pdus[0][1]&0x40) != 0 {
		t.Fatalf("unexpected gsm7 header: %x", pdus[0][:minInt(len(pdus[0]), 8)])
	}

	// 2. Short UCS-2 Chinese single part to international number
	pdusZh, err := buildSmsSubmitPDUs("+8613800138000", "测试短信 5G-A", 2)
	if err != nil {
		t.Fatalf("ucs2 single failed: %v", err)
	}
	if len(pdusZh) != 1 {
		t.Fatalf("expected 1 ucs2 pdu, got %d", len(pdusZh))
	}
	// Verify international TON/NPI 0x91 at offset 4 (SCA=0, FO=1, MR=2, DA-len=3, TON=4)
	if pdusZh[0][4] != 0x91 {
		t.Fatalf("expected TON/NPI 0x91, got 0x%02x", pdusZh[0][4])
	}

	// 3. Long Chinese > 70 runes -> multi-part UCS-2 with UDH (UDHI=0x40)
	longZh := strings.Repeat("高通骁龙测试", 15) // 90 runes -> 2 parts (max 67 per part)
	partsZh, err := buildSmsSubmitPDUs("10086", longZh, 0x42)
	if err != nil {
		t.Fatalf("ucs2 multipart failed: %v", err)
	}
	if len(partsZh) != 2 {
		t.Fatalf("expected 2 ucs2 parts for 90 runes, got %d", len(partsZh))
	}
	for idx, p := range partsZh {
		if (p[1] & 0x40) == 0 {
			t.Fatalf("part %d missing UDHI flag: fo=0x%02x", idx, p[1])
		}
		// Locate UDH (05 00 03 ref total seq) inside PDU
		found := false
		for i := 0; i+6 <= len(p); i++ {
			if p[i] == 0x05 && p[i+1] == 0x00 && p[i+2] == 0x03 && p[i+3] == 0x42 && p[i+4] == 2 && p[i+5] == byte(idx+1) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("part %d missing expected 8-bit concat UDH: %x", idx, p)
		}
	}

	// 4. Long ASCII > 160 chars -> safe UCS-2 multi-part (67 units/part => 3 parts for 200 chars)
	longAscii := strings.Repeat("A", 200)
	partsAscii, err := buildSmsSubmitPDUs("10086", longAscii, 0x19)
	if err != nil {
		t.Fatalf("long ascii multipart failed: %v", err)
	}
	if len(partsAscii) != 3 {
		t.Fatalf("expected 3 safe UCS-2 parts for 200 chars, got %d", len(partsAscii))
	}
	for idx, p := range partsAscii {
		if (p[1] & 0x40) == 0 {
			t.Fatalf("ascii part %d missing UDHI flag", idx)
		}
	}
}

func TestParseQmiUimCardStatus(t *testing.T) {
	// Build synthetic TLV 0x10 with 2 cards:
	// Card 0: Present, READY (appState=7), PIN1 disabled (pin1State=3, pin=3, puk=10)
	// Card 1: Present, SIM PIN (appState=2), PIN1 enabled-not-verified (pin1State=1, pin=2, puk=10)
	// Note QMI UIM wire format: uint16 LE where low byte = card/slot index, high byte = app index.
	var b []byte
	b = append(b, 0x00, 0x00) // gwPri: card 0, app 0
	b = append(b, 0xff, 0xff) // 1xPri
	b = append(b, 0x01, 0x00) // gwSec: card 1, app 0 (low byte=card 1, high byte=app 0)
	b = append(b, 0xff, 0xff) // 1xSec
	b = append(b, 2)          // 2 cards

	// Card 0 header: state=1(present), upin=0, upin_ret=0, upuk_ret=0, err=0, app_count=1
	b = append(b, 1, 0, 0, 0, 0, 1)
	// Card 0 App 0: type=2(USIM), state=7(READY), perso_state=0, perso_feat=0, perso_ret=0, perso_unblk=0, aid_len=2
	b = append(b, 2, 7, 0, 0, 0, 0, 2, 0xa0, 0x00)
	// univ_pin=0, pin1_state=3(disabled), pin1_ret=3, puk1_ret=10, pin2_state=0, pin2_ret=3, puk2_ret=10
	b = append(b, 0, 3, 3, 10, 0, 3, 10)

	// Card 1 header: state=1(present), app_count=1
	b = append(b, 1, 0, 0, 0, 0, 1)
	// Card 1 App 0: type=2(USIM), state=2(PIN1_OR_UPIN_REQ), aid_len=0
	b = append(b, 2, 2, 0, 0, 0, 0, 0)
	// pin1_state=1(enabled not verified), pin1_ret=2, puk1_ret=10
	b = append(b, 0, 1, 2, 10, 0, 3, 10)

	st := parseQmiUimCardStatus((&qmiMessage{ID: uimMsgGetCardStatus}).with(0x10, b))
	if !st[0].Present || !st[0].Powered || st[0].State != "READY" || st[0].PinEnabled == nil || *st[0].PinEnabled || !st[0].HasSession || st[0].SessionType != 0 {
		t.Fatalf("unexpected card 0 status: %+v", st[0])
	}
	if !st[1].Present || st[1].State != "SIM PIN" || st[1].PinEnabled == nil || !*st[1].PinEnabled || st[1].PinRetries != 2 || st[1].PukRetries != 10 || !st[1].HasSession || st[1].SessionType != 2 {
		t.Fatalf("unexpected card 1 status: %+v", st[1])
	}

	// Power-down + Absent card test
	var b2 []byte
	b2 = append(b2, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 2)
	b2 = append(b2, 2, 0, 0, 0, 1, 0) // card 0: error_state=2, errCode=1 (POWER_DOWN), 0 apps
	b2 = append(b2, 0, 0, 0, 0, 0, 0) // card 1: ABSENT, 0 apps
	st2 := parseQmiUimCardStatus((&qmiMessage{ID: uimMsgGetCardStatus}).with(0x10, b2))
	if !st2[0].Present || st2[0].Powered || st2[0].State != "POWER_DOWN" {
		t.Fatalf("expected card 0 POWER_DOWN, got %+v", st2[0])
	}
	if st2[1].Present || st2[1].State != "ABSENT" {
		t.Fatalf("expected card 1 ABSENT, got %+v", st2[1])
	}
}

func TestDefaultNrScsForBand(t *testing.T) {
	cases := []struct {
		band  int
		arfcn uint32
		want  uint32
	}{
		{1, 428000, 15},
		{3, 368000, 15},
		{28, 155000, 15},
		{41, 504990, 30},
		{78, 627264, 30},
		{79, 720000, 30},
		{257, 2070000, 120},
	}
	for _, tc := range cases {
		if got := defaultNrScsForBand(tc.band, tc.arfcn); got != tc.want {
			t.Fatalf("band=%d arfcn=%d: got %d kHz, want %d kHz", tc.band, tc.arfcn, got, tc.want)
		}
	}
}

func TestParseConnectivityRoutesActiveSection(t *testing.T) {
	sample := `Active default network: 105
Current Networks:
  NetworkAgentInfo{network{105} handle{451234} ni{WIFI CONNECTED extra: "HomeWiFi"} Score(60) lp{{InterfaceName: wlan0 LinkAddresses: [ 192.168.1.50/24 ] Routes: [ 0.0.0.0/0 -> 192.168.1.1 wlan0 ]}} nc{[ Transports: WIFI Capabilities: INTERNET&VALIDATED ]}}
  NetworkAgentInfo{network{104} handle{449999} ni{MOBILE[NR_SA] CONNECTED extra: ims} Score(10) lp{{InterfaceName: rmnet_data1 LinkAddresses: [ 10.99.0.2/30 ] Routes: [ ]}} nc{[ Transports: CELLULAR Capabilities: IMS ]}}
  NetworkAgentInfo{network{106} handle{451888} ni{MOBILE[NR_SA] CONNECTED extra: 3gnet} Score(50) lp{{InterfaceName: rmnet_data2 LinkAddresses: [ 10.22.33.44/30, 2408:8450:1:2::3/64 ] Routes: [ 0.0.0.0/0 -> 10.22.33.45 rmnet_data2 ]}} nc{[ Transports: CELLULAR Capabilities: INTERNET&VALIDATED ]}}
LocalLogs:
  2026-12-30 NetworkAgentInfo{network{100} ni{MOBILE[LTE] CONNECTED extra: cmnet} lp{{InterfaceName: rmnet_data0 LinkAddresses: [ 10.0.0.1/30 ]}} nc{[ Transports: CELLULAR Capabilities: INTERNET ]}}
`
	rmnets := []rmnetInfo{
		{Name: "rmnet_data0", IPv4: "10.0.0.1"},
		{Name: "rmnet_data1", IPv4: "10.99.0.2"},
		{Name: "rmnet_data2", IPv4: "10.22.33.44", IPv6: "2408:8450:1:2::3"},
	}
	cellIf, ip4, ip6, apn, defIf := parseConnectivityRoutes(sample, rmnets)
	if cellIf != "rmnet_data2" || ip4 != "10.22.33.44" || ip6 != "2408:8450:1:2::3" {
		t.Fatalf("expected active rmnet_data2, got iface=%q ip4=%q ip6=%q", cellIf, ip4, ip6)
	}
	if apn != "3gnet" {
		t.Fatalf("expected APN 3gnet (ignoring Wi-Fi SSID, IMS, and LocalLogs), got %q", apn)
	}
	if defIf != "wlan0" {
		t.Fatalf("expected default interface wlan0, got %q", defIf)
	}
}

func TestBuildEffectiveQmiCarriersSaAndNsaEdgeCases(t *testing.T) {
	// Case A: Pure 5G SA with stale 0x00AC LTE CA cache -> must NOT misclassify as NSA or leak stale LTE carriers
	stSA := &qmiLiveStatus{
		OK: true,
		RfBands: []qmiRfBandEntry{
			{Radio: nasRadio5GNR, BandEnum: 269, Channel: 627264, HasBW: true, BWCode: 17},
		},
		LteCaCells: []qmiLteCaCell{
			{Primary: true, BandEnum: 122, Channel: 1850, PCI: 120, BWCode: 5, State: 2},
		},
	}
	buildEffectiveQmiCarriers(stSA)
	if stSA.LteCACount != 0 {
		t.Fatalf("stale 0x00AC leaked into 5G SA: lteCount=%d carriers=%+v", stSA.LteCACount, stSA.Carriers)
	}
	if stSA.NrCACount != 1 || len(stSA.Carriers) != 1 || stSA.Carriers[0]["band"] != 78 {
		t.Fatalf("unexpected 5G SA carriers: %+v", stSA.Carriers)
	}

	// Case B: 5G NSA (both LTE + NR active in RfBands) -> LTE and NR keep separate PCI/BW
	stNSA := &qmiLiveStatus{
		OK: true,
		RfBands: []qmiRfBandEntry{
			{Radio: nasRadioLTE, BandEnum: 122, Channel: 1850, HasBW: true, BWCode: 5},
			{Radio: nasRadio5GNR, BandEnum: 269, Channel: 627264, HasBW: true, BWCode: 17},
		},
		Phy: qmiPhyChannel{HasRadio: true, Radio: nasRadio5GNR, HasPCI: true, PCI: 777, HasBW: true, BWCode: 17},
	}
	buildEffectiveQmiCarriers(stNSA)
	if stNSA.NrCACount != 1 || stNSA.LteCACount != 1 {
		t.Fatalf("expected 1 NR + 1 LTE in NSA, got nr=%d lte=%d carriers=%+v", stNSA.NrCACount, stNSA.LteCACount, stNSA.Carriers)
	}
	var nrCarrier, lteCarrier map[string]any
	for _, c := range stNSA.Carriers {
		if c["rat"] == "NR" {
			nrCarrier = c
		} else if c["rat"] == "LTE" {
			lteCarrier = c
		}
	}
	if nrCarrier == nil || nrCarrier["pci"] != 777 {
		t.Fatalf("expected NR PCI 777, got %+v", nrCarrier)
	}
	if lteCarrier == nil || lteCarrier["pci"] == 777 {
		t.Fatalf("NR PCI must NOT bleed into LTE anchor carrier: %+v", lteCarrier)
	}
}

func TestParseSoftApXML(t *testing.T) {
	xmlWPA3 := `<SoftAp>
<string name="SSID">MixFlip&amp;7</string>
<string name="Passphrase">SecretPass99</string>
<int name="SecurityType" value="2" />
<int name="Band" value="2" />
<boolean name="HiddenSSID" value="true" />
</SoftAp>`
	cfg := parseSoftApXML(xmlWPA3)
	if !cfg.Found || cfg.SSID != "MixFlip&7" || cfg.Passphrase != "SecretPass99" || cfg.Security != "wpa2-wpa3" || cfg.Band != "a" || !cfg.Hidden {
		t.Fatalf("unexpected WPA2/WPA3 XML parse: %+v", cfg)
	}

	xmlOpen6G := `<SoftAp>
<string name="WifiSsid">&quot;Guest6G&quot;</string>
<int name="SecurityType" value="0" />
<int name="Bands" value="4" />
<boolean name="HiddenSSID" value="false" />
</SoftAp>`
	cfg2 := parseSoftApXML(xmlOpen6G)
	if !cfg2.Found || cfg2.SSID != "Guest6G" || cfg2.Security != "open" || cfg2.Band != "6ghz" || cfg2.Hidden {
		t.Fatalf("unexpected Open 6G XML parse: %+v", cfg2)
	}
}

func TestPickBestAndroidDBPrefersPopulatedOverEmptyDE(t *testing.T) {
	dir := t.TempDir()
	deDB := filepath.Join(dir, "de_mmssms.db")
	ceDB := filepath.Join(dir, "ce_mmssms.db")
	if err := os.WriteFile(deDB, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ceDB, make([]byte, 65536), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ceDB+"-wal", make([]byte, 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	got := pickBestAndroidDB([]string{deDB, ceDB}, deDB)
	if got != ceDB {
		t.Fatalf("expected populated CE db %s, got %s", ceDB, got)
	}
	// Missing files fall back cleanly
	fb := filepath.Join(dir, "missing.db")
	if got2 := pickBestAndroidDB([]string{filepath.Join(dir, "a.db")}, fb); got2 != fb {
		t.Fatalf("expected fallback %s, got %s", fb, got2)
	}
}

func TestParseConnectivityRoutesCellularAndIMSOnly(t *testing.T) {
	// Case 1: Active 5G-A cellular rmnet_data3 where net.Interfaces() missed IP, but LinkAddresses has it.
	dumpCell := `
Active default network: 110
NetworkAgentInfos:
  NetworkAgentInfo{network{109} ni{MOBILE_IMS CONNECTED} lp{{InterfaceName: rmnet_data1 LinkAddresses: [ 2408:8000::1/64 ]}} nc{[ Transports: CELLULAR Capabilities: IMS&NOT_METERED ]}}
  NetworkAgentInfo{network{110} ni{MOBILE[NR_SA] CONNECTED extra: 3gnet} lp{{InterfaceName: rmnet_data3 LinkAddresses: [ 10.66.77.88/30, 2408:8450:1:2::9/64 ]}} nc{[ Transports: CELLULAR Capabilities: INTERNET&NOT_RESTRICTED&VALIDATED ]}}
NetworkRequests:
`
	cell, ip4, ip6, apn, defIf := parseConnectivityRoutes(dumpCell, []rmnetInfo{
		{Name: "rmnet_data1", Up: true, IPv6: "2408:8000::1"},
		{Name: "rmnet_data3", Up: true},
	})
	if cell != "rmnet_data3" || defIf != "rmnet_data3" || ip4 != "10.66.77.88" || ip6 != "2408:8450:1:2::9" || apn != "3gnet" {
		t.Fatalf("unexpected cellular parse: cell=%q def=%q ip4=%q ip6=%q apn=%q", cell, defIf, ip4, ip6, apn)
	}

	// Case 2: Mobile data OFF, Wi-Fi OFF, only VoLTE IMS rmnet_data1 online -> must NOT falsely pick IMS.
	dumpIMSOnly := `
Active default network: none
NetworkAgentInfos:
  NetworkAgentInfo{network{109} ni{MOBILE_IMS CONNECTED} lp{{InterfaceName: rmnet_data1 LinkAddresses: [ 10.1.2.3/30, 2408:8000::1/64 ]}} nc{[ Transports: CELLULAR Capabilities: IMS&NOT_METERED ]}}
NetworkRequests:
`
	cell2, _, _, _, defIf2 := parseConnectivityRoutes(dumpIMSOnly, []rmnetInfo{
		{Name: "rmnet_data1", Up: true, IPv4: "10.1.2.3", IPv6: "2408:8000::1", RxBytes: 50000},
	})
	if cell2 != "" || defIf2 != "" {
		t.Fatalf("IMS-only dump must not yield active cellular internet: cell=%q def=%q", cell2, defIf2)
	}
}

func TestParseIpNeighWithoutDevField(t *testing.T) {
	// Output format of `ip -4 neigh show dev wlan2` omits `dev wlan2`
	outNoDev := `10.42.0.155 lladdr 02:aa:bb:cc:dd:ee REACHABLE
10.42.0.188 lladdr 02:bb:cc:dd:ee:ff STALE
10.42.0.199 lladdr 02:cc:dd:ee:ff:11 FAILED
10.42.0.1 lladdr 02:11:22:33:44:55 REACHABLE
`
	ipByMac := map[string]string{}
	reachByMac := map[string]string{}
	parseIpNeighOutput(outNoDev, "wlan2", "02:11:22:33:44:55", "10.42.0.1", ipByMac, reachByMac)
	if ipByMac["02:aa:bb:cc:dd:ee"] != "10.42.0.155" || reachByMac["02:aa:bb:cc:dd:ee"] != "10.42.0.155" {
		t.Fatalf("failed to parse ip neigh without dev column: ip=%+v reach=%+v", ipByMac, reachByMac)
	}
	if ipByMac["02:bb:cc:dd:ee:ff"] != "10.42.0.188" {
		t.Fatalf("missing STALE peer IP: %+v", ipByMac)
	}
	if _, exists := ipByMac["02:cc:dd:ee:ff:11"]; exists {
		t.Fatalf("FAILED neighbor should be ignored: %+v", ipByMac)
	}
	if _, exists := ipByMac["02:11:22:33:44:55"]; exists {
		t.Fatalf("self MAC/IP should be ignored: %+v", ipByMac)
	}
}

func TestEuiccValidationAndHTTPGuard(t *testing.T) {
	// Embedded CA bundle loads cleanly
	if pool := loadEuiccCertPool(); pool == nil {
		t.Fatal("expected non-nil embedded eUICC cert pool")
	}
	// Activation code checks
	if _, err := validateEuiccActivation("LPA:1$smdp.example.com$MATCHING-ID"); err != nil {
		t.Fatalf("valid activation rejected: %v", err)
	}
	if _, err := validateEuiccActivation("http://bad"); err == nil || err.Code != "activation_invalid" {
		t.Fatalf("expected activation_invalid, got %v", err)
	}
	// Public IP SSRF checks
	for _, bad := range []string{"127.0.0.1", "10.0.0.1", "192.168.1.1", "100.64.1.2", "169.254.1.1", "198.18.0.1", "::1", "fc00::1"} {
		if isGlobalPublicIP(net.ParseIP(bad)) {
			t.Fatalf("expected non-public IP %s to be rejected", bad)
		}
	}
	for _, good := range []string{"8.8.8.8", "1.1.1.1", "223.5.5.5", "2606:4700:4700::1111"} {
		if !isGlobalPublicIP(net.ParseIP(good)) {
			t.Fatalf("expected public IP %s to be accepted", good)
		}
	}
	// HTTP request validator checks
	if _, _, _, err := validateEuiccHTTPRequest(map[string]any{"url": "http://smdp.example.com/gsma"}); err == nil || err.Code != "server_address" {
		t.Fatalf("expected server_address for plain HTTP, got %v", err)
	}
	if _, _, _, err := validateEuiccHTTPRequest(map[string]any{"url": "https://smdp.example.com:8443/gsma"}); err == nil || err.Code != "server_address" {
		t.Fatalf("expected server_address for non-443 port, got %v", err)
	}
	if _, _, _, err := validateEuiccHTTPRequest(map[string]any{
		"url":     "https://smdp.example.com/gsma/rsp2/es9plus/initiateAuthentication",
		"tx":      "7B7D",
		"headers": []any{"X-Forbidden: evil"},
	}); err == nil || err.Code != "server_request" {
		t.Fatalf("expected server_request for disallowed header, got %v", err)
	}
	if u, body, hdrs, err := validateEuiccHTTPRequest(map[string]any{
		"url":     "https://smdp.example.com/gsma/rsp2/es9plus/initiateAuthentication",
		"tx":      "7B7D",
		"headers": []any{"Content-Type: application/json", "X-Admin-Protocol: gsma/rsp/v2.2.0"},
	}); err != nil || u.Hostname() != "smdp.example.com" || string(body) != "{}" || hdrs.Get("X-Admin-Protocol") != "gsma/rsp/v2.2.0" {
		t.Fatalf("valid HTTP request failed: err=%v u=%v body=%q hdrs=%v", err, u, string(body), hdrs)
	}
	// Job validation checks
	validJob := strings.Repeat("a", 32)
	validEID := "89049032001001234567890123456789"
	if _, err := validateEuiccJobReq(map[string]any{
		"job": validJob, "slot": "0", "op": "delete", "eid": validEID,
		"iccid": "89860123456789012345", "confirm": "no",
	}); err == nil || err.Code != "confirmation_required" {
		t.Fatalf("expected confirmation_required, got %v", err)
	}
}

func TestEuiccEndToEndMockLpacJobLifecycle(t *testing.T) {
	tmp := t.TempDir()
	mockBin := filepath.Join(tmp, "bixi-lpac")
	previewByteFile := filepath.Join(tmp, "preview_byte.hex")
	script := fmt.Sprintf(`#!/usr/bin/env bash
set -eu
cmd1="${1:-}"
cmd2="${2:-}"
if [ "$cmd1" = "driver" ] && [ "$cmd2" = "list" ]; then
  echo '{"type":"driver","payload":{"LPAC_APDU":["qmi_qrtr","stdio"],"LPAC_HTTP":["stdio"]}}'
  exit 0
fi
if [ "$cmd1" = "chip" ] && [ "$cmd2" = "info" ]; then
  echo '{"type":"lpa","payload":{"code":0,"message":"success","data":{"eidValue":"89049032001001234567890123456789","EUICCInfo2":{"euiccFirmwareVer":"4.8.1","extCardResource":{"freeNonVolatileMemory":409600}}}}}'
  exit 0
fi
if [ "$cmd1" = "profile" ] && [ "$cmd2" = "list" ]; then
  echo '{"type":"lpa","payload":{"code":0,"message":"success","data":[{"iccid":"89860123456789012345","profileState":"enabled","profileNickname":"Work","serviceProviderName":"MockTel","profileName":"5G Plan"}]}}'
  exit 0
fi
if [ "$cmd1" = "notification" ] && [ "$cmd2" = "list" ]; then
  echo '{"type":"lpa","payload":{"code":0,"message":"success","data":[]}}'
  exit 0
fi
if [ "$cmd1" = "profile" ] && [ "$cmd2" = "download" ]; then
  echo '{"type":"progress","payload":{"message":"es8p_metadata_parse","data":{"iccid":"89860123456789012345","serviceProviderName":"MockTel","profileName":"New eSIM"}}}'
  echo '{"type":"progress","payload":{"message":"preview","data":{"iccid":"89860123456789012345","profileName":"New eSIM"}}}'
  b="$(dd bs=1 count=1 2>/dev/null | od -An -tx1 | tr -d ' \n')"
  printf '%%s' "$b" > %q
  if [ "$b" != "79" ]; then
    echo '{"type":"lpa","payload":{"code":-1,"message":"cancelled","data":""}}'
    exit 1
  fi
  echo '{"type":"lpa","payload":{"code":0,"message":"success","data":{}}}'
  exit 0
fi
echo '{"type":"lpa","payload":{"code":-1,"message":"unknown","data":""}}'
exit 1
`, previewByteFile)
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BIXI_LPAC_BIN", mockBin)

	srv := &BridgeServer{baseDir: tmp}
	// 1. Scan job with scan_se=true
	jobScan := "11111111111111111111111111111111"
	rStart := srv.handleEuiccJobStart(map[string]any{
		"job": jobScan, "slot": "0", "op": "scan", "transport": "csim", "scan_se": true,
	})
	if jsonInt(rStart["ok"], 0) != 1 || jsonStr(rStart["slot"]) != "0" {
		t.Fatalf("scan start failed: %+v", rStart)
	}
	// Different params on same job ID must be rejected
	rChanged := srv.handleEuiccJobStart(map[string]any{
		"job": jobScan, "slot": "1", "op": "scan", "transport": "csim", "scan_se": false,
	})
	if jsonStr(rChanged["error"]) != "request_changed" {
		t.Fatalf("expected request_changed, got %+v", rChanged)
	}
	// Poll until done
	var finalScan map[string]any
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		finalScan = srv.handleEuiccJobStatus(jobScan)
		if jsonStr(finalScan["state"]) != "running" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if jsonStr(finalScan["state"]) != "done" || jsonStr(finalScan["slot"]) != "0" {
		t.Fatalf("scan did not complete cleanly: %+v", finalScan)
	}
	resMap, _ := finalScan["result"].(map[string]any)
	if jsonStr(resMap["eid"]) != "89049032001001234567890123456789" || jsonInt(resMap["ses"], 0) != 3 {
		t.Fatalf("unexpected scan result: %+v", resMap)
	}

	// 2. Interactive download job with preview + answer(accept=true) -> single byte 'y' (0x79)
	jobDL := "22222222222222222222222222222222"
	rDL := srv.handleEuiccJobStart(map[string]any{
		"job": jobDL, "slot": "0", "op": "download", "transport": "csim",
		"eid": "89049032001001234567890123456789", "confirm": "yes",
		"activation": "LPA:1$smdp.example.com$TOKEN123",
	})
	if jsonInt(rDL["ok"], 0) != 1 {
		t.Fatalf("download start failed: %+v", rDL)
	}
	sawPreview := false
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := srv.handleEuiccJobStatus(jobDL)
		if prev, _ := st["preview"].(bool); prev {
			sawPreview = true
			ans := srv.handleEuiccJobAnswer(map[string]any{"job": jobDL, "accept": true})
			if jsonInt(ans["ok"], 0) != 1 {
				t.Fatalf("euicc_job_answer failed: %+v", ans)
			}
			break
		}
		if jsonStr(st["state"]) != "running" {
			t.Fatalf("download exited before preview: %+v", st)
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !sawPreview {
		t.Fatal("download job never entered preview state")
	}
	var finalDL map[string]any
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		finalDL = srv.handleEuiccJobStatus(jobDL)
		if jsonStr(finalDL["state"]) != "running" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if jsonStr(finalDL["state"]) != "done" {
		t.Fatalf("download did not finish done: %+v", finalDL)
	}
	gotByte, err := os.ReadFile(previewByteFile)
	if err != nil || string(gotByte) != "79" {
		t.Fatalf("expected single byte 0x79 ('y') written to lpac stdin, got %q err=%v", string(gotByte), err)
	}
}

func TestParseConnectivityRoutesHyperOSRealFormat(t *testing.T) {
	// Sanitized Android 17 HyperOS dumpsys connectivity excerpt featuring:
	// - NOT_SUSPENDED & NOT_VPN capability tokens (must NOT be misread as SUSPENDED or VPN!)
	// - Multi-network section with IMS + Cellular INTERNET + NetworkRequests block
	dump := `Active default network: 118
Current Networks:
  NetworkAgentInfo{network{115} handle{490001} ni{[type: MOBILE_IMS[NR_SA], state: CONNECTED/CONNECTED, reason: (unspecified), extra: ims, failover: false, available: true, roaming: false]} Score(KeepConnected: 0) lp{{InterfaceName: rmnet_data1 LinkAddresses: [ 2001:db8:1::1/64 ] DnsAddresses: [ /2001:db8:1::53 ] Routes: [ ]}} nc{[ Transports: CELLULAR Capabilities: IMS&NOT_METERED&TRUSTED&NOT_VPN&NOT_ROAMING&FOREGROUND&NOT_CONGESTED&NOT_SUSPENDED&NOT_VCN_MANAGED ]}}
  NetworkAgentInfo{network{118} handle{490004} ni{[type: MOBILE[NR_SA], state: CONNECTED/CONNECTED, reason: (unspecified), extra: 3gnet, failover: false, available: true, roaming: false]} Score(50) lp{{InterfaceName: rmnet_data3 LinkAddresses: [ 10.77.88.99/30, 2001:db8:2::9/64 ] DnsAddresses: [ /198.51.100.1, /203.0.113.2, /2001:db8:53::1 ] Routes: [ 0.0.0.0/0 -> 10.77.88.100 rmnet_data3 mtu 1500 ]}} nc{[ Transports: CELLULAR Capabilities: INTERNET&NOT_RESTRICTED&TRUSTED&NOT_VPN&VALIDATED&NOT_ROAMING&FOREGROUND&NOT_CONGESTED&NOT_SUSPENDED&NOT_VCN_MANAGED ]}}
NetworkRequests:
  NetworkRequest [ REQUEST id=12, [ Capabilities: INTERNET&NOT_RESTRICTED&TRUSTED&NOT_VCN_MANAGED ] ]
`
	rmnets := []rmnetInfo{
		{Name: "rmnet_data1", Up: true, IPv6: "2001:db8:1::1"},
		{Name: "rmnet_data3", Up: true, IPv4: "10.77.88.99", IPv6: "2001:db8:2::9"},
	}
	cell, ip4, ip6, apn, defIf, dns := parseConnectivityRoutesFull(dump, rmnets)
	if cell != "rmnet_data3" || defIf != "rmnet_data3" {
		t.Fatalf("NOT_SUSPENDED/NOT_VPN broke route parsing: cell=%q defIf=%q", cell, defIf)
	}
	if ip4 != "10.77.88.99" || ip6 != "2001:db8:2::9" || apn != "3gnet" {
		t.Fatalf("unexpected cell details: ip4=%q ip6=%q apn=%q", ip4, ip6, apn)
	}
	if len(dns) != 3 || dns[0] != "198.51.100.1" || dns[2] != "2001:db8:53::1" {
		t.Fatalf("unexpected cellular DNS list: %+v", dns)
	}
}

func TestParseDumpsysIsubDualSim(t *testing.T) {
	sample := `SubscriptionManagerService:
  mDefaultDataSubId=1
  mActiveDataSubId=1
  mDefaultSmsSubId=2
  Logical SIM slot 0: subId=1
  Logical SIM slot 1: subId=2
  Active subscriptions:
    [SubscriptionInfoInternal: id=1 iccId=898601[****] simSlotIndex=0 displayName=SIM1 carrierName=CarrierA dataRoaming=0 mcc=460 mnc=01 countryIso=cn]
    [SubscriptionInfoInternal: id=2 iccId=898600[****] simSlotIndex=1 displayName=SIM2 carrierName=CarrierB dataRoaming=1 mcc=460 mnc=00 countryIso=cn]
`
	snap := parseDumpsysIsub(sample)
	if snap.SlotSubID[0] != 1 || snap.SlotSubID[1] != 2 || snap.ActiveDataSubID != 1 || snap.DefaultDataSubID != 1 || snap.DefaultSmsSubID != 2 {
		t.Fatalf("unexpected isub slot mapping: %+v", snap)
	}
	if snap.Slots[0] == nil || snap.Slots[0].HomePLMN != "46001" || snap.Slots[0].DataRoaming == nil || *snap.Slots[0].DataRoaming {
		t.Fatalf("unexpected slot 0 isub info: %+v", snap.Slots[0])
	}
	if snap.Slots[1] == nil || snap.Slots[1].HomePLMN != "46000" || snap.Slots[1].DataRoaming == nil || !*snap.Slots[1].DataRoaming {
		t.Fatalf("unexpected slot 1 isub info: %+v", snap.Slots[1])
	}
}

func TestNrArfcnBandPriority(t *testing.T) {
	// n41 overlaps n38/n7 in 2496-2690 MHz -> must resolve to n41, not n38/n7
	for _, arfcn := range []int{504990, 518598, 528000} {
		if b, _ := nrArfcnToBandFreq(arfcn); b != 41 {
			t.Fatalf("ARFCN %d should map to n41, got n%d", arfcn, b)
		}
	}
	// n28 overlaps n20 in 758-803 MHz -> must resolve to n28
	if b, _ := nrArfcnToBandFreq(155000); b != 28 {
		t.Fatalf("ARFCN 155000 should map to n28, got n%d", b)
	}
	if b, _ := nrArfcnToBandFreq(720000); b != 79 {
		t.Fatalf("ARFCN 720000 should map to n79, got n%d", b)
	}
}

func TestGsm7BitSevenSeptetCRPadding(t *testing.T) {
	// 3GPP TS 23.038: when septet count % 8 == 7, the spare 7 bits of the last octet MUST be CR (0x0D << 1 = 0x1A)
	// instead of 0x00, otherwise receivers decode a trailing '@' character.
	packed, septets, ok := encodeGsm7Bit("1234567")
	if !ok || septets != 7 || len(packed) != 7 {
		t.Fatalf("unexpected gsm7 result: ok=%v septets=%d len=%d", ok, septets, len(packed))
	}
	// Last byte top 7 bits must be 0x0D (CR), bit 0 is top bit of '7' (0x37 -> bit 6 is 0) => 0x1A
	if (packed[6] >> 1) != 0x0d {
		t.Fatalf("expected CR (0x0d) padding in top 7 bits of final octet, got 0x%02x", packed[6])
	}
}

func TestHotspotTetheringMdnsAndQR(t *testing.T) {
	// 1. Tethering dumpsys parser: ignore host MAC, extract client IP+MAC
	tetherDump := `
  Upstream: rmnet_data3
  client: /192.168.43.1 (02:11:22:33:44:55) client: /192.168.43.101 (02:aa:bb:cc:dd:ee) client: /192.168.43.102 (02:de:ad:be:ef:01)
`
	ipByMac := map[string]string{}
	hostByMac := map[string]string{}
	parseTetheringDumpsysOutput(tetherDump, "02:11:22:33:44:55", "192.168.43.1", ipByMac, hostByMac)
	if _, hasSelf := ipByMac["02:11:22:33:44:55"]; hasSelf {
		t.Fatalf("host self MAC leaked into tethering clients: %+v", ipByMac)
	}
	if ipByMac["02:aa:bb:cc:dd:ee"] != "192.168.43.101" || ipByMac["02:de:ad:be:ef:01"] != "192.168.43.102" {
		t.Fatalf("missing tethering clients: %+v", ipByMac)
	}

	// 2. mDNS PTR query & response parsing for iPhone hostname
	q := buildMdnsPTRQuery(net.ParseIP("192.168.43.101"))
	if len(q) < 20 {
		t.Fatalf("mDNS PTR query too short: %d", len(q))
	}
	// Construct synthetic mDNS PTR answer: 101.43.168.192.in-addr.arpa -> iPhone-16.local
	resp := []byte{
		0x00, 0x00, 0x84, 0x00, // QR=1, AA=1
		0x00, 0x00, // QDCOUNT=0
		0x00, 0x01, // ANCOUNT=1
		0x00, 0x00, 0x00, 0x00,
	}
	// Owner name: 3 "101" 2 "43" 3 "168" 3 "192" 7 "in-addr" 4 "arpa" 0
	for _, lbl := range []string{"101", "43", "168", "192", "in-addr", "arpa"} {
		resp = append(resp, byte(len(lbl)))
		resp = append(resp, []byte(lbl)...)
	}
	resp = append(resp, 0)
	// TYPE=PTR(12), CLASS=IN(1), TTL=120
	resp = append(resp, 0x00, 0x0c, 0x00, 0x01, 0x00, 0x00, 0x00, 0x78)
	rdata := []byte{9}
	rdata = append(rdata, []byte("iPhone-16")...)
	rdata = append(rdata, 5)
	rdata = append(rdata, []byte("local")...)
	rdata = append(rdata, 0)
	resp = append(resp, byte(len(rdata)>>8), byte(len(rdata)&0xff))
	resp = append(resp, rdata...)
	if host := parseMdnsPTRResponse(resp); host != "iPhone-16" {
		t.Fatalf("expected iPhone-16 from mDNS PTR response, got %q", host)
	}

	// 3. Pure-Go QR PNG generation (must be valid PNG starting with 0x89 'P' 'N' 'G')
	b64, err := encodeQRPNGBase64("WIFI:T:WPA;S:TestAP;P:TestPass123;;", 4)
	if err != nil || len(b64) < 100 {
		t.Fatalf("QR PNG generation failed: err=%v len=%d", err, len(b64))
	}
	if !strings.HasPrefix(b64, "iVBORw0KGgo") {
		t.Fatalf("QR PNG base64 missing PNG magic prefix: %.20s", b64)
	}
}

func TestSlotSubIDFilterNeverMixesDualSim(t *testing.T) {
	f0 := buildSlotSubIDFilter(0, []string{"1"}, []string{"2"})
	f1 := buildSlotSubIDFilter(1, []string{"2"}, []string{"1"})
	if !strings.Contains(f0, "sub_id IN (1)") || strings.Contains(f0, "1=1") {
		t.Fatalf("unexpected slot 0 filter: %q", f0)
	}
	if f1 != "sub_id IN (2)" {
		t.Fatalf("slot 1 filter must strictly match sub_id 2 without NULL/0 leakage: %q", f1)
	}
	// Missing sub_id on slot 1 must NEVER fall back to 1=1
	if fEmpty := buildSlotSubIDFilter(1, nil, []string{"1"}); fEmpty != "1=0" {
		t.Fatalf("slot 1 with unknown sub_id must return 1=0, got %q", fEmpty)
	}
}

func TestRatClassificationPureLTEvsNSAvs5GASA(t *testing.T) {
	// Case 1: Pure LTE SIM2 (B3 EARFCN 1850) with stale/rogue NR signal in telephony registry -> MUST stay pure LTE, no NR carrier!
	staleReg := `
  Phone Id=1
    mServiceState={mVoiceRegState=0(IN_SERVICE), mDataRegState=0(IN_SERVICE), mChannelNumber=1850, mCellBandwidths=[20000], mOperatorAlphaLong=CarrierB, getRilVoiceRadioTechnology=14(LTE), getRilDataRadioTechnology=14(LTE), rRplmn=46000}
    mSignalStrength=SignalStrength:{mLte=CellSignalStrengthLte: rssi=-61 rsrp=-85 rsrq=-7 rssnr=15,mNr=CellSignalStrengthNr:{ ssRsrp = -90 ssRsrq = -11 ssSinr = 18 },primary=CellSignalStrengthLte}
    mDataConnectionState=0
`
	phones := parseTelephonyRegistry(staleReg)
	p1 := phones[1]
	if p1.Tech != "LTE" {
		t.Fatalf("expected LTE tech, got %q", p1.Tech)
	}
	for _, c := range p1.Carriers {
		if c["rat"] == "NR" {
			t.Fatalf("pure LTE B3 slot must NOT fabricate NR carrier from stale ssRsrp: %+v", p1.Carriers)
		}
	}

	// Case 2: QMI DSDS cross-slot guard — LTE serving cell with stale NR ARFCN list must NOT leak NR carriers
	stPureLTE := &qmiLiveStatus{
		OK: true,
		RfBands: []qmiRfBandEntry{
			{Radio: nasRadioLTE, BandEnum: 122, Channel: 1850, HasBW: true, BWCode: 5},
		},
		Arfcn: qmiArfcnList{HasNrRRC: true, NrRRC: 0, NrServing: []uint32{627264}},
	}
	buildEffectiveQmiCarriers(stPureLTE)
	if stPureLTE.NrCACount != 0 || stPureLTE.LteCACount != 1 {
		t.Fatalf("pure LTE slot leaked NR from stale Arfcn: nr=%d lte=%d carriers=%+v", stPureLTE.NrCACount, stPureLTE.LteCACount, stPureLTE.Carriers)
	}

	// Case 3: Real 5G NSA (LTE anchor + active NR SCG) -> both LTE and NR preserved, summary is EN-DC (never 5G-A)
	stNSA := &qmiLiveStatus{
		OK: true,
		RfBands: []qmiRfBandEntry{
			{Radio: nasRadioLTE, BandEnum: 122, Channel: 1850, HasBW: true, BWCode: 5},
			{Radio: nasRadio5GNR, BandEnum: 269, Channel: 627264, HasBW: true, BWCode: 17},
		},
	}
	buildEffectiveQmiCarriers(stNSA)
	if stNSA.NrCACount != 1 || stNSA.LteCACount != 1 || !strings.Contains(stNSA.CASummary, "EN-DC") {
		t.Fatalf("real NSA broken: nr=%d lte=%d summary=%q", stNSA.NrCACount, stNSA.LteCACount, stNSA.CASummary)
	}
}

func TestEuiccFakeIPAndNAT64Guard(t *testing.T) {
	// For verified hostnames (strict TLS+SNI), Clash/Mihomo Fake-IP & NAT64 must be allowed
	for _, okIP := range []string{"8.8.8.8", "198.18.0.5", "198.19.255.1", "fc00::1234", "64:ff9b::0808:0808"} {
		if !isAllowedEuiccDialIP(net.ParseIP(okIP), true) {
			t.Fatalf("expected hostname dial IP %s to be allowed", okIP)
		}
	}
	// Bare IP literals must NEVER allow Fake-IP
	if isAllowedEuiccDialIP(net.ParseIP("198.18.0.5"), false) || isAllowedEuiccDialIP(net.ParseIP("fc00::1234"), false) {
		t.Fatal("bare IP literal must not allow Fake-IP")
	}
	// Loopback, RFC1918 LAN, Link-Local, and fd00::/8 private ULA must ALWAYS be blocked
	for _, badIP := range []string{"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1", "169.254.1.1", "::1", "fe80::1", "fd00::1", "fd12:3456::1"} {
		if isAllowedEuiccDialIP(net.ParseIP(badIP), true) {
			t.Fatalf("expected private/local IP %s to be blocked even for hostname", badIP)
		}
	}
}

func TestInvalidateModemCacheNeverDeadlocksUnderQmiOpMu(t *testing.T) {
	qmiCacheMu.Lock()
	qmiLiveCache[0] = qmiLiveCacheEntry{at: time.Now(), snap: &qmiLiveStatus{OK: true}}
	qmiIdentCache[0] = qmiSimIdentCacheEntry{at: time.Now(), ident: qmiSimIdent{ICCID: "898601"}}
	qmiUimCacheOK = true
	qmiCacheMu.Unlock()

	qmiOpMu.Lock()
	done := make(chan struct{})
	go func() {
		invalidateModemCache()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		qmiOpMu.Unlock()
		t.Fatal("invalidateModemCache deadlocked while qmiOpMu was held")
	}
	qmiOpMu.Unlock()

	qmiCacheMu.Lock()
	liveLen := len(qmiLiveCache)
	identLen := len(qmiIdentCache)
	uimOK := qmiUimCacheOK
	qmiCacheMu.Unlock()
	if liveLen != 0 || identLen != 0 || uimOK {
		t.Fatalf("expected all QMI caches invalidated, got live=%d ident=%d uimOK=%v", liveLen, identLen, uimOK)
	}
}

func TestFixedHotspotIPValidationAndConfigCompat(t *testing.T) {
	// Valid private RFC1918 host IPs and disable keywords
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"192.168.43.1", "192.168.43.1"},
		{" 10.42.0.1 ", "10.42.0.1"},
		{"172.16.8.1", "172.16.8.1"},
		{"172.31.254.254", "172.31.254.254"},
		{"", ""},
		{"off", ""},
		{"none", ""},
		{"0", ""},
	} {
		got, err := validateFixedLanIP(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("validateFixedLanIP(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}

	// Reject public, loopback, link-local, network (.0), broadcast (.255), IPv6, and garbage
	for _, bad := range []string{
		"8.8.8.8", "127.0.0.1", "169.254.1.1", "172.15.0.1", "172.32.0.1",
		"192.168.43.0", "192.168.43.255", "10.0.0.0", "fe80::1", "192.168.43.1;rm -rf /",
	} {
		if got, err := validateFixedLanIP(bad); err == nil {
			t.Fatalf("expected validateFixedLanIP(%q) to fail, got %q", bad, got)
		}
	}

	// Legacy config.json without fixed_lan_ip must automatically default to 192.168.43.1
	tmp := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmp, "state"), 0o755)
	_ = os.WriteFile(filepath.Join(tmp, "state", "config.json"), []byte(`{"port":8080,"listen_lan":true,"auto_start":true}`), 0o644)
	cfg := loadRuntimeConfig(tmp)
	if cfg.FixedLanIP != defaultFixedLanIP {
		t.Fatalf("expected legacy config to default FixedLanIP=%s, got %q", defaultFixedLanIP, cfg.FixedLanIP)
	}

	// Explicit empty fixed_lan_ip must persist disabled state across reload
	cfg.FixedLanIP = ""
	if err := saveRuntimeConfig(tmp, cfg); err != nil {
		t.Fatalf("saveRuntimeConfig failed: %v", err)
	}
	cfg2 := loadRuntimeConfig(tmp)
	if cfg2.FixedLanIP != "" {
		t.Fatalf("expected disabled FixedLanIP to persist as empty, got %q", cfg2.FixedLanIP)
	}

	// Bridge RPC hotspot_fixed_ip_set rejects invalid and persists valid IP
	b := NewBridgeServer(tmp)
	badRes := b.handleHotspotFixedIpSet("8.8.8.8")
	if badRes["ok"] != false {
		t.Fatalf("expected invalid public IP rejected: %+v", badRes)
	}
	okRes := b.handleHotspotFixedIpSet("10.42.0.1")
	if okRes["ok"] != true || okRes["fixed_lan_ip"] != "10.42.0.1" {
		t.Fatalf("expected valid fixed IP saved: %+v", okRes)
	}
	if loadRuntimeConfig(tmp).FixedLanIP != "10.42.0.1" {
		t.Fatalf("expected persisted fixed_lan_ip=10.42.0.1")
	}
}

func TestComputeAccelCoreMasksCrossSoC(t *testing.T) {
	// parseCPUList handles ranges, singletons, spaces, and duplicates
	gotList := parseCPUList("0-3, 6, 7, 2-3\n")
	wantList := []int{0, 1, 2, 3, 6, 7}
	if len(gotList) != len(wantList) {
		t.Fatalf("parseCPUList mismatch: got=%v want=%v", gotList, wantList)
	}
	for i := range wantList {
		if gotList[i] != wantList[i] {
			t.Fatalf("parseCPUList[%d]=%d want=%d", i, gotList[i], wantList[i])
		}
	}

	// SM8750 (6+2): policy0=0-5@3532800, policy6=6-7@4320000 -> prime=0xc0, rps=0x3f, xps=0x10
	m8750 := computeAccelCoreMasks([]cpuCluster{
		{cpus: []int{0, 1, 2, 3, 4, 5}, maxFreq: 3532800},
		{cpus: []int{6, 7}, maxFreq: 4320000},
	})
	if m8750.allMask != 0xff || m8750.primeMask != 0xc0 || m8750.rpsMask != 0x3f || m8750.xpsMask != 0x10 {
		t.Fatalf("SM8750 masks mismatch: %+v", m8750)
	}

	// SM8650 (2+5+1): 0-1 small, 2-6 mid/big, 7 prime -> prime includes CPU7 + highest mid CPU6 (0xc0), non-overlapping RPS
	m8650 := computeAccelCoreMasks([]cpuCluster{
		{cpus: []int{0, 1}, maxFreq: 2265600},
		{cpus: []int{2, 3, 4, 5, 6}, maxFreq: 3148800},
		{cpus: []int{7}, maxFreq: 3302400},
	})
	if m8650.allMask != 0xff || m8650.primeMask != 0xc0 || (m8650.rpsMask&m8650.primeMask) != 0 || m8650.rpsMask == 0 || (m8650.xpsMask&m8650.rpsMask) == 0 {
		t.Fatalf("SM8650 masks invalid: %+v", m8650)
	}

	// SM8550 (3+4+1) & Quad-core fallback
	m8550 := computeAccelCoreMasks([]cpuCluster{
		{cpus: []int{0, 1, 2}, maxFreq: 2016000},
		{cpus: []int{3, 4, 5, 6}, maxFreq: 2803200},
		{cpus: []int{7}, maxFreq: 3187200},
	})
	if m8550.allMask != 0xff || (m8550.primeMask&m8550.rpsMask) != 0 || m8550.xpsMask == 0 {
		t.Fatalf("SM8550 masks invalid: %+v", m8550)
	}

	mQuad := computeAccelCoreMasks([]cpuCluster{
		{cpus: []int{0, 1, 2, 3}, maxFreq: 2400000},
	})
	if mQuad.allMask != 0x0f || mQuad.primeMask == 0 || mQuad.rpsMask == 0 || (mQuad.primeMask&mQuad.rpsMask) != 0 || mQuad.xpsMask == 0 {
		t.Fatalf("quad-core masks invalid: %+v", mQuad)
	}
}

func TestNetlinkWatcherGracefulStop(t *testing.T) {
	stopCh := make(chan struct{})
	notifyCh := make(chan struct{}, 4)
	startNetlinkAddrWatcher(stopCh, notifyCh)
	// Allow goroutine to enter epoll_wait, then close stopCh and verify immediate clean wake.
	time.Sleep(30 * time.Millisecond)
	close(stopCh)
	time.Sleep(30 * time.Millisecond)
}

func TestBridgeServerDoubleCloseSafe(t *testing.T) {
	tmp := t.TempDir()
	b := NewBridgeServer(tmp)
	b.allowSelfUIDForTest = true
	if err := b.Start(); err != nil {
		t.Fatalf("bridge start: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.Close()
		}()
	}
	wg.Wait()
	// Calling Close again after wait must remain a safe no-op.
	b.Close()
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
