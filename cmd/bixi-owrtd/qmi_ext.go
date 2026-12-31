package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf16"
)

const (
	qmiServiceWMS = 0x05

	dmsMsgSetOperatingMode = 0x002e
	dmsOpModeOnline        = uint8(0x00)
	dmsOpModeLowPower      = uint8(0x01)

	uimMsgSetPinProtection = 0x0025
	uimMsgVerifyPin        = 0x0026
	uimMsgUnblockPin       = 0x0027
	uimMsgChangePin        = 0x0028
	uimMsgGetCardStatus    = 0x002f
	uimMsgPowerDown        = 0x0030
	uimMsgPowerUp          = 0x0031

	wmsMsgRawSend          = 0x0020
	wmsMsgBindSubscription = 0x004b
	wmsFormatGWPP          = uint8(0x06)
)

var wmsConcatRef uint32

// ---------- QMI DMS: Modem Soft Reset (LPM -> Online, Wi-Fi hotspot untouched) ----------

func qmiModemSoftReset() error {
	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	dms, err := openQmiClient(qmiServiceDMS, 2*time.Second)
	if err != nil {
		return fmt.Errorf("连接 QMI DMS 失败: %w", err)
	}
	defer dms.close()

	if _, err := dms.call((&qmiMessage{ID: dmsMsgSetOperatingMode}).with(0x01, []byte{dmsOpModeLowPower}), 5*time.Second); err != nil {
		return fmt.Errorf("切入低功耗模式失败: %w", err)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := dms.call((&qmiMessage{ID: dmsMsgSetOperatingMode}).with(0x01, []byte{dmsOpModeOnline}), 8*time.Second); err != nil {
		return fmt.Errorf("恢复基带在线失败: %w", err)
	}
	return nil
}

// ---------- QMI UIM: Card Status, PIN/PUK Management & Per-Slot Power ----------

type qmiUimSlotStatus struct {
	Present     bool
	Powered     bool
	State       string // ABSENT, READY, SIM PIN, SIM PUK, PERM_BLOCKED, DETECTED, POWER_DOWN, ERROR
	PinEnabled  *bool
	PinRetries  int
	PukRetries  int
	SessionType uint8
	HasSession  bool
}

var (
	qmiUimCache   [2]qmiUimSlotStatus
	qmiUimCacheAt time.Time
	qmiUimCacheOK bool
)

func invalidateQmiUimStatusCache() {
	qmiCacheMu.Lock()
	qmiUimCacheOK = false
	qmiCacheMu.Unlock()
}

func parseQmiUimCardStatus(resp *qmiMessage) [2]qmiUimSlotStatus {
	var out [2]qmiUimSlotStatus
	out[0].State = "ABSENT"
	out[1].State = "ABSENT"
	out[0].PinRetries = -1
	out[0].PukRetries = -1
	out[1].PinRetries = -1
	out[1].PukRetries = -1

	if resp == nil {
		return out
	}
	raw, ok := resp.tlv(0x10)
	if !ok || len(raw) < 9 {
		return out
	}
	// QMI_UIM_GET_CARD_STATUS TLV 0x10:
	//   index_gw_pri = [card_index (lo byte), app_index (hi byte)]
	//   index_gw_sec = [card_index (lo byte), app_index (hi byte)]
	gwPri := binary.LittleEndian.Uint16(raw[0:2])
	gwSec := binary.LittleEndian.Uint16(raw[4:6])
	cardCount := int(raw[8])
	pos := 9

	for ci := 0; ci < cardCount && pos+6 <= len(raw); ci++ {
		cardState := raw[pos]
		// pos+1 upin_state, pos+2 upin_retries, pos+3 upuk_retries, pos+4 error_code
		errCode := raw[pos+4]
		appCount := int(raw[pos+5])
		pos += 6

		var slotSt qmiUimSlotStatus
		slotSt.PinRetries = -1
		slotSt.PukRetries = -1
		if cardState == 1 {
			slotSt.Present = true
			slotSt.Powered = true
			slotSt.State = "DETECTED"
		} else if cardState == 2 {
			// Power down shows up as error_code=1 (power down) on Qualcomm UIM
			slotSt.Present = (errCode == 1)
			slotSt.Powered = false
			if errCode == 1 {
				slotSt.State = "POWER_DOWN"
			} else {
				slotSt.State = "ERROR"
			}
		} else {
			slotSt.State = "ABSENT"
		}

		// Pick preferred GW app & session type for this card across both gwPri and gwSec
		// (e.g. single-SIM in slot 2 may be provisioned as Primary GW).
		targetApp := -1
		if gwPri != 0xffff && int(gwPri&0xff) == ci {
			targetApp = int(gwPri >> 8)
			slotSt.SessionType = 0x00 // Primary GW
			slotSt.HasSession = true
		} else if gwSec != 0xffff && int(gwSec&0xff) == ci {
			targetApp = int(gwSec >> 8)
			slotSt.SessionType = 0x02 // Secondary GW
			slotSt.HasSession = true
		}

		for ai := 0; ai < appCount && pos+7 <= len(raw); ai++ {
			appType := raw[pos]
			appState := raw[pos+1]
			aidLen := int(raw[pos+6])
			pos += 7
			if pos+aidLen+7 > len(raw) {
				pos = len(raw)
				break
			}
			pos += aidLen
			// pos+0 univ_pin, pos+1 pin1_state, pos+2 pin1_retries, pos+3 puk1_retries, pos+4..6 pin2
			pin1State := raw[pos+1]
			pin1Retries := int(raw[pos+2])
			puk1Retries := int(raw[pos+3])
			pos += 7

			isMatch := (targetApp >= 0 && ai == targetApp) || (targetApp < 0 && (appType == 2 || appType == 1))
			if !isMatch {
				continue
			}
			slotSt.PinRetries = pin1Retries
			slotSt.PukRetries = puk1Retries
			switch pin1State {
			case 1, 2, 4, 5:
				t := true
				slotSt.PinEnabled = &t
			case 3:
				f := false
				slotSt.PinEnabled = &f
			}
			switch appState {
			case 7:
				slotSt.State = "READY"
			case 2:
				slotSt.State = "SIM PIN"
			case 3:
				slotSt.State = "SIM PUK"
			case 5:
				slotSt.State = "PERM_BLOCKED"
			case 1:
				slotSt.State = "DETECTED"
			}
			if pin1State == 4 {
				slotSt.State = "SIM PUK"
			} else if pin1State == 5 {
				slotSt.State = "PERM_BLOCKED"
			} else if pin1State == 1 && slotSt.State != "SIM PUK" {
				slotSt.State = "SIM PIN"
			}
			if targetApp < 0 && (appType == 2 || appType == 1) {
				targetApp = ai
			}
		}
		if ci < 2 {
			out[ci] = slotSt
		}
	}
	return out
}

func queryQmiUimCardStatus() ([2]qmiUimSlotStatus, error) {
	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	uim, err := openQmiClient(qmiServiceUIM, 2*time.Second)
	if err != nil {
		return [2]qmiUimSlotStatus{}, err
	}
	defer uim.close()

	resp, err := uim.call(&qmiMessage{ID: uimMsgGetCardStatus}, 3*time.Second)
	if err != nil {
		return [2]qmiUimSlotStatus{}, err
	}
	st := parseQmiUimCardStatus(resp)
	qmiCacheMu.Lock()
	qmiUimCache = st
	qmiUimCacheAt = time.Now()
	qmiUimCacheOK = true
	qmiCacheMu.Unlock()
	return st, nil
}

func queryQmiUimCardStatusCached(ttl time.Duration) ([2]qmiUimSlotStatus, bool) {
	qmiCacheMu.Lock()
	if qmiUimCacheOK && time.Since(qmiUimCacheAt) < ttl {
		st := qmiUimCache
		qmiCacheMu.Unlock()
		return st, true
	}
	qmiCacheMu.Unlock()
	st, err := queryQmiUimCardStatus()
	if err != nil {
		return [2]qmiUimSlotStatus{}, false
	}
	return st, true
}

func uimSessionForSlot(slot int) uint8 {
	if slot == 1 {
		return 0x02 // Secondary GW
	}
	return 0x00 // Primary GW
}

func resolveUimSessionLocked(uim *qmiClient, slot int) uint8 {
	if slot >= 0 && slot < 2 {
		if resp, err := uim.call(&qmiMessage{ID: uimMsgGetCardStatus}, 2*time.Second); err == nil {
			st := parseQmiUimCardStatus(resp)
			qmiCacheMu.Lock()
			qmiUimCache = st
			qmiUimCacheAt = time.Now()
			qmiUimCacheOK = true
			qmiCacheMu.Unlock()
			if st[slot].HasSession {
				return st[slot].SessionType
			}
		}
	}
	return uimSessionForSlot(slot)
}

func parseUimPinRetriesError(resp *qmiMessage, err error) error {
	if resp != nil {
		if v, ok := resp.tlv(0x10); ok && len(v) >= 2 {
			return fmt.Errorf("SIM PIN/PUK 校验失败（剩余 PIN 次数 %d，PUK 次数 %d）", v[0], v[1])
		}
	}
	var qe *qmiError
	if errors.As(err, &qe) {
		switch qe.Code {
		case 0x000c:
			return fmt.Errorf("PIN 码错误")
		case 0x0023:
			return fmt.Errorf("PIN 已被锁定，需要 PUK 解锁")
		case 0x0024:
			return fmt.Errorf("PIN 已被永久锁死")
		}
	}
	return err
}

func qmiUimVerifyPin(slot int, pin string) error {
	if len(pin) < 4 || len(pin) > 8 {
		return fmt.Errorf("PIN 长度须为 4-8 位")
	}
	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	uim, err := openQmiClient(qmiServiceUIM, 2*time.Second)
	if err != nil {
		return err
	}
	defer uim.close()

	sess := resolveUimSessionLocked(uim, slot)
	body := make([]byte, 2+len(pin))
	body[0] = 0x01 // PIN1
	body[1] = uint8(len(pin))
	copy(body[2:], pin)
	req := (&qmiMessage{ID: uimMsgVerifyPin}).
		with(0x01, []byte{sess, 0x00}).
		with(0x02, body)
	resp, err := uim.call(req, 5*time.Second)
	invalidateQmiUimStatusCache()
	if err != nil {
		return parseUimPinRetriesError(resp, err)
	}
	return nil
}

func qmiUimSetPinProtection(slot int, enable bool, pin string) error {
	if len(pin) < 4 || len(pin) > 8 {
		return fmt.Errorf("PIN 长度须为 4-8 位")
	}
	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	uim, err := openQmiClient(qmiServiceUIM, 2*time.Second)
	if err != nil {
		return err
	}
	defer uim.close()

	sess := resolveUimSessionLocked(uim, slot)
	op := uint8(0x00)
	if enable {
		op = 0x01
	}
	body := make([]byte, 3+len(pin))
	body[0] = 0x01 // PIN1
	body[1] = op
	body[2] = uint8(len(pin))
	copy(body[3:], pin)
	req := (&qmiMessage{ID: uimMsgSetPinProtection}).
		with(0x01, []byte{sess, 0x00}).
		with(0x02, body)
	resp, err := uim.call(req, 5*time.Second)
	invalidateQmiUimStatusCache()
	if err != nil && !isQmiNoEffect(err) {
		return parseUimPinRetriesError(resp, err)
	}
	return nil
}

func qmiUimChangePin(slot int, oldPin, newPin string) error {
	if len(oldPin) < 4 || len(oldPin) > 8 || len(newPin) < 4 || len(newPin) > 8 {
		return fmt.Errorf("PIN 长度须为 4-8 位")
	}
	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	uim, err := openQmiClient(qmiServiceUIM, 2*time.Second)
	if err != nil {
		return err
	}
	defer uim.close()

	sess := resolveUimSessionLocked(uim, slot)
	body := make([]byte, 3+len(oldPin)+len(newPin))
	body[0] = 0x01 // PIN1
	body[1] = uint8(len(oldPin))
	copy(body[2:], oldPin)
	off := 2 + len(oldPin)
	body[off] = uint8(len(newPin))
	copy(body[off+1:], newPin)
	req := (&qmiMessage{ID: uimMsgChangePin}).
		with(0x01, []byte{sess, 0x00}).
		with(0x02, body)
	resp, err := uim.call(req, 5*time.Second)
	invalidateQmiUimStatusCache()
	if err != nil {
		return parseUimPinRetriesError(resp, err)
	}
	return nil
}

func qmiUimUnblockPin(slot int, puk, newPin string) error {
	if len(puk) < 4 || len(puk) > 16 || len(newPin) < 4 || len(newPin) > 8 {
		return fmt.Errorf("PUK 或新 PIN 长度不合法")
	}
	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	uim, err := openQmiClient(qmiServiceUIM, 2*time.Second)
	if err != nil {
		return err
	}
	defer uim.close()

	sess := resolveUimSessionLocked(uim, slot)
	body := make([]byte, 3+len(puk)+len(newPin))
	body[0] = 0x01 // PIN1
	body[1] = uint8(len(puk))
	copy(body[2:], puk)
	off := 2 + len(puk)
	body[off] = uint8(len(newPin))
	copy(body[off+1:], newPin)
	req := (&qmiMessage{ID: uimMsgUnblockPin}).
		with(0x01, []byte{sess, 0x00}).
		with(0x02, body)
	resp, err := uim.call(req, 5*time.Second)
	invalidateQmiUimStatusCache()
	if err != nil {
		return parseUimPinRetriesError(resp, err)
	}
	return nil
}

func qmiUimSetSlotPower(slot int, up bool) error {
	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	uim, err := openQmiClient(qmiServiceUIM, 2*time.Second)
	if err != nil {
		return err
	}
	defer uim.close()

	msgID := uint16(uimMsgPowerDown)
	if up {
		msgID = uimMsgPowerUp
	}
	physSlot := uint8(slot + 1) // 1 = SIM1, 2 = SIM2
	_, err = uim.call((&qmiMessage{ID: msgID}).with(0x01, []byte{physSlot}), 5*time.Second)
	invalidateQmiUimStatusCache()
	if err != nil && isQmiNoEffect(err) {
		return nil
	}
	return err
}

// ---------- QMI WMS (0x05): Native Dual-SIM 3GPP SMS-SUBMIT PDU Send ----------

func encodeSemiOctetDigits(digits string) ([]byte, error) {
	if len(digits) == 0 {
		return nil, errors.New("收件人号码为空")
	}
	out := make([]byte, (len(digits)+1)/2)
	for i := 0; i < len(digits); i += 2 {
		d1 := digits[i]
		if d1 < '0' || d1 > '9' {
			return nil, fmt.Errorf("号码含非法字符: %q", digits)
		}
		lo := d1 - '0'
		hi := byte(0x0f)
		if i+1 < len(digits) {
			d2 := digits[i+1]
			if d2 < '0' || d2 > '9' {
				return nil, fmt.Errorf("号码含非法字符: %q", digits)
			}
			hi = d2 - '0'
		}
		out[i/2] = (hi << 4) | lo
	}
	return out, nil
}

func encodeGsm7Bit(s string) ([]byte, int, bool) {
	// Fast strict GSM-7 basic table for standard ASCII subset; anything outside falls back to UCS-2.
	septets := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return nil, 0, false
		}
		switch c {
		case '@':
			septets = append(septets, 0x00)
		case '$':
			septets = append(septets, 0x02)
		case '_':
			septets = append(septets, 0x11)
		case '\n', '\r':
			septets = append(septets, c)
		default:
			if c >= 0x20 && c <= 0x5a || (c >= 0x61 && c <= 0x7a) {
				septets = append(septets, c)
			} else {
				return nil, 0, false
			}
		}
	}
	outLen := (len(septets)*7 + 7) / 8
	out := make([]byte, outLen)
	for i, v := range septets {
		bitPos := i * 7
		byteIdx := bitPos / 8
		bitOff := uint(bitPos % 8)
		out[byteIdx] |= (v & 0x7f) << bitOff
		if bitOff > 1 && byteIdx+1 < outLen {
			out[byteIdx+1] |= (v & 0x7f) >> (8 - bitOff)
		}
	}
	// 3GPP TS 23.038 §6.1.2.1: when septets%8 == 7, pad the 7 spare MSBs of the
	// last octet with CR (0x0D) so receivers do not decode a spurious trailing '@'.
	if len(septets) > 0 && len(septets)%8 == 7 {
		out[outLen-1] |= 0x0d << 1
	}
	return out, len(septets), true
}

