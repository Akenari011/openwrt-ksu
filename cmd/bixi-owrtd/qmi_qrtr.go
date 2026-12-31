package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	afQipcrtr       = 42
	qrtrPortCtrl    = 0xfffffffe
	qrtrTypeNewSrv  = 4
	qrtrTypeNewLook = 10

	qmiServiceDMS = 0x02
	qmiServiceNAS = 0x03
	qmiServiceUIM = 0x0b

	qmiKindRequest  = 0x00
	qmiKindResponse = 0x02

	qmiTLVResult = 0x02

	qmiErrNone           = 0x0000
	qmiErrMalformedMsg   = 0x0001
	qmiErrNoEffect       = 0x001a
	qmiErrInvalidArg     = 0x0030
	qmiErrInfoUnavail    = 0x004a
	qmiErrIncompatState  = 0x005a
	qmiErrNotSupported   = 0x005e
	qmiErrNoNetwork      = 0x000d
	qmiErrDeviceNotRdy   = 0x0034

	dmsMsgGetMSISDN        = 0x0024
	dmsMsgGetDeviceIDs     = 0x0025
	dmsMsgGetBandCaps      = 0x0045
	dmsMsgBindSubscription = 0x0054
	dmsSubPrimary          = uint32(1)
	dmsSubSecondary        = uint32(2)

	uimMsgReadTransparent = 0x0020

	nasMsgGetServingSystem   = 0x0024
	nasMsgGetRfBandInfo      = 0x0031
	nasMsgSetSelPref         = 0x0033
	nasMsgGetSelPref         = 0x0034
	nasMsgGetCellLocation    = 0x0043
	nasMsgBindSubscription   = 0x0045
	nasMsgGetSystemInfo      = 0x004d
	nasMsgGetSignalInfo      = 0x004f
	nasMsgGetLteCphyCaInfo   = 0x00ac
	nasMsgGetArfcnList       = 0x00d2
	nasMsgGetLteCellLock     = 0x00d7
	nasMsgSetLteCellLock     = 0x00d8
	nasMsgSetNrCellLock      = 0x010e
	nasMsgGetNrCellLock      = 0x010f
	nasMsgGetPhyChannelInfo  = 0x0148
	nasMsgGetLteCellLockFull = 0x015a
	nasSubPrimary            = uint8(0)
	nasSubSecondary          = uint8(1)

	nasRadioGSM     = uint8(4)
	nasRadioUMTS    = uint8(5)
	nasRadioLTE     = uint8(8)
	nasRadioTDSCDMA = uint8(9)
	nasRadio5GNR    = uint8(12)

	nasNrModeBoth    = uint32(0) // SA + NSA
	nasNrModeNSAOnly = uint32(1) // NSA only (SA disabled)
	nasNrModeSAOnly  = uint32(2) // SA only (NSA disabled)

	nasNrCellTypePCI      = uint32(0)
	nasNrCellTypeARFCN    = uint32(1)
	nasNrCellTypeNone     = uint32(2)
	nasNrCellTypeMultiPCI = uint32(3)

	ratModeGSM     = uint16(1 << 2)
	ratModeUMTS    = uint16(1 << 3)
	ratModeLTE     = uint16(1 << 4)
	ratModeNR5G    = uint16(1 << 6)
	ratModeAutoAll = ratModeGSM | ratModeUMTS | ratModeLTE | ratModeNR5G
	ratModeNR5GLTE = ratModeLTE | ratModeNR5G
	ratModeLTEOnly = ratModeLTE
	ratModeNROnly  = ratModeNR5G
)

var (
	qmiOpMu         sync.Mutex
	qmiCacheMu      sync.Mutex
	qmiCapsCache    = map[int]qmiBandCapsCacheEntry{}
	qmiCapsTTL      = 5 * time.Minute
	qmiIMEICache    [2]string
	qmiIMEILoaded   bool
	qmiIMEIMu       sync.Mutex
	qmiIdentCache   = map[int]qmiSimIdentCacheEntry{}
	qmiIdentTTL     = 5 * time.Minute
	qmiIdentMissTTL = 60 * time.Second
	qmiLiveCache    = map[int]qmiLiveCacheEntry{}
	qmiLiveTTL      = 1200 * time.Millisecond
)

type qmiBandCapsCacheEntry struct {
	at   time.Time
	caps qmiBandCaps
}

type qmiSimIdent struct {
	ICCID  string
	IMSI   string
	MSISDN string
}

type qmiSimIdentCacheEntry struct {
	at    time.Time
	ident qmiSimIdent
}

type qmiLiveCacheEntry struct {
	at   time.Time
	snap *qmiLiveStatus
}

// sockaddrQrtr matches Linux uapi `struct sockaddr_qrtr` (12 bytes on ARM64/x86_64).
type sockaddrQrtr struct {
	Family uint16
	Pad    uint16
	Node   uint32
	Port   uint32
}

type qrtrAddr struct {
	Node uint32
	Port uint32
}

type qmiTLV struct {
	Tag uint8
	Val []byte
}

type qmiMessage struct {
	Kind uint8
	Txn  uint16
	ID   uint16
	TLVs []qmiTLV
}

type qmiError struct {
	Code uint16
	Ctx  string
}

func (e *qmiError) Error() string {
	if e.Ctx != "" {
		return fmt.Sprintf("QMI error 0x%04x [%s]", e.Code, e.Ctx)
	}
	return fmt.Sprintf("QMI error 0x%04x", e.Code)
}

func isQmiNoEffect(err error) bool {
	var qe *qmiError
	return errors.As(err, &qe) && qe.Code == qmiErrNoEffect
}

func isQmiExtLteRetryable(err error) bool {
	var qe *qmiError
	return errors.As(err, &qe) && (qe.Code == qmiErrNotSupported || qe.Code == qmiErrInvalidArg || qe.Code == qmiErrMalformedMsg)
}

func isQmiInfoUnavail(err error) bool {
	var qe *qmiError
	return errors.As(err, &qe) && (qe.Code == qmiErrInfoUnavail || qe.Code == qmiErrNotSupported || qe.Code == qmiErrNoNetwork || qe.Code == qmiErrDeviceNotRdy)
}

func (m *qmiMessage) tlv(tag uint8) ([]byte, bool) {
	for _, t := range m.TLVs {
		if t.Tag == tag {
			return t.Val, true
		}
	}
	return nil, false
}

func (m *qmiMessage) with(tag uint8, val []byte) *qmiMessage {
	cp := make([]byte, len(val))
	copy(cp, val)
	m.TLVs = append(m.TLVs, qmiTLV{Tag: tag, Val: cp})
	return m
}

func (m *qmiMessage) encode() []byte {
	bodyLen := 0
	for _, t := range m.TLVs {
		bodyLen += 3 + len(t.Val)
	}
	out := make([]byte, 7+bodyLen)
	out[0] = m.Kind
	binary.LittleEndian.PutUint16(out[1:3], m.Txn)
	binary.LittleEndian.PutUint16(out[3:5], m.ID)
	binary.LittleEndian.PutUint16(out[5:7], uint16(bodyLen))
	off := 7
	for _, t := range m.TLVs {
		out[off] = t.Tag
		binary.LittleEndian.PutUint16(out[off+1:off+3], uint16(len(t.Val)))
		copy(out[off+3:], t.Val)
		off += 3 + len(t.Val)
	}
	return out
}

func decodeQmiMessage(buf []byte) (*qmiMessage, error) {
	if len(buf) < 7 {
		return nil, errors.New("short QMI header")
	}
	bodyLen := int(binary.LittleEndian.Uint16(buf[5:7]))
	if 7+bodyLen > len(buf) {
		return nil, errors.New("truncated QMI body")
	}
	msg := &qmiMessage{
		Kind: buf[0],
		Txn:  binary.LittleEndian.Uint16(buf[1:3]),
		ID:   binary.LittleEndian.Uint16(buf[3:5]),
	}
	rest := buf[7 : 7+bodyLen]
	for len(rest) > 0 {
		if len(rest) < 3 {
			return nil, errors.New("truncated QMI TLV header")
		}
		tag := rest[0]
		tlen := int(binary.LittleEndian.Uint16(rest[1:3]))
		if 3+tlen > len(rest) {
			return nil, errors.New("truncated QMI TLV value")
		}
		val := make([]byte, tlen)
		copy(val, rest[3:3+tlen])
		msg.TLVs = append(msg.TLVs, qmiTLV{Tag: tag, Val: val})
		rest = rest[3+tlen:]
	}
	return msg, nil
}

// ---------- Low-level Linux AF_QIPCRTR socket ----------

type qrtrSocket struct {
	fd int
}

// openQrtrSocket creates a datagram AF_QIPCRTR socket without explicit bind(), matching
// bunnylock and qcom-band-menu on Android kernels (kernel auto-assigns an ephemeral port).
func openQrtrSocket() (*qrtrSocket, error) {
	r1, _, e1 := syscall.Syscall(syscall.SYS_SOCKET, uintptr(afQipcrtr), uintptr(syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC), 0)
	if e1 != 0 {
		return nil, fmt.Errorf("socket(AF_QIPCRTR): %w", e1)
	}
	return &qrtrSocket{fd: int(r1)}, nil
}

func (s *qrtrSocket) close() {
	if s != nil && s.fd >= 0 {
		_ = syscall.Close(s.fd)
		s.fd = -1
	}
}

func (s *qrtrSocket) localAddr() (qrtrAddr, error) {
	var sa sockaddrQrtr
	slen := uint32(unsafe.Sizeof(sa))
	_, _, e := syscall.Syscall(syscall.SYS_GETSOCKNAME, uintptr(s.fd), uintptr(unsafe.Pointer(&sa)), uintptr(unsafe.Pointer(&slen)))
	if e != 0 {
		return qrtrAddr{}, fmt.Errorf("getsockname(AF_QIPCRTR): %w", e)
	}
	return qrtrAddr{Node: sa.Node, Port: sa.Port}, nil
}

func (s *qrtrSocket) setRecvTimeout(d time.Duration) error {
	if d <= 0 {
		d = 50 * time.Millisecond
	}
	tv := syscall.NsecToTimeval(d.Nanoseconds())
	if tv.Sec == 0 && tv.Usec < 10000 {
		tv.Usec = 10000
	}
	return syscall.SetsockoptTimeval(s.fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)
}

func (s *qrtrSocket) sendTo(buf []byte, to qrtrAddr) error {
	if len(buf) == 0 {
		return nil
	}
	sa := sockaddrQrtr{Family: afQipcrtr, Node: to.Node, Port: to.Port}
	_, _, e := syscall.Syscall6(
		syscall.SYS_SENDTO,
		uintptr(s.fd),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		0,
		uintptr(unsafe.Pointer(&sa)),
		unsafe.Sizeof(sa),
	)
	if e != 0 {
		return fmt.Errorf("sendto(AF_QIPCRTR): %w", e)
	}
	return nil
}

func (s *qrtrSocket) recvFrom(buf []byte, timeout time.Duration) (int, qrtrAddr, error) {
	if err := s.setRecvTimeout(timeout); err != nil {
		return 0, qrtrAddr{}, err
	}
	var sa sockaddrQrtr
	slen := uint32(unsafe.Sizeof(sa))
	for {
		n, _, e := syscall.Syscall6(
			syscall.SYS_RECVFROM,
			uintptr(s.fd),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			0,
			uintptr(unsafe.Pointer(&sa)),
			uintptr(unsafe.Pointer(&slen)),
		)
		if e == syscall.EINTR {
			continue
		}
		if e != 0 {
			return 0, qrtrAddr{}, e
		}
		return int(n), qrtrAddr{Node: sa.Node, Port: sa.Port}, nil
	}
}

func qrtrLookupService(service uint32, timeout time.Duration) (qrtrAddr, error) {
	sock, err := openQrtrSocket()
	if err != nil {
		return qrtrAddr{}, err
	}
	defer sock.close()

	ctrlNode := uint32(1)
	if local, err := sock.localAddr(); err == nil {
		ctrlNode = local.Node
	}

	var pkt [20]byte
	binary.LittleEndian.PutUint32(pkt[0:4], qrtrTypeNewLook)
	binary.LittleEndian.PutUint32(pkt[4:8], service)
	if err := sock.sendTo(pkt[:], qrtrAddr{Node: ctrlNode, Port: qrtrPortCtrl}); err != nil {
		return qrtrAddr{}, err
	}

	deadline := time.Now().Add(timeout)
	var buf [64]byte
	var found qrtrAddr
	hasFound := false
	for {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		n, from, err := sock.recvFrom(buf[:], left)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				break
			}
			return qrtrAddr{}, err
		}
		if n < 20 || from.Port != qrtrPortCtrl {
			continue
		}
		cmd := binary.LittleEndian.Uint32(buf[0:4])
		if cmd != qrtrTypeNewSrv {
			continue
		}
		svc := binary.LittleEndian.Uint32(buf[4:8])
		inst := binary.LittleEndian.Uint32(buf[8:12])
		node := binary.LittleEndian.Uint32(buf[12:16])
		port := binary.LittleEndian.Uint32(buf[16:20])
		if svc == 0 && inst == 0 && node == 0 && port == 0 {
			break
		}
		if svc == service && port != 0 && !hasFound {
			found = qrtrAddr{Node: node, Port: port}
			hasFound = true
		}
	}
	if !hasFound {
		return qrtrAddr{}, fmt.Errorf("QRTR service 0x%02x not found", service)
	}
	return found, nil
}

type qmiClient struct {
	sock *qrtrSocket
	peer qrtrAddr
	txn  uint16
}

func openQmiClient(service uint32, lookupTimeout time.Duration) (*qmiClient, error) {
	peer, err := qrtrLookupService(service, lookupTimeout)
	if err != nil {
		return nil, err
	}
	sock, err := openQrtrSocket()
	if err != nil {
		return nil, err
	}
	return &qmiClient{sock: sock, peer: peer, txn: 1}, nil
}

func (c *qmiClient) close() {
	if c != nil && c.sock != nil {
		c.sock.close()
	}
}

func (c *qmiClient) call(req *qmiMessage, timeout time.Duration) (*qmiMessage, error) {
	txn := c.txn
	c.txn++
	if c.txn == 0 {
		c.txn = 1
	}
	req.Kind = qmiKindRequest
	req.Txn = txn
	raw := req.encode()
	if err := c.sock.sendTo(raw, c.peer); err != nil {
		return nil, err
	}

	deadline := time.Now().Add(timeout)
	buf := make([]byte, 8192)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return nil, fmt.Errorf("QMI msg 0x%04x timeout", req.ID)
		}
		n, from, err := c.sock.recvFrom(buf, left)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, fmt.Errorf("QMI msg 0x%04x timeout", req.ID)
			}
			return nil, err
		}
		if from.Port == qrtrPortCtrl || from != c.peer || n < 7 {
			continue
		}
		resp, err := decodeQmiMessage(buf[:n])
		if err != nil {
			continue
		}
		if resp.Kind != qmiKindResponse || resp.Txn != txn || resp.ID != req.ID {
			continue
		}
		if resTLV, ok := resp.tlv(qmiTLVResult); ok && len(resTLV) >= 4 {
			res := binary.LittleEndian.Uint16(resTLV[0:2])
			code := binary.LittleEndian.Uint16(resTLV[2:4])
			if res != 0 && code != qmiErrNone {
				return resp, &qmiError{Code: code}
			}
		}
		return resp, nil
	}
}

// ---------- Bitmask helpers (exact match to bixi-qmi-menu/src/bands.rs) ----------

func mask64ToBands(mask uint64) []uint16 {
	var out []uint16
	for bit := uint16(0); bit < 64; bit++ {
		if (mask>>bit)&1 != 0 {
			out = append(out, bit+1)
		}
	}
	return out
}

func maskWordsToBands(words []uint64) []uint16 {
	var out []uint16
	for wi, w := range words {
		if w == 0 {
			continue
		}
		base := uint16(wi * 64)
		for bit := uint16(0); bit < 64; bit++ {
			if (w>>bit)&1 != 0 {
				out = append(out, base+bit+1)
			}
		}
	}
	return out
}

func bandsToMaskWords(bands []uint16, numWords int) []uint64 {
	words := make([]uint64, numWords)
	maxBand := uint16(numWords * 64)
	for _, b := range bands {
		if b >= 1 && b <= maxBand {
			idx := int(b - 1)
			words[idx/64] |= uint64(1) << uint(idx%64)
		}
	}
	return words
}

func encodeMaskWordsLE(words []uint64) []byte {
	out := make([]byte, len(words)*8)
	for i, w := range words {
		binary.LittleEndian.PutUint64(out[i*8:(i+1)*8], w)
	}
	return out
}

func decodeMaskWordsLE(raw []byte, numWords int) ([]uint64, bool) {
	if len(raw) < numWords*8 {
		return nil, false
	}
	words := make([]uint64, numWords)
	for i := 0; i < numWords; i++ {
		words[i] = binary.LittleEndian.Uint64(raw[i*8 : (i+1)*8])
	}
	return words, true
}

func isAllZeroWords(words []uint64) bool {
	for _, w := range words {
		if w != 0 {
			return false
		}
	}
	return true
}