// buildSmsSubmitPDUs builds one or more 3GPP TS 23.040 SMS-SUBMIT PDUs prefixed with 0x00 (default SMSC).
func buildSmsSubmitPDUs(dest, text string, ref byte) ([][]byte, error) {
	dest = strings.TrimSpace(dest)
	tonNpi := byte(0x81) // Unknown/national ISDN
	digits := dest
	if strings.HasPrefix(dest, "+") {
		tonNpi = 0x91 // International ISDN
		digits = dest[1:]
	}
	daBCD, err := encodeSemiOctetDigits(digits)
	if err != nil {
		return nil, err
	}
	if len(digits) > 20 {
		return nil, errors.New("收件人号码过长")
	}

	makePDU := func(udhi bool, dcs byte, udl byte, ud []byte) []byte {
		fo := byte(0x11) // MTI=SUBMIT(1), VPF=Relative(2<<3)
		if udhi {
			fo |= 0x40
		}
		pdu := make([]byte, 0, 1+2+2+len(daBCD)+4+len(ud))
		pdu = append(pdu, 0x00)              // SMSC len = 0 (use SIM default SMSC)
		pdu = append(pdu, fo, 0x00)          // First-Octet, TP-MR
		pdu = append(pdu, byte(len(digits))) // TP-DA digit count
		pdu = append(pdu, tonNpi)
		pdu = append(pdu, daBCD...)
		pdu = append(pdu, 0x00, dcs, 0xa7) // TP-PID, TP-DCS, TP-VP (24h)
		pdu = append(pdu, udl)
		pdu = append(pdu, ud...)
		return pdu
	}

	// Single-part GSM-7 for pure short ASCII messages
	if packed, septets, ok := encodeGsm7Bit(text); ok && septets <= 160 {
		return [][]byte{makePDU(false, 0x00, byte(septets), packed)}, nil
	}

	// UCS-2 (UTF-16BE) for Chinese/Unicode or long messages with 8-bit CSMS UDH concatenation
	u16 := utf16.Encode([]rune(text))
	if len(u16) <= 70 {
		ud := make([]byte, len(u16)*2)
		for i, w := range u16 {
			binary.BigEndian.PutUint16(ud[i*2:i*2+2], w)
		}
		return [][]byte{makePDU(false, 0x08, byte(len(ud)), ud)}, nil
	}

	const maxChunkUnits = 67 // 67*2 = 134 bytes + 6 bytes UDH = 140 bytes
	total := (len(u16) + maxChunkUnits - 1) / maxChunkUnits
	if total > 10 {
		return nil, errors.New("短信内容超过最大分段限制（10 段）")
	}
	var pdus [][]byte
	for i := 0; i < total; i++ {
		start := i * maxChunkUnits
		end := start + maxChunkUnits
		if end > len(u16) {
			end = len(u16)
		}
		chunk := u16[start:end]
		ud := make([]byte, 6+len(chunk)*2)
		ud[0] = 0x05 // UDH length
		ud[1] = 0x00 // IEI: 8-bit concatenated SMS
		ud[2] = 0x03 // IEDL
		ud[3] = ref
		ud[4] = byte(total)
		ud[5] = byte(i + 1)
		for j, w := range chunk {
			binary.BigEndian.PutUint16(ud[6+j*2:8+j*2], w)
		}
		pdus = append(pdus, makePDU(true, 0x08, byte(len(ud)), ud))
	}
	return pdus, nil
}