func formatBandsCSV(bands []uint16) string {
	if len(bands) == 0 {
		return ""
	}
	cp := append([]uint16(nil), bands...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	parts := make([]string, 0, len(cp))
	var prev uint16
	for _, b := range cp {
		if b == 0 || b == prev {
			continue
		}
		prev = b
		parts = append(parts, strconv.Itoa(int(b)))
	}
	return strings.Join(parts, ",")
}

func parseBandsCSV(raw string) ([]uint16, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, ",")
	seen := map[uint16]bool{}
	var out []uint16
	for _, p := range parts {
		p = strings.TrimSpace(strings.TrimPrefix(strings.ToLower(p), "n"))
		p = strings.TrimPrefix(p, "b")
		if p == "" {
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 512 {
			return nil, fmt.Errorf("invalid band number: %q", p)
		}
		u := uint16(n)
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// ---------- QMI DMS: IMEI & Band Capabilities ----------

type qmiBandCaps struct {
	LegacyMask uint64
	LTEBands   []uint16
	NRBands    []uint16
}

func parseDMSBandArray(raw []byte) []uint16 {
	if len(raw) < 2 {
		return nil
	}
	cnt := int(binary.LittleEndian.Uint16(raw[0:2]))
	if len(raw) < 2+cnt*2 {
		cnt = (len(raw) - 2) / 2
	}
	out := make([]uint16, 0, cnt)
	for i := 0; i < cnt; i++ {
		b := binary.LittleEndian.Uint16(raw[2+i*2 : 4+i*2])
		if b > 0 {
			out = append(out, b)
		}
	}
	return out
}

func dmsBindSlot(dms *qmiClient, slot int) error {
	sub := dmsSubPrimary
	if slot == 1 {
		sub = dmsSubSecondary
	}
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], sub)
	_, err := dms.call((&qmiMessage{ID: dmsMsgBindSubscription}).with(0x01, b[:]), 3*time.Second)
	return err
}

func cleanAsciiDigits(raw []byte) string {
	var b strings.Builder
	for _, c := range raw {
		if c >= '0' && c <= '9' {
			b.WriteByte(c)
		}
	}
	s := b.String()
	if len(s) >= 14 && len(s) <= 17 {
		return s
	}
	return ""
}

func queryQmiIMEIs() ([2]string, error) {
	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	var imeis [2]string
	dms, err := openQmiClient(qmiServiceDMS, 2*time.Second)
	if err != nil {
		return imeis, err
	}
	defer dms.close()

	for slot := 0; slot < 2; slot++ {
		if err := dmsBindSlot(dms, slot); err != nil && slot == 1 {
			continue
		}
		resp, err := dms.call(&qmiMessage{ID: dmsMsgGetDeviceIDs}, 3*time.Second)
		if err != nil {
			continue
		}
		if v, ok := resp.tlv(0x11); ok {
			if imei := cleanAsciiDigits(v); imei != "" {
				if slot == 1 && imei == imeis[0] {
					continue
				}
				imeis[slot] = imei
			}
		}
	}
	if imeis[0] == "" && imeis[1] == "" {
		return imeis, errors.New("QMI DMS GetDeviceIds returned no IMEI")
	}
	return imeis, nil
}

func queryQmiBandCaps(slot int) (qmiBandCaps, error) {
	qmiCacheMu.Lock()
	if e, ok := qmiCapsCache[slot]; ok && time.Since(e.at) < qmiCapsTTL {
		qmiCacheMu.Unlock()
		return e.caps, nil
	}
	qmiCacheMu.Unlock()

	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	qmiCacheMu.Lock()
	if e, ok := qmiCapsCache[slot]; ok && time.Since(e.at) < qmiCapsTTL {
		qmiCacheMu.Unlock()
		return e.caps, nil
	}
	qmiCacheMu.Unlock()

	dms, err := openQmiClient(qmiServiceDMS, 2*time.Second)
	if err != nil {
		return qmiBandCaps{}, err
	}
	defer dms.close()

	_ = dmsBindSlot(dms, slot)
	resp, err := dms.call(&qmiMessage{ID: dmsMsgGetBandCaps}, 4*time.Second)
	if err != nil {
		return qmiBandCaps{}, err
	}

	var caps qmiBandCaps
	if v, ok := resp.tlv(0x01); ok && len(v) == 8 {
		caps.LegacyMask = binary.LittleEndian.Uint64(v)
	}
	lteMap := map[uint16]bool{}
	if v, ok := resp.tlv(0x10); ok && len(v) == 8 {
		for _, b := range mask64ToBands(binary.LittleEndian.Uint64(v)) {
			lteMap[b] = true
		}
	}
	if v, ok := resp.tlv(0x12); ok {
		for _, b := range parseDMSBandArray(v) {
			lteMap[b] = true
		}
	}
	for b := range lteMap {
		caps.LTEBands = append(caps.LTEBands, b)
	}
	sort.Slice(caps.LTEBands, func(i, j int) bool { return caps.LTEBands[i] < caps.LTEBands[j] })

	nrMap := map[uint16]bool{}
	if v, ok := resp.tlv(0x13); ok {
		for _, b := range parseDMSBandArray(v) {
			nrMap[b] = true
		}
	}
	for b := range nrMap {
		caps.NRBands = append(caps.NRBands, b)
	}
	sort.Slice(caps.NRBands, func(i, j int) bool { return caps.NRBands[i] < caps.NRBands[j] })

	qmiCacheMu.Lock()
	qmiCapsCache[slot] = qmiBandCapsCacheEntry{at: time.Now(), caps: caps}
	qmiCacheMu.Unlock()
	return caps, nil
}

// ---------- QMI NAS: Selection Preferences & Cell Lock ----------

type qmiSelPrefs struct {
	HasMode       bool
	ModePref      uint16
	HasBand       bool
	BandPref      uint64
	HasLTE64      bool
	LTE64         uint64
	HasExtLTE     bool
	ExtLTE        []uint64 // 4 words
	HasNRCombined bool
	NRCombined    []uint64 // 8 words (GET 0x28)
	HasNRMode     bool
	NRMode        uint32 // GET 0x2B: 0=SA+NSA, 1=NSA only, 2=SA only
	HasNRSA       bool
	NRSA          []uint64 // 8 words (GET 0x2C)
	HasNRNSA      bool
	NRNSA         []uint64 // 8 words (GET 0x2D)
	RawTLVs       map[string]int
}

func (p *qmiSelPrefs) lte64Bands() []uint16 {
	if p.HasLTE64 {
		return mask64ToBands(p.LTE64)
	}
	return nil
}

func (p *qmiSelPrefs) extLteBands() []uint16 {
	if p.HasExtLTE {
		return maskWordsToBands(p.ExtLTE)
	}
	return nil
}

func (p *qmiSelPrefs) lteBands() []uint16 {
	if p.HasExtLTE {
		return maskWordsToBands(p.ExtLTE)
	}
	if p.HasLTE64 {
		return mask64ToBands(p.LTE64)
	}
	return nil
}

func (p *qmiSelPrefs) nrCombinedBands() []uint16 {
	if p.HasNRCombined {
		return maskWordsToBands(p.NRCombined)
	}
	return nil
}

func (p *qmiSelPrefs) nrSABands() []uint16 {
	if p.HasNRSA {
		return maskWordsToBands(p.NRSA)
	}
	if p.HasNRCombined {
		return maskWordsToBands(p.NRCombined)
	}
	return nil
}

func (p *qmiSelPrefs) nrNSABands() []uint16 {
	if p.HasNRNSA {
		return maskWordsToBands(p.NRNSA)
	}
	if p.HasNRCombined {
		return maskWordsToBands(p.NRCombined)
	}
	return nil
}

func (p *qmiSelPrefs) nrModeDesc() string {
	if p.HasNRMode {
		switch p.NRMode {
		case nasNrModeBoth:
			return "SA + NSA"
		case nasNrModeNSAOnly:
			return "NSA Only"
		case nasNrModeSAOnly:
			return "SA Only"
		case 3:
			return "Disabled"
		}
	}
	if !p.HasNRSA || !p.HasNRNSA {
		return "SA + NSA"
	}
	saOn := !isAllZeroWords(p.NRSA)
	nsaOn := !isAllZeroWords(p.NRNSA)
	switch {
	case saOn && nsaOn:
		return "SA + NSA"
	case saOn && !nsaOn:
		return "SA Only"
	case !saOn && nsaOn:
		return "NSA Only"
	default:
		return "Disabled"
	}
}

func describeRatMode(mask uint16) string {
	var parts []string
	if mask&ratModeNR5G != 0 {
		parts = append(parts, "5GNR")
	}
	if mask&ratModeLTE != 0 {
		parts = append(parts, "LTE")
	}
	if mask&ratModeUMTS != 0 {
		parts = append(parts, "UMTS")
	}
	if mask&ratModeGSM != 0 {
		parts = append(parts, "GSM")
	}
	if len(parts) == 0 {
		return "None"
	}
	return strings.Join(parts, " + ")
}

func parseQmiSelPrefs(resp *qmiMessage) qmiSelPrefs {
	p := qmiSelPrefs{RawTLVs: map[string]int{}}
	if resp != nil {
		for _, t := range resp.TLVs {
			if t.Tag == qmiTLVResult {
				continue
			}
			p.RawTLVs[fmt.Sprintf("0x%02x", t.Tag)] = len(t.Val)
		}
	}
	if v, ok := resp.tlv(0x11); ok && len(v) == 2 {
		p.HasMode = true
		p.ModePref = binary.LittleEndian.Uint16(v)
	}
	if v, ok := resp.tlv(0x12); ok && len(v) == 8 {
		p.HasBand = true
		p.BandPref = binary.LittleEndian.Uint64(v)
	}
	if v, ok := resp.tlv(0x15); ok && len(v) == 8 {
		p.HasLTE64 = true
		p.LTE64 = binary.LittleEndian.Uint64(v)
	}
	if v, ok := resp.tlv(0x23); ok {
		if w, ok2 := decodeMaskWordsLE(v, 4); ok2 {
			p.HasExtLTE = true
			p.ExtLTE = w
		}
	}
	if v, ok := resp.tlv(0x28); ok {
		if w, ok2 := decodeMaskWordsLE(v, 8); ok2 {
			p.HasNRCombined = true
			p.NRCombined = w
		}
	}
	if v, ok := resp.tlv(0x2b); ok && len(v) == 4 {
		p.HasNRMode = true
		p.NRMode = binary.LittleEndian.Uint32(v)
	}
	if v, ok := resp.tlv(0x2c); ok {
		if w, ok2 := decodeMaskWordsLE(v, 8); ok2 {
			p.HasNRSA = true
			p.NRSA = w
		}
	}
	if v, ok := resp.tlv(0x2d); ok {
		if w, ok2 := decodeMaskWordsLE(v, 8); ok2 {
			p.HasNRNSA = true
			p.NRNSA = w
		}
	}
	return p
}

func nasBindSlot(nas *qmiClient, slot int) error {
	sub := nasSubPrimary
	if slot == 1 {
		sub = nasSubSecondary
	}
	_, err := nas.call((&qmiMessage{ID: nasMsgBindSubscription}).with(0x01, []byte{sub}), 3*time.Second)
	return err
}

func openNasForSlot(slot int) (*qmiClient, error) {
	nas, err := openQmiClient(qmiServiceNAS, 2*time.Second)
	if err != nil {
		return nil, err
	}
	if err := nasBindSlot(nas, slot); err != nil {
		// SIM1 primary works even if bind_subscription is unsupported on single-sub modem
		if slot != 0 {
			nas.close()
			return nil, fmt.Errorf("NAS bind slot %d: %w", slot, err)
		}
	}
	return nas, nil
}

type qmiSelUpdate struct {
	ModePref   *uint16
	BandPref   *uint64
	ExtLTE     []uint64 // 4 words if set
	NRAll      []uint64 // 8 words: sends combined 0x2B + SA 0x2F + NSA 0x30 (bunnylock/qcom-band-menu pattern)
	NRSA       []uint64 // 8 words if set independently
	NRNSA      []uint64 // 8 words if set independently
	NRMode     *uint32  // TLV 0x2E: 0=SA+NSA, 1=NSA only, 2=SA only
	PreferExtL bool
}

func applyQmiSelUpdate(nas *qmiClient, upd qmiSelUpdate) error {
	// Match bunnylock & qcom-band-menu on Android: CHANGE_PERMANENT (0x01) prevents
	// vendor qcrild from immediately reverting power-cycle-only band selections.
	const durPermanent = uint8(0x01)
	newStep := func() *qmiMessage {
		return (&qmiMessage{ID: nasMsgSetSelPref}).with(0x17, []byte{durPermanent})
	}
	sendStep := func(name string, msg *qmiMessage) error {
		_, err := nas.call(msg, 8*time.Second)
		if err != nil && !isQmiNoEffect(err) {
			var qe *qmiError
			if errors.As(err, &qe) {
				return &qmiError{Code: qe.Code, Ctx: name}
			}
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}

	if upd.ModePref != nil {
		var b [2]byte
		binary.LittleEndian.PutUint16(b[:], *upd.ModePref)
		if err := sendStep("mode", newStep().with(0x11, b[:])); err != nil {
			return err
		}
	}
	if upd.BandPref != nil {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], *upd.BandPref)
		if err := sendStep("legacy-bands", newStep().with(0x12, b[:])); err != nil {
			return err
		}
	}
	if len(upd.ExtLTE) == 4 {
		hasHigh := upd.ExtLTE[1] != 0 || upd.ExtLTE[2] != 0 || upd.ExtLTE[3] != 0
		if hasHigh || upd.PreferExtL {
			err := sendStep("lte-bands-ext", newStep().with(0x24, encodeMaskWordsLE(upd.ExtLTE)))
			if err != nil && !hasHigh && isQmiExtLteRetryable(err) {
				var b [8]byte
				binary.LittleEndian.PutUint64(b[:], upd.ExtLTE[0])
				if fbErr := sendStep("lte-bands-legacy", newStep().with(0x15, b[:])); fbErr != nil {
					return fbErr
				}
			} else if err != nil {
				return err
			} else if !hasHigh {
				// Best-effort sync of legacy 64-bit LTE TLV 0x15 so external tools reading 0x15 see the same lock.
				var b [8]byte
				binary.LittleEndian.PutUint64(b[:], upd.ExtLTE[0])
				_ = sendStep("lte-bands-legacy-sync", newStep().with(0x15, b[:]))
			}
		} else {
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], upd.ExtLTE[0])
			if err := sendStep("lte-bands", newStep().with(0x15, b[:])); err != nil {
				return err
			}
		}
	}
	if len(upd.NRAll) == 8 {
		// Per bunnylock & qcom-band-menu: write combined (0x2B), SA (0x2F), and NSA (0x30)
		// independently; succeed if at least one domain is accepted by the modem firmware.
		raw := encodeMaskWordsLE(upd.NRAll)
		var firstErr error
		anyOK := false
		for _, spec := range []struct {
			name string
			tag  uint8
		}{
			{"nr-combined", 0x2b},
			{"nr-sa", 0x2f},
			{"nr-nsa", 0x30},
		} {
			if err := sendStep(spec.name, newStep().with(spec.tag, raw)); err == nil {
				anyOK = true
			} else if firstErr == nil {
				firstErr = err
			}
		}
		if !anyOK && firstErr != nil {
			return firstErr
		}
	} else {
		if len(upd.NRSA) == 8 {
			if err := sendStep("nr-sa-bands", newStep().with(0x2f, encodeMaskWordsLE(upd.NRSA))); err != nil {
				return err
			}
		}
		if len(upd.NRNSA) == 8 {
			if err := sendStep("nr-nsa-bands", newStep().with(0x30, encodeMaskWordsLE(upd.NRNSA))); err != nil {
				return err
			}
		}
	}
	if upd.NRMode != nil {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], *upd.NRMode)
		if err := sendStep("nr-mode", newStep().with(0x2e, b[:])); err != nil {
			return err
		}
	}
	return nil
}

func scsKhzToEnum(khz uint32) (uint32, bool) {
	switch khz {
	case 15:
		return 0, true
	case 30:
		return 1, true
	case 60:
		return 2, true
	case 120:
		return 3, true
	case 240:
		return 4, true
	default:
		return 0, false
	}
}

func parseQmiNrCellLockResp(resp *qmiMessage) []string {
	var cells []string
	lt, ok := resp.tlv(0x10)
	if !ok || len(lt) < 4 {
		return cells
	}
	ltype := binary.LittleEndian.Uint32(lt[0:4])
	switch ltype {
	case nasNrCellTypePCI:
		if pv, ok := resp.tlv(0x11); ok && len(pv) >= 10 {
			pci := binary.LittleEndian.Uint16(pv[0:2])
			arfcn := binary.LittleEndian.Uint32(pv[6:10])
			cells = append(cells, fmt.Sprintf("nr:%d,%d", arfcn, pci))
		}
	case nasNrCellTypeARFCN:
		if av, ok := resp.tlv(0x12); ok && len(av) >= 9 {
			cnt := int(av[0])
			for i := 0; i < cnt && 1+i*8+8 <= len(av); i++ {
				off := 1 + i*8
				arfcn := binary.LittleEndian.Uint32(av[off : off+4])
				cells = append(cells, fmt.Sprintf("nr:%d,any", arfcn))
			}
		}
	case nasNrCellTypeMultiPCI:
		// Per bunnylock: freq_count(u8), then for each freq: pci_count(u8), pcis(u16*N), scs_mask(u16), arfcn(u32), band_mask(64B)
		if mv, ok := resp.tlv(0x13); ok && len(mv) >= 2 {
			freqCount := int(mv[0])
			off := 1
			for fi := 0; fi < freqCount && off < len(mv); fi++ {
				pciCount := int(mv[off])
				off++
				if off+pciCount*2+2+4 > len(mv) {
					break
				}
				pcis := make([]uint16, 0, pciCount)
				for pi := 0; pi < pciCount; pi++ {
					pcis = append(pcis, binary.LittleEndian.Uint16(mv[off:off+2]))
					off += 2
				}
				off += 2 // scs mask
				arfcn := binary.LittleEndian.Uint32(mv[off : off+4])
				off += 4
				if off+64 <= len(mv) {
					off += 64 // NR band mask
				}
				for _, p := range pcis {
					cells = append(cells, fmt.Sprintf("nr:%d,%d", arfcn, p))
				}
			}
		}
	}
	return cells
}

func queryQmiCellLocks(nas *qmiClient) []string {
	var cells []string
	// Prefer 0x015A (full 32-bit EARFCN) per bunnylock, fall back to 0x00D7 (16-bit EARFCN).
	if resp, err := nas.call(&qmiMessage{ID: nasMsgGetLteCellLockFull}, 3*time.Second); err == nil {
		if v, ok := resp.tlv(0x10); ok && len(v) >= 1 {
			cnt := int(v[0])
			for i := 0; i < cnt && 1+i*6+6 <= len(v); i++ {
				off := 1 + i*6
				pci := binary.LittleEndian.Uint16(v[off : off+2])
				earfcn := binary.LittleEndian.Uint32(v[off+2 : off+6])
				cells = append(cells, fmt.Sprintf("lte:%d,%d", earfcn, pci))
			}
		}
	} else if resp, err := nas.call(&qmiMessage{ID: nasMsgGetLteCellLock}, 3*time.Second); err == nil {
		if v, ok := resp.tlv(0x10); ok && len(v) >= 1 {
			cnt := int(v[0])
			for i := 0; i < cnt && 1+i*4+4 <= len(v); i++ {
				off := 1 + i*4
				pci := binary.LittleEndian.Uint16(v[off : off+2])
				earfcn := binary.LittleEndian.Uint16(v[off+2 : off+4])
				cells = append(cells, fmt.Sprintf("lte:%d,%d", earfcn, pci))
			}
		}
	}
	if resp, err := nas.call(&qmiMessage{ID: nasMsgGetNrCellLock}, 3*time.Second); err == nil {
		cells = append(cells, parseQmiNrCellLockResp(resp)...)
	}
	return cells
}

func setQmiLteCellLock(nas *qmiClient, earfcn uint32, pci uint16) error {
	val := make([]byte, 7)
	val[0] = 1
	binary.LittleEndian.PutUint16(val[1:3], pci)
	binary.LittleEndian.PutUint32(val[3:7], earfcn)
	_, err := nas.call((&qmiMessage{ID: nasMsgSetLteCellLock}).with(0x01, val).with(0x10, []byte{1}), 8*time.Second)
	if err != nil && isQmiNoEffect(err) {
		return nil
	}
	var qe *qmiError
	if errors.As(err, &qe) && qe.Code == qmiErrIncompatState {
		return fmt.Errorf("基带要求先关闭 LTE（可短暂开关飞行模式）后再修改 LTE 小区锁 (QMI 0x005a)")
	}
	return err
}

func clearQmiLteCellLock(nas *qmiClient) error {
	_, err := nas.call((&qmiMessage{ID: nasMsgSetLteCellLock}).with(0x01, []byte{0}).with(0x10, []byte{1}), 8*time.Second)
	if err != nil && (isQmiNoEffect(err) || isQmiInfoUnavail(err)) {
		return nil
	}
	return err
}

func setQmiNrCellLockPCI(nas *qmiClient, arfcn uint32, pci uint16, scsKhz uint32, band uint16) error {
	scsEnum, ok := scsKhzToEnum(scsKhz)
	if !ok {
		return fmt.Errorf("NR SCS 须为 15/30/60/120/240 kHz")
	}
	if band < 1 || band > 512 {
		return fmt.Errorf("NR 频段超出范围: n%d", band)
	}
	mask := bandsToMaskWords([]uint16{band}, 8)
	pval := make([]byte, 74)
	binary.LittleEndian.PutUint16(pval[0:2], pci)
	binary.LittleEndian.PutUint32(pval[2:6], scsEnum)
	binary.LittleEndian.PutUint32(pval[6:10], arfcn)
	copy(pval[10:74], encodeMaskWordsLE(mask))

	var tbuf [4]byte
	binary.LittleEndian.PutUint32(tbuf[:], nasNrCellTypePCI)
	_, err := nas.call((&qmiMessage{ID: nasMsgSetNrCellLock}).with(0x01, tbuf[:]).with(0x10, pval), 8*time.Second)
	if err != nil && isQmiNoEffect(err) {
		return nil
	}
	return err
}

func setQmiNrCellLockARFCN(nas *qmiClient, arfcn uint32, scsKhz uint32) error {
	scsEnum, ok := scsKhzToEnum(scsKhz)
	if !ok {
		return fmt.Errorf("NR SCS 须为 15/30/60/120/240 kHz")
	}
	aval := make([]byte, 9)
	aval[0] = 1
	binary.LittleEndian.PutUint32(aval[1:5], arfcn)
	binary.LittleEndian.PutUint32(aval[5:9], scsEnum)

	var tbuf [4]byte
	binary.LittleEndian.PutUint32(tbuf[:], nasNrCellTypeARFCN)
	_, err := nas.call((&qmiMessage{ID: nasMsgSetNrCellLock}).with(0x01, tbuf[:]).with(0x11, aval), 8*time.Second)
	if err != nil && isQmiNoEffect(err) {
		return nil
	}
	return err
}

func clearQmiNrCellLock(nas *qmiClient) error {
	// Per bixi-qmi-menu & bunnylock: Qualcomm firmware rejects type=2 when already unlocked.
	if resp, err := nas.call(&qmiMessage{ID: nasMsgGetNrCellLock}, 3*time.Second); err == nil {
		if lt, ok := resp.tlv(0x10); ok && len(lt) >= 4 && binary.LittleEndian.Uint32(lt[0:4]) == nasNrCellTypeNone {
			return nil
		}
	}
	var tbuf [4]byte
	binary.LittleEndian.PutUint32(tbuf[:], nasNrCellTypeNone)
	_, err := nas.call((&qmiMessage{ID: nasMsgSetNrCellLock}).with(0x01, tbuf[:]), 8*time.Second)
	if err != nil && (isQmiNoEffect(err) || isQmiInfoUnavail(err)) {
		return nil
	}
	return err
}

// ---------- QMI UIM (0x0B): EF_ICCID / EF_IMSI & DMS MSISDN ----------

func decodeBcdIccid(raw []byte) string {
	var b strings.Builder
	for _, x := range raw {
		lo := x & 0x0f
		hi := (x >> 4) & 0x0f
		if lo == 0x0f {
			break
		}
		if lo > 9 {
			return ""
		}
		b.WriteByte('0' + lo)
		if hi == 0x0f {
			break
		}
		if hi > 9 {
			return ""
		}
		b.WriteByte('0' + hi)
	}
	s := b.String()
	if len(s) >= 18 && len(s) <= 22 {
		return s
	}
	return ""
}

func decodeEfImsi(raw []byte) string {
	if len(raw) < 2 {
		return ""
	}
	bodyLen := int(raw[0])
	if bodyLen < 1 || 1+bodyLen > len(raw) {
		return ""
	}
	body := raw[1 : 1+bodyLen]
	var b strings.Builder
	d1 := (body[0] >> 4) & 0x0f
	if d1 <= 9 {
		b.WriteByte('0' + d1)
	}
	for _, x := range body[1:] {
		lo := x & 0x0f
		hi := (x >> 4) & 0x0f
		if lo == 0x0f {
			break
		}
		if lo > 9 {
			return ""
		}
		b.WriteByte('0' + lo)
		if hi == 0x0f {
			break
		}
		if hi > 9 {
			return ""
		}
		b.WriteByte('0' + hi)
	}
	s := b.String()
	if len(s) >= 14 && len(s) <= 16 {
		return s
	}
	return ""
}