func sendSmsViaQmiWms(slot int, dest, text string) error {
	ref := byte(atomic.AddUint32(&wmsConcatRef, 1) & 0xff)
	pdus, err := buildSmsSubmitPDUs(dest, text, ref)
	if err != nil {
		return err
	}

	qmiOpMu.Lock()
	defer qmiOpMu.Unlock()

	wms, err := openQmiClient(qmiServiceWMS, 2*time.Second)
	if err != nil {
		return fmt.Errorf("连接 QMI WMS 失败: %w", err)
	}
	defer wms.close()

	var sub [4]byte
	if slot == 1 {
		binary.LittleEndian.PutUint32(sub[:], 1)
	}
	if _, err := wms.call((&qmiMessage{ID: wmsMsgBindSubscription}).with(0x01, sub[:]), 3*time.Second); err != nil && slot == 1 {
		return fmt.Errorf("绑定 SIM2 WMS 失败: %w", err)
	}

	for idx, pdu := range pdus {
		val := make([]byte, 3+len(pdu))
		val[0] = wmsFormatGWPP
		binary.LittleEndian.PutUint16(val[1:3], uint16(len(pdu)))
		copy(val[3:], pdu)
		if _, err := wms.call((&qmiMessage{ID: wmsMsgRawSend}).with(0x01, val), 20*time.Second); err != nil {
			return fmt.Errorf("QMI WMS 发送第 %d/%d 段失败: %w", idx+1, len(pdus), err)
		}
		if len(pdus) > 1 && idx+1 < len(pdus) {
			time.Sleep(250 * time.Millisecond)
		}
	}
	return nil
}