func uimReadTransparent(uim *qmiClient, sessionType uint8, fileSpec []byte) []byte {
	req := (&qmiMessage{ID: uimMsgReadTransparent}).
		with(0x01, []byte{sessionType, 0x00}).
		with(0x02, fileSpec).
		with(0x03, []byte{0x00, 0x00, 0x00, 0x00})
	resp, err := uim.call(req, 3*time.Second)
	if err != nil {
		return nil
	}
	val, ok := resp.tlv(0x11)
	if !ok || len(val) < 2 {
		return nil
	}
	n := int(binary.LittleEndian.Uint16(val[0:2]))
	if 2+n > len(val) {
		return nil
	}
	return val[2 : 2+n]
}

func queryQmiSimIdent(slot int) qmiSimIdent {
	qmiCacheMu.Lock()
	if e, ok := qmiIdentCache[slot]; ok {
		ttl := qmiIdentTTL
		if e.ident.ICCID == "" && e.ident.IMSI == "" && e.ident.MSISDN == "" {
			ttl = qmiIdentMissTTL
		}
		if time.Since(e.at) < ttl {
			qmiCacheMu.Unlock()
			return e.ident
		}
	}
	qmiCacheMu.Unlock()

	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	qmiCacheMu.Lock()
	if e, ok := qmiIdentCache[slot]; ok {
		ttl := qmiIdentTTL
		if e.ident.ICCID == "" && e.ident.IMSI == "" && e.ident.MSISDN == "" {
			ttl = qmiIdentMissTTL
		}
		if time.Since(e.at) < ttl {
			qmiCacheMu.Unlock()
			return e.ident
		}
	}
	qmiCacheMu.Unlock()

	var ident qmiSimIdent
	session := uint8(0x00)
	if slot == 1 {
		session = 0x02
	}
	if uim, err := openQmiClient(qmiServiceUIM, 1500*time.Millisecond); err == nil {
		// EF_ICCID 0x2FE2 under MF 0x3F00
		if raw := uimReadTransparent(uim, session, []byte{0xe2, 0x2f, 0x02, 0x00, 0x3f}); len(raw) > 0 {
			ident.ICCID = decodeBcdIccid(raw)
		}
		// EF_IMSI 0x6F07 under ADF_USIM (3F00 7FFF)
		if raw := uimReadTransparent(uim, session, []byte{0x07, 0x6f, 0x04, 0x00, 0x3f, 0xff, 0x7f}); len(raw) > 0 {
			ident.IMSI = decodeEfImsi(raw)
		}
		uim.close()
	}
	if dms, err := openQmiClient(qmiServiceDMS, 1500*time.Millisecond); err == nil {
		bindOK := true
		if err := dmsBindSlot(dms, slot); err != nil && slot == 1 {
			bindOK = false
		}
		if bindOK {
			if resp, err := dms.call(&qmiMessage{ID: dmsMsgGetMSISDN}, 2*time.Second); err == nil {
				if v, ok := resp.tlv(0x01); ok {
					s := strings.TrimSpace(strings.TrimRight(string(v), "\x00"))
					if len(s) >= 5 && len(s) <= 20 {
						valid := true
						for i, ch := range s {
							if !((ch >= '0' && ch <= '9') || (i == 0 && ch == '+')) {
								valid = false
								break
							}
						}
						if valid {
							ident.MSISDN = s
						}
					}
				}
			}
		}
		dms.close()
	}

	qmiCacheMu.Lock()
	qmiIdentCache[slot] = qmiSimIdentCacheEntry{at: time.Now(), ident: ident}
	qmiCacheMu.Unlock()
	return ident
}

// ---------- QMI NAS Live Status: 5G-A / NR-CA / LTE-CA / Signal / Cells ----------

func qmiDlBandwidthMHz(bw uint32) (float64, bool) {
	switch bw {
	case 0:
		return 1.4, true
	case 1:
		return 3, true
	case 2:
		return 5, true
	case 3:
		return 10, true
	case 4:
		return 15, true
	case 5:
		return 20, true
	case 6:
		return 5, true
	case 7:
		return 10, true
	case 8:
		return 15, true
	case 9:
		return 20, true
	case 10:
		return 25, true
	case 11:
		return 30, true
	case 12:
		return 40, true
	case 13:
		return 50, true
	case 14:
		return 60, true
	case 15:
		return 80, true
	case 16:
		return 90, true
	case 17:
		return 100, true
	case 18:
		return 200, true
	case 19:
		return 400, true
	case 20:
		return 0.2, true
	case 21:
		return 1.6, true
	case 22:
		return 5, true
	case 23:
		return 10, true
	case 24:
		return 70, true
	default:
		return 0, false
	}
}

// qmiActiveBandInfo decodes libqmi QmiNasActiveBand enum to (rat, bandNum, bandLabel).
func qmiActiveBandInfo(enumVal uint16) (rat string, band int, label string) {
	lteMap := map[uint16]int{
		120: 1, 121: 2, 122: 3, 123: 4, 124: 5, 125: 6, 126: 7, 127: 8,
		128: 9, 129: 10, 130: 11, 131: 12, 132: 13, 133: 14, 134: 17,
		135: 33, 136: 34, 137: 35, 138: 36, 139: 37, 140: 38, 141: 39, 142: 40,
		143: 18, 144: 19, 145: 20, 146: 21, 147: 24, 148: 25, 149: 41, 150: 42,
		151: 43, 152: 23, 153: 26, 154: 32, 155: 125, 156: 126, 157: 127,
		158: 28, 159: 29, 160: 30, 161: 66, 162: 250, 163: 46, 164: 27,
		165: 31, 166: 47, 167: 48, 168: 71,
	}
	if b, ok := lteMap[enumVal]; ok {
		return "LTE", b, fmt.Sprintf("B%d", b)
	}
	nrMap := map[uint16]int{
		250: 1, 251: 2, 252: 3, 253: 5, 254: 7, 255: 8, 256: 20, 257: 28,
		258: 38, 259: 41, 260: 50, 261: 51, 262: 66, 263: 70, 264: 71,
		265: 74, 266: 75, 267: 76, 268: 77, 269: 78, 270: 79, 271: 80,
		272: 81, 273: 82, 274: 83, 275: 84, 276: 85, 277: 257, 278: 258,
		279: 259, 280: 260, 281: 261, 282: 12, 283: 25, 284: 34, 285: 39,
		286: 40, 287: 65, 288: 86, 289: 48, 290: 14, 291: 13, 292: 18,
		293: 26, 294: 30, 295: 29, 296: 53, 297: 46, 298: 91, 299: 92,
		300: 93, 301: 94, 315: 100, 316: 101,
	}
	if b, ok := nrMap[enumVal]; ok {
		return "NR", b, fmt.Sprintf("n%d", b)
	}
	return "", 0, ""
}

type qmiRfBandEntry struct {
	Radio    uint8
	BandEnum uint16
	Channel  uint32
	HasBW    bool
	BWCode   uint32
}

type qmiArfcnList struct {
	HasLteRRC  bool
	LteRRC     int32
	HasNrRRC   bool
	NrRRC      int32
	NrServing  []uint32
	NrNeighbor []uint32
}

type qmiPhyChannel struct {
	HasRadio  bool
	Radio     uint8
	HasPCI    bool
	PCI       uint16
	HasBW     bool
	BWCode    uint32
	ExtraBand uint16
}

type qmiLteCaCell struct {
	Primary  bool
	Index    uint8
	PCI      uint16
	Channel  uint16
	BWCode   uint32
	BandEnum uint16
	State    uint32 // 0=Deconfigured, 1=Deactivated, 2=Activated
}

type qmiSignalSnap struct {
	NrRSRP  *int
	NrRSRQ  *int
	NrSINR  *float64
	LteRSSI *int
	LteRSRP *int
	LteRSRQ *int
	LteSINR *float64
}

type qmiCellLocSnap struct {
	HasNR   bool
	NrTAC   uint32
	NrGCI   uint64
	NrPCI   uint16
	NrARFCN uint32
	NrRSRP  float64
	NrRSRQ  float64
	NrSNR   float64

	HasLTE    bool
	LteTAC    uint16
	LteGCI    uint32
	LteEARFCN uint32
	LtePCI    uint16

	Neighbors []map[string]any
}

type qmiSysInfoSnap struct {
	HasNr5gAvail     bool
	Nr5gAvail        uint8
	HasDcnrRestrict  bool
	DcnrRestrict     uint8
	HasNrTAC         bool
	NrTAC            uint32
	HasNrCellID      bool
	NrCellID         uint32
	HasLteTAC        bool
	LteTAC           uint32
	HasLteCellID     bool
	LteCellID        uint32
	HasNrPCI         bool
	NrPCI            uint16
	HasNrARFCN       bool
	NrARFCN          uint32
}

type qmiServingSnap struct {
	Valid        bool
	Registration uint8
	PSAttach     uint8
	Radios       []uint8
	HasRoaming   bool
	Roaming      bool
	PLMN         string
	LTETAC       *uint16
	CellID       *uint32
}

type qmiLiveStatus struct {
	OK          bool
	Serving     qmiServingSnap
	SysInfo     qmiSysInfoSnap
	Signal      qmiSignalSnap
	CellLoc     qmiCellLocSnap
	Phy         qmiPhyChannel
	Arfcn       qmiArfcnList
	RfBands     []qmiRfBandEntry
	LteCaCells  []qmiLteCaCell
	Carriers    []map[string]any
	NrCACount   int
	LteCACount  int
	CASummary   string
	TotalBwMHz  float64
	NrRRCName   string
	LteRRCName  string
}

func qmiNrRrcName(v int32) string {
	switch v {
	case 0:
		return "Idle"
	case 1:
		return "Connected"
	case 2:
		return "Inactive"
	default:
		return "Unknown"
	}
}

func qmiLteRrcName(v int32) string {
	switch v {
	case 0:
		return "Null"
	case 1:
		return "Idle (any cell)"
	case 2:
		return "Idle"
	case 3:
		return "Connecting"
	case 4:
		return "Connected"
	case 5:
		return "Releasing"
	case 6:
		return "Inactive"
	case 7:
		return "Idle (not camped)"
	case 8:
		return "Suspended"
	case 9:
		return "IRAT to LTE"
	default:
		return "Unknown"
	}
}

func parseQmiServingSystem(resp *qmiMessage) qmiServingSnap {
	var s qmiServingSnap
	v, ok := resp.tlv(0x01)
	if !ok || len(v) < 5 {
		return s
	}
	n := int(v[4])
	if len(v) < 5+n {
		return s
	}
	s.Valid = true
	s.Registration = v[0]
	s.PSAttach = v[2]
	s.Radios = append([]uint8(nil), v[5:5+n]...)
	if r, ok := resp.tlv(0x10); ok && len(r) >= 1 {
		s.HasRoaming = true
		s.Roaming = (r[0] != 1) // QMI: 1 = home, 0/2+ = roaming / partner
	}
	if !s.HasRoaming {
		if rl, ok := resp.tlv(0x1c); ok && len(rl) >= 3 {
			cnt := int(rl[0])
			for i := 0; i < cnt && 1+i*2+2 <= len(rl); i++ {
				ind := rl[1+i*2+1]
				s.HasRoaming = true
				if ind != 1 {
					s.Roaming = true
				}
			}
		}
	}
	if p, ok := resp.tlv(0x12); ok && len(p) >= 5 {
		mcc := binary.LittleEndian.Uint16(p[0:2])
		mnc := binary.LittleEndian.Uint16(p[2:4])
		pcs3 := false
		if pcs, ok2 := resp.tlv(0x22); ok2 && len(pcs) >= 3 && pcs[2] != 0 {
			pcs3 = true
		}
		if mcc > 0 {
			if pcs3 || mnc >= 100 {
				s.PLMN = fmt.Sprintf("%03d%03d", mcc, mnc)
			} else {
				s.PLMN = fmt.Sprintf("%03d%02d", mcc, mnc)
			}
		}
	}
	if cid, ok := resp.tlv(0x1d); ok && len(cid) == 4 {
		u := binary.LittleEndian.Uint32(cid)
		s.CellID = &u
	}
	if tac, ok := resp.tlv(0x24); ok && len(tac) == 2 {
		u := binary.LittleEndian.Uint16(tac)
		s.LTETAC = &u
	}
	return s
}

func parseQmiSystemInfo(resp *qmiMessage) qmiSysInfoSnap {
	var s qmiSysInfoSnap
	if v, ok := resp.tlv(0x4e); ok && len(v) >= 1 {
		s.HasNr5gAvail = true
		s.Nr5gAvail = v[0]
	}
	if v, ok := resp.tlv(0x4f); ok && len(v) >= 1 {
		s.HasDcnrRestrict = true
		s.DcnrRestrict = v[0]
	}
	if v, ok := resp.tlv(0x19); ok && len(v) >= 29 {
		if v[11] != 0 {
			s.HasLteCellID = true
			s.LteCellID = binary.LittleEndian.Uint32(v[12:16])
		}
		if v[26] != 0 {
			s.HasLteTAC = true
			s.LteTAC = uint32(binary.LittleEndian.Uint16(v[27:29]))
		}
	}
	// Note: TLV 0x4B (NR5G System Info) has a different binary layout from LTE TLV 0x19;
	// NR TAC/PCI/ARFCN are read from explicit TLVs 0x50/0x54/0x60 and CellLocationInfo (0x0043).
	if v, ok := resp.tlv(0x50); ok && len(v) == 3 {
		s.HasNrTAC = true
		s.NrTAC = (uint32(v[0]) << 16) | (uint32(v[1]) << 8) | uint32(v[2])
	}
	if v, ok := resp.tlv(0x54); ok && len(v) >= 2 {
		pci := binary.LittleEndian.Uint16(v[0:2])
		if pci <= 1007 {
			s.HasNrPCI = true
			s.NrPCI = pci
		}
	}
	if v, ok := resp.tlv(0x60); ok && len(v) >= 4 {
		arfcn := binary.LittleEndian.Uint32(v[0:4])
		if arfcn > 0 {
			s.HasNrARFCN = true
			s.NrARFCN = arfcn
		}
	}
	return s
}

func assignQmiBandwidths(entries []qmiRfBandEntry, bwList [][2]uint32) {
	if len(bwList) == len(entries) {
		matchAll := true
		for i := range entries {
			if uint8(bwList[i][0]) != entries[i].Radio {
				matchAll = false
				break
			}
		}
		if matchAll {
			for i := range entries {
				entries[i].HasBW = true
				entries[i].BWCode = bwList[i][1]
			}
			return
		}
	}
	used := make([]bool, len(bwList))
	for i := range entries {
		for j, bw := range bwList {
			if !used[j] && uint8(bw[0]) == entries[i].Radio {
				used[j] = true
				entries[i].HasBW = true
				entries[i].BWCode = bw[1]
				break
			}
		}
	}
}

func parseQmiRfBandInfo(resp *qmiMessage) []qmiRfBandEntry {
	var bwList [][2]uint32
	if bwl, ok := resp.tlv(0x12); ok && len(bwl) >= 1 {
		cnt := int(bwl[0])
		for i := 0; i < cnt && 1+i*5+5 <= len(bwl); i++ {
			off := 1 + i*5
			bwList = append(bwList, [2]uint32{uint32(bwl[off]), binary.LittleEndian.Uint32(bwl[off+1 : off+5])})
		}
	}
	var entries []qmiRfBandEntry
	if ext, ok := resp.tlv(0x11); ok && len(ext) >= 1 {
		cnt := int(ext[0])
		for i := 0; i < cnt && 1+i*7+7 <= len(ext); i++ {
			off := 1 + i*7
			entries = append(entries, qmiRfBandEntry{
				Radio:    ext[off],
				BandEnum: binary.LittleEndian.Uint16(ext[off+1 : off+3]),
				Channel:  binary.LittleEndian.Uint32(ext[off+3 : off+7]),
			})
		}
		assignQmiBandwidths(entries, bwList)
		return entries
	}
	if list, ok := resp.tlv(0x01); ok && len(list) >= 1 {
		cnt := int(list[0])
		for i := 0; i < cnt && 1+i*5+5 <= len(list); i++ {
			off := 1 + i*5
			entries = append(entries, qmiRfBandEntry{
				Radio:    list[off],
				BandEnum: binary.LittleEndian.Uint16(list[off+1 : off+3]),
				Channel:  uint32(binary.LittleEndian.Uint16(list[off+3 : off+5])),
			})
		}
		assignQmiBandwidths(entries, bwList)
	}
	return entries
}

func parseQmiArfcnList(resp *qmiMessage) qmiArfcnList {
	var out qmiArfcnList
	if v, ok := resp.tlv(0x19); ok && len(v) == 4 {
		out.HasLteRRC = true
		out.LteRRC = int32(binary.LittleEndian.Uint32(v))
	}
	if v, ok := resp.tlv(0x1b); ok && len(v) == 4 {
		out.HasNrRRC = true
		out.NrRRC = int32(binary.LittleEndian.Uint32(v))
	}
	parseU32Arr := func(raw []byte) []uint32 {
		if len(raw) < 1 {
			return nil
		}
		cnt := int(raw[0])
		arr := make([]uint32, 0, cnt)
		for i := 0; i < cnt && 1+i*4+4 <= len(raw); i++ {
			off := 1 + i*4
			v := binary.LittleEndian.Uint32(raw[off : off+4])
			if v > 0 {
				arr = append(arr, v)
			}
		}
		return arr
	}
	if v, ok := resp.tlv(0x1c); ok {
		out.NrServing = parseU32Arr(v)
	}
	if v, ok := resp.tlv(0x1d); ok {
		out.NrNeighbor = parseU32Arr(v)
	}
	return out
}

func parseQmiPhyChannelInfo(resp *qmiMessage) qmiPhyChannel {
	var out qmiPhyChannel
	if r, ok := resp.tlv(0x10); ok && len(r) >= 1 {
		out.HasRadio = true
		out.Radio = r[0]
	}
	if ch, ok := resp.tlv(0x11); ok && len(ch) >= 4 {
		pciRaw := binary.LittleEndian.Uint32(ch[0:4])
		if pciRaw <= 1007 {
			out.HasPCI = true
			out.PCI = uint16(pciRaw)
		}
		if len(ch) >= 8 {
			out.HasBW = true
			out.BWCode = binary.LittleEndian.Uint32(ch[4:8])
		}
	}
	if e, ok := resp.tlv(0x13); ok && len(e) >= 2 {
		out.ExtraBand = binary.LittleEndian.Uint16(e[0:2])
	}
	return out
}

func parseQmiLteCphyCaInfo(resp *qmiMessage) []qmiLteCaCell {
	var cells []qmiLteCaCell
	if b, ok := resp.tlv(0x13); ok && len(b) >= 10 {
		cells = append(cells, qmiLteCaCell{
			Primary:  true,
			Index:    0,
			PCI:      binary.LittleEndian.Uint16(b[0:2]),
			Channel:  binary.LittleEndian.Uint16(b[2:4]),
			BWCode:   binary.LittleEndian.Uint32(b[4:8]),
			BandEnum: binary.LittleEndian.Uint16(b[8:10]),
			State:    2,
		})
	}
	if arr, ok := resp.tlv(0x15); ok && len(arr) >= 1 {
		cnt := int(arr[0])
		for i := 0; i < cnt && 1+i*15+15 <= len(arr); i++ {
			off := 1 + i*15
			cells = append(cells, qmiLteCaCell{
				Primary:  false,
				PCI:      binary.LittleEndian.Uint16(arr[off : off+2]),
				Channel:  binary.LittleEndian.Uint16(arr[off+2 : off+4]),
				BWCode:   binary.LittleEndian.Uint32(arr[off+4 : off+8]),
				BandEnum: binary.LittleEndian.Uint16(arr[off+8 : off+10]),
				State:    binary.LittleEndian.Uint32(arr[off+10 : off+14]),
				Index:    arr[off+14],
			})
		}
	} else if s, ok := resp.tlv(0x12); ok && len(s) >= 14 {
		idx := uint8(1)
		if ix, ok2 := resp.tlv(0x14); ok2 && len(ix) >= 1 {
			idx = ix[0]
		}
		cells = append(cells, qmiLteCaCell{
			Primary:  false,
			Index:    idx,
			PCI:      binary.LittleEndian.Uint16(s[0:2]),
			Channel:  binary.LittleEndian.Uint16(s[2:4]),
			BWCode:   binary.LittleEndian.Uint32(s[4:8]),
			BandEnum: binary.LittleEndian.Uint16(s[8:10]),
			State:    binary.LittleEndian.Uint32(s[10:14]),
		})
	}
	return cells
}

func parseQmiSignalInfo(resp *qmiMessage) qmiSignalSnap {
	var out qmiSignalSnap
	if lte, ok := resp.tlv(0x14); ok && len(lte) >= 6 {
		rsrp := int(int16(binary.LittleEndian.Uint16(lte[2:4])))
		// Only accept LTE RSSI/RSRQ/SINR when RSRP itself is a valid measurement (not -32768 sentinel).
		if rsrp >= -156 && rsrp <= -30 {
			out.LteRSRP = &rsrp
			rssi := int(int8(lte[0]))
			if rssi >= -127 && rssi <= -1 {
				out.LteRSSI = &rssi
			}
			rsrq := int(int8(lte[1]))
			if rsrq >= -45 && rsrq <= 0 {
				out.LteRSRQ = &rsrq
			}
			snrRaw := int(int16(binary.LittleEndian.Uint16(lte[4:6])))
			if snrRaw >= -300 && snrRaw <= 500 {
				v := float64(snrRaw) / 10.0
				out.LteSINR = &v
			}
		}
	}
	if nr, ok := resp.tlv(0x17); ok && len(nr) >= 4 {
		rsrp := int(int16(binary.LittleEndian.Uint16(nr[0:2])))
		// Guard against modem sentinel RSRP (-32768 / 0x8000) paired with zeroed SINR/RSRQ on pure LTE.
		if rsrp >= -156 && rsrp <= -30 {
			out.NrRSRP = &rsrp
			snrRaw := int(int16(binary.LittleEndian.Uint16(nr[2:4])))
			if snrRaw >= -300 && snrRaw <= 500 {
				v := float64(snrRaw) / 10.0
				out.NrSINR = &v
			}
			if ext, ok2 := resp.tlv(0x18); ok2 && len(ext) >= 2 {
				rsrq := int(int16(binary.LittleEndian.Uint16(ext[0:2])))
				if rsrq >= -50 && rsrq <= 10 {
					out.NrRSRQ = &rsrq
				}
			}
		}
	}
	return out
}

func parseQmiCellLocationInfo(resp *qmiMessage) qmiCellLocSnap {
	var out qmiCellLocSnap
	if l, ok := resp.tlv(0x13); ok && len(l) >= 19 {
		out.HasLTE = true
		out.LteTAC = binary.LittleEndian.Uint16(l[4:6])
		out.LteGCI = binary.LittleEndian.Uint32(l[6:10])
		earfcn := uint32(binary.LittleEndian.Uint16(l[10:12]))
		if ext, ok2 := resp.tlv(0x27); ok2 && len(ext) == 4 {
			earfcn = binary.LittleEndian.Uint32(ext)
		}
		out.LteEARFCN = earfcn
		out.LtePCI = binary.LittleEndian.Uint16(l[12:14])
		nCells := int(l[18])
		for i := 0; i < nCells && 19+i*10+10 <= len(l); i++ {
			off := 19 + i*10
			pci := binary.LittleEndian.Uint16(l[off : off+2])
			if pci == out.LtePCI || pci > 503 {
				continue
			}
			rsrq := float64(int16(binary.LittleEndian.Uint16(l[off+2:off+4]))) / 10.0
			rsrp := float64(int16(binary.LittleEndian.Uint16(l[off+4:off+6]))) / 10.0
			band, _ := lteEarfcnToBandFreq(int(earfcn))
			nb := map[string]any{
				"rat":    "lte",
				"pci":    int(pci),
				"arfcn":  int(earfcn),
				"earfcn": int(earfcn),
			}
			if rsrp >= -156 && rsrp <= -30 {
				nb["rsrp"] = rsrp
			}
			if rsrq >= -45 && rsrq <= 5 {
				nb["rsrq"] = rsrq
			}
			if band > 0 {
				nb["band"] = band
			}
			out.Neighbors = append(out.Neighbors, nb)
		}
	}
	if inter, ok := resp.tlv(0x14); ok && len(inter) >= 2 {
		nFreqs := int(inter[1])
		var extEarfcns []uint32
		if e, ok2 := resp.tlv(0x28); ok2 && len(e) >= 1+nFreqs*4 && int(e[0]) == nFreqs {
			for i := 0; i < nFreqs; i++ {
				extEarfcns = append(extEarfcns, binary.LittleEndian.Uint32(e[1+i*4:1+(i+1)*4]))
			}
		}
		pos := 2
		for fi := 0; fi < nFreqs && pos+6 <= len(inter); fi++ {
			earfcn := uint32(binary.LittleEndian.Uint16(inter[pos : pos+2]))
			if fi < len(extEarfcns) {
				earfcn = extEarfcns[fi]
			}
			nCells := int(inter[pos+5])
			pos += 6
			band, _ := lteEarfcnToBandFreq(int(earfcn))
			for ci := 0; ci < nCells && pos+10 <= len(inter); ci++ {
				pci := binary.LittleEndian.Uint16(inter[pos : pos+2])
				rsrq := float64(int16(binary.LittleEndian.Uint16(inter[pos+2:pos+4]))) / 10.0
				rsrp := float64(int16(binary.LittleEndian.Uint16(inter[pos+4:pos+6]))) / 10.0
				pos += 10
				if pci > 503 {
					continue
				}
				nb := map[string]any{
					"rat":    "lte",
					"pci":    int(pci),
					"arfcn":  int(earfcn),
					"earfcn": int(earfcn),
				}
				if rsrp >= -156 && rsrp <= -30 {
					nb["rsrp"] = rsrp
				}
				if rsrq >= -45 && rsrq <= 5 {
					nb["rsrq"] = rsrq
				}
				if band > 0 {
					nb["band"] = band
				}
				out.Neighbors = append(out.Neighbors, nb)
			}
		}
	}
	if a, ok := resp.tlv(0x2e); ok && len(a) == 4 {
		out.NrARFCN = binary.LittleEndian.Uint32(a)
	}
	if nr, ok := resp.tlv(0x2f); ok && len(nr) >= 22 {
		nrTAC := (uint32(nr[3]) << 16) | (uint32(nr[4]) << 8) | uint32(nr[5])
		nrGCI := binary.LittleEndian.Uint64(nr[6:14])
		nrPCI := binary.LittleEndian.Uint16(nr[14:16])
		nrRSRQ := float64(int16(binary.LittleEndian.Uint16(nr[16:18]))) / 10.0
		nrRSRP := float64(int16(binary.LittleEndian.Uint16(nr[18:20]))) / 10.0
		nrSNR := float64(int16(binary.LittleEndian.Uint16(nr[20:22]))) / 10.0
		hasValidNrSig := nrRSRP >= -156 && nrRSRP <= -30
		if nrPCI <= 1007 && (out.NrARFCN > 0 || nrGCI > 0 || hasValidNrSig) {
			out.HasNR = true
			out.NrTAC = nrTAC
			out.NrGCI = nrGCI
			out.NrPCI = nrPCI
			out.NrRSRQ = nrRSRQ
			out.NrRSRP = nrRSRP
			out.NrSNR = nrSNR
		}
	}
	return out
}

func buildEffectiveQmiCarriers(st *qmiLiveStatus) {
	rows := make([]map[string]any, 0, 4)

	var primaryNrPCI *int
	if st.CellLoc.HasNR {
		v := int(st.CellLoc.NrPCI)
		primaryNrPCI = &v
	} else if st.SysInfo.HasNrPCI {
		v := int(st.SysInfo.NrPCI)
		primaryNrPCI = &v
	} else if st.Phy.HasPCI && (!st.Phy.HasRadio || st.Phy.Radio == nasRadio5GNR) {
		v := int(st.Phy.PCI)
		primaryNrPCI = &v
	}
	var primaryLtePCI *int
	if st.CellLoc.HasLTE {
		v := int(st.CellLoc.LtePCI)
		primaryLtePCI = &v
	} else if st.Phy.HasPCI && st.Phy.HasRadio && st.Phy.Radio == nasRadioLTE {
		v := int(st.Phy.PCI)
		primaryLtePCI = &v
	}
	var phyBwMHz *float64
	if st.Phy.HasBW {
		if mhz, ok := qmiDlBandwidthMHz(st.Phy.BWCode); ok {
			phyBwMHz = &mhz
		}
	}

	// 1. Active RF bands (0x0031)
	seenFirstNR := false
	seenFirstLTE := false
	for _, b := range st.RfBands {
		rat, bandNum, bandLabel := qmiActiveBandInfo(b.BandEnum)
		if rat == "" {
			switch b.Radio {
			case nasRadio5GNR:
				rat = "NR"
			case nasRadioLTE:
				rat = "LTE"
			default:
				continue
			}
		}
		var freqMHz float64
		if rat == "NR" && b.Channel > 0 {
			b2, f2 := nrArfcnToBandFreq(int(b.Channel))
			if bandNum == 0 && b2 > 0 {
				bandNum = b2
				bandLabel = fmt.Sprintf("n%d", b2)
			}
			freqMHz = f2
		} else if rat == "LTE" && b.Channel > 0 {
			b2, f2 := lteEarfcnToBandFreq(int(b.Channel))
			if bandNum == 0 && b2 > 0 {
				bandNum = b2
				bandLabel = fmt.Sprintf("B%d", b2)
			}
			freqMHz = f2
		}
		c := map[string]any{
			"rat":   rat,
			"band":  bandNum,
			"state": "active",
		}
		if bandLabel != "" {
			c["band_name"] = bandLabel
		}
		if b.Channel > 0 {
			c["arfcn"] = int(b.Channel)
		}
		if freqMHz > 0 {
			c["freq_mhz"] = freqMHz
		}
		isFirstForRat := false
		if rat == "NR" && !seenFirstNR {
			seenFirstNR = true
			isFirstForRat = true
		} else if rat == "LTE" && !seenFirstLTE {
			seenFirstLTE = true
			isFirstForRat = true
		}
		if b.HasBW {
			if mhz, ok := qmiDlBandwidthMHz(b.BWCode); ok {
				c["bw_mhz"] = mhz
			}
		} else if isFirstForRat && phyBwMHz != nil && (!st.Phy.HasRadio || (st.Phy.Radio == nasRadio5GNR && rat == "NR") || (st.Phy.Radio == nasRadioLTE && rat == "LTE")) {
			c["bw_mhz"] = *phyBwMHz
		}
		if isFirstForRat {
			if rat == "NR" && primaryNrPCI != nil {
				c["pci"] = *primaryNrPCI
			} else if rat == "LTE" && primaryLtePCI != nil {
				c["pci"] = *primaryLtePCI
			}
		}
		rows = append(rows, c)
	}

	// Determine serving radio activity symmetrically for LTE and NR so DSDS stale
	// 0x00AC (LTE CA) or 0x00D2 (NR ARFCN) info never leaks across slots.
	servingHasLTE := false
	servingHasNR := false
	if st.Serving.Valid {
		for _, r := range st.Serving.Radios {
			if r == nasRadioLTE {
				servingHasLTE = true
			} else if r == nasRadio5GNR {
				servingHasNR = true
			}
		}
	}

	// 2. LTE Cphy CA Info (0x00AC): only merge when LTE is actually active (prevents stale 0x00AC PCell
	// from turning pure 5G SA into false 5G NSA).
	lteServingActive := seenFirstLTE || servingHasLTE
	if !lteServingActive && st.Arfcn.HasLteRRC && (st.Arfcn.LteRRC == 4 || st.Arfcn.LteRRC == 3) {
		lteServingActive = true
	}
	if !lteServingActive && !seenFirstNR && !servingHasNR && len(st.Arfcn.NrServing) == 0 {
		lteServingActive = true
	}
	if lteServingActive {
		for _, cell := range st.LteCaCells {
			if !cell.Primary && cell.State != 2 {
				continue
			}
			_, bandNum, bandLabel := qmiActiveBandInfo(cell.BandEnum)
			ch := int(cell.Channel)
			// Recover 32-bit EARFCN for bands > 65535 (e.g. B66/B71)
			if bandNum > 0 {
				b0, _ := lteEarfcnToBandFreq(ch)
				if b0 != bandNum {
					if b1, _ := lteEarfcnToBandFreq(ch + 0x10000); b1 == bandNum {
						ch += 0x10000
					}
				}
			}
			_, freqMHz := lteEarfcnToBandFreq(ch)
			var bwAny any
			// Per QMI NAS 0x00AC IDL: 0..5 = 1.4..20 MHz, 6 = INVALID (do NOT map 6 -> NR 5 MHz).
			if cell.BWCode <= 5 {
				if mhz, ok := qmiDlBandwidthMHz(cell.BWCode); ok {
					bwAny = mhz
				}
			}
			var existing map[string]any
			for _, r := range rows {
				if r["rat"] == "LTE" && jsonInt(r["arfcn"], -1) == ch {
					existing = r
					break
				}
			}
			if existing != nil {
				if existing["pci"] == nil {
					existing["pci"] = int(cell.PCI)
				}
				if existing["bw_mhz"] == nil && bwAny != nil {
					existing["bw_mhz"] = bwAny
				}
				if jsonInt(existing["band"], 0) == 0 && bandNum > 0 {
					existing["band"] = bandNum
					existing["band_name"] = bandLabel
				}
			} else {
				c := map[string]any{
					"rat":   "LTE",
					"band":  bandNum,
					"arfcn": ch,
					"pci":   int(cell.PCI),
					"state": "Activated",
				}
				if bandLabel != "" {
					c["band_name"] = bandLabel
				}
				if bwAny != nil {
					c["bw_mhz"] = bwAny
				}
				if freqMHz > 0 {
					c["freq_mhz"] = freqMHz
				}
				rows = append(rows, c)
			}
		}
	}

	// 3. NR Serving ARFCN List (0x00D2 TLV 0x1C): gate with nrServingActive so a pure LTE
	// SIM (especially DSDS secondary SIM on LTE B3) never inherits stale NR carriers.
	// Note: genuine 5G NSA is preserved because an active NR SCG sets either seenFirstNR,
	// servingHasNR, Signal.NrRSRP != nil, CellLoc.HasNR, or active NR RRC (Connected/Inactive).
	nrServingActive := seenFirstNR || servingHasNR || st.CellLoc.HasNR ||
		st.Signal.NrRSRP != nil ||
		(st.Arfcn.HasNrRRC && (st.Arfcn.NrRRC == 2 || st.Arfcn.NrRRC == 3)) ||
		(st.Phy.HasRadio && st.Phy.Radio == nasRadio5GNR)
	if !nrServingActive && !lteServingActive && len(st.Arfcn.NrServing) > 0 {
		nrServingActive = true
	}
	if nrServingActive {
		for _, arfcn := range st.Arfcn.NrServing {
			ch := int(arfcn)
			bandNum, freqMHz := nrArfcnToBandFreq(ch)
			var existing map[string]any
			for _, r := range rows {
				if r["rat"] == "NR" && jsonInt(r["arfcn"], -1) == ch {
					existing = r
					break
				}
			}
			if existing != nil {
				if existing["freq_mhz"] == nil && freqMHz > 0 {
					existing["freq_mhz"] = freqMHz
				}
				if jsonInt(existing["band"], 0) == 0 && bandNum > 0 {
					existing["band"] = bandNum
					existing["band_name"] = fmt.Sprintf("n%d", bandNum)
				}
				continue
			}
			c := map[string]any{
				"rat":   "NR",
				"band":  bandNum,
				"arfcn": ch,
				"state": "active",
			}
			if bandNum > 0 {
				c["band_name"] = fmt.Sprintf("n%d", bandNum)
			}
			if freqMHz > 0 {
				c["freq_mhz"] = freqMHz
			}
			if !seenFirstNR && len(rows) == 0 {
				if primaryNrPCI != nil {
					c["pci"] = *primaryNrPCI
				}
				if phyBwMHz != nil {
					c["bw_mhz"] = *phyBwMHz
				}
			}
			rows = append(rows, c)
		}
	}

	// 4. Fallback single NR carrier from 0x0043/0x004D/0x0148 when 0x0031/0x00D2 returned nothing
	if len(rows) == 0 && nrServingActive && (st.CellLoc.HasNR || st.SysInfo.HasNrARFCN || (st.Phy.HasRadio && st.Phy.Radio == nasRadio5GNR)) {
		ch := int(st.CellLoc.NrARFCN)
		if ch == 0 && st.SysInfo.HasNrARFCN {
			ch = int(st.SysInfo.NrARFCN)
		}
		bandNum, freqMHz := nrArfcnToBandFreq(ch)
		if bandNum == 0 && st.Phy.ExtraBand > 0 {
			_, b2, _ := qmiActiveBandInfo(st.Phy.ExtraBand)
			bandNum = b2
		}
		c := map[string]any{"rat": "NR", "band": bandNum, "state": "active"}
		if bandNum > 0 {
			c["band_name"] = fmt.Sprintf("n%d", bandNum)
		}
		if ch > 0 {
			c["arfcn"] = ch
		}
		if freqMHz > 0 {
			c["freq_mhz"] = freqMHz
		}
		if primaryNrPCI != nil {
			c["pci"] = *primaryNrPCI
		}
		if phyBwMHz != nil {
			c["bw_mhz"] = *phyBwMHz
		}
		rows = append(rows, c)
	}

	// Assign PCC / SCC1 / SCC2 roles and compute per-RAT CA counts & bandwidth totals separately
	nrIdx, lteIdx := 0, 0
	var nrTotalBw, lteTotalBw, totalBw float64
	for _, r := range rows {
		bw, hasBw := r["bw_mhz"].(float64)
		if r["rat"] == "NR" {
			if nrIdx == 0 {
				r["role"] = "PCC"
			} else {
				r["role"] = fmt.Sprintf("SCC%d", nrIdx)
			}
			nrIdx++
			if hasBw && bw > 0 {
				nrTotalBw += bw
			}
		} else if r["rat"] == "LTE" {
			if lteIdx == 0 {
				r["role"] = "PCC"
			} else {
				r["role"] = fmt.Sprintf("SCC%d", lteIdx)
			}
			lteIdx++
			if hasBw && bw > 0 {
				lteTotalBw += bw
			}
		}
		if hasBw && bw > 0 {
			totalBw += bw
		}
	}

	st.Carriers = rows
	st.NrCACount = nrIdx
	if nrServingActive && len(st.Arfcn.NrServing) > st.NrCACount {
		st.NrCACount = len(st.Arfcn.NrServing)
	}
	st.LteCACount = lteIdx
	if st.NrCACount > 0 && st.LteCACount == 0 {
		st.TotalBwMHz = nrTotalBw
	} else if st.LteCACount > 0 && st.NrCACount == 0 {
		st.TotalBwMHz = lteTotalBw
	} else {
		st.TotalBwMHz = totalBw
	}

	if st.NrCACount >= 2 && st.LteCACount == 0 {
		if nrTotalBw > 0 {
			st.CASummary = fmt.Sprintf("%dCC NR-CA · %.0f MHz", st.NrCACount, nrTotalBw)
		} else {
			st.CASummary = fmt.Sprintf("%dCC NR-CA", st.NrCACount)
		}
	} else if st.NrCACount >= 1 && st.LteCACount >= 1 {
		// 5G NSA (EN-DC): show accurate EN-DC carrier mix without calling it 5G-A or adding LTE BW into NR-CA
		if totalBw > 0 {
			st.CASummary = fmt.Sprintf("EN-DC (%dNR+%dLTE) · %.0f MHz", st.NrCACount, st.LteCACount, totalBw)
		} else {
			st.CASummary = fmt.Sprintf("EN-DC (%dNR+%dLTE)", st.NrCACount, st.LteCACount)
		}
	} else if st.LteCACount >= 2 {
		if lteTotalBw > 0 {
			st.CASummary = fmt.Sprintf("%dCC LTE-CA · %.0f MHz", st.LteCACount, lteTotalBw)
		} else {
			st.CASummary = fmt.Sprintf("%dCC LTE-CA", st.LteCACount)
		}
	}
}

func queryQmiLiveStatus(slot int, force bool) *qmiLiveStatus {
	if !force {
		qmiCacheMu.Lock()
		if e, ok := qmiLiveCache[slot]; ok && e.snap != nil && time.Since(e.at) < qmiLiveTTL {
			qmiCacheMu.Unlock()
			return e.snap
		}
		qmiCacheMu.Unlock()
	}

	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	if !force {
		qmiCacheMu.Lock()
		if e, ok := qmiLiveCache[slot]; ok && e.snap != nil && time.Since(e.at) < qmiLiveTTL {
			qmiCacheMu.Unlock()
			return e.snap
		}
		qmiCacheMu.Unlock()
	}

	nas, err := openNasForSlot(slot)
	if err != nil {
		return nil
	}
	defer nas.close()

	st := &qmiLiveStatus{OK: true}
	if resp, err := nas.call(&qmiMessage{ID: nasMsgGetServingSystem}, 2*time.Second); err == nil {
		st.Serving = parseQmiServingSystem(resp)
	}
	if resp, err := nas.call(&qmiMessage{ID: nasMsgGetSystemInfo}, 2*time.Second); err == nil {
		st.SysInfo = parseQmiSystemInfo(resp)
	}
	if resp, err := nas.call(&qmiMessage{ID: nasMsgGetRfBandInfo}, 2*time.Second); err == nil {
		st.RfBands = parseQmiRfBandInfo(resp)
	}
	if resp, err := nas.call(&qmiMessage{ID: nasMsgGetArfcnList}, 2*time.Second); err == nil {
		st.Arfcn = parseQmiArfcnList(resp)
		if st.Arfcn.HasNrRRC {
			st.NrRRCName = qmiNrRrcName(st.Arfcn.NrRRC)
		}
		if st.Arfcn.HasLteRRC {
			st.LteRRCName = qmiLteRrcName(st.Arfcn.LteRRC)
		}
	}
	if resp, err := nas.call(&qmiMessage{ID: nasMsgGetPhyChannelInfo}, 2*time.Second); err == nil {
		st.Phy = parseQmiPhyChannelInfo(resp)
	}
	if resp, err := nas.call(&qmiMessage{ID: nasMsgGetLteCphyCaInfo}, 2*time.Second); err == nil {
		st.LteCaCells = parseQmiLteCphyCaInfo(resp)
	}
	if resp, err := nas.call(&qmiMessage{ID: nasMsgGetSignalInfo}, 2*time.Second); err == nil {
		st.Signal = parseQmiSignalInfo(resp)
	}
	if resp, err := nas.call(&qmiMessage{ID: nasMsgGetCellLocation}, 2*time.Second); err == nil {
		st.CellLoc = parseQmiCellLocationInfo(resp)
	}

	buildEffectiveQmiCarriers(st)
	qmiCacheMu.Lock()
	qmiLiveCache[slot] = qmiLiveCacheEntry{at: time.Now(), snap: st}
	qmiCacheMu.Unlock()
	return st
}

