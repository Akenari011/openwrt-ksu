package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	maxBridgeRequestBytes = 16384
	maxBridgeConcurrency  = 32
)

type BridgeServer struct {
	baseDir             string
	sockPath            string
	sockIno             uint64
	closeMu             sync.Mutex
	ln                  net.Listener
	sem                 chan struct{}
	allowSelfUIDForTest bool
	onReload            func()
}

func NewBridgeServer(baseDir string) *BridgeServer {
	return &BridgeServer{
		baseDir:  baseDir,
		sockPath: filepath.Join(baseDir, "run", "bridge.sock"),
		sem:      make(chan struct{}, maxBridgeConcurrency),
	}
}

func (b *BridgeServer) stateDir() string {
	d := filepath.Join(b.baseDir, "state")
	_ = os.MkdirAll(d, 0o750)
	return d
}

func fileInode(path string) (uint64, bool) {
	var st syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		return 0, false
	}
	return st.Ino, true
}

func (b *BridgeServer) Start() error {
	dir := filepath.Dir(b.sockPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	_ = os.Remove(b.sockPath)
	ln, err := net.Listen("unix", b.sockPath)
	if err != nil {
		return fmt.Errorf("listen %s: %w", b.sockPath, err)
	}
	_ = os.Chmod(b.sockPath, 0o660)
	b.closeMu.Lock()
	if ino, ok := fileInode(b.sockPath); ok {
		b.sockIno = ino
	}
	b.ln = ln
	if b.sem == nil {
		b.sem = make(chan struct{}, maxBridgeConcurrency)
	}
	b.closeMu.Unlock()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case b.sem <- struct{}{}:
				go func(c net.Conn) {
					defer func() { <-b.sem }()
					b.serveConn(c)
				}(conn)
			default:
				_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
				writeBridgeResp(conn, map[string]any{"ok": false, "error": "bridge busy"})
				_ = conn.Close()
			}
		}
	}()
	return nil
}

func (b *BridgeServer) Close() {
	b.closeMu.Lock()
	ln := b.ln
	b.ln = nil
	sockIno := b.sockIno
	b.sockIno = 0
	b.closeMu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	// Only remove the socket path if it still points to our own inode (prevents restart race)
	if sockIno != 0 {
		if ino, ok := fileInode(b.sockPath); ok && ino == sockIno {
			_ = os.Remove(b.sockPath)
		}
	}
}

func peerUID(conn net.Conn) (uint32, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, fmt.Errorf("not unix conn")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred syscall.Ucred
	var serr error
	err = raw.Control(func(fd uintptr) {
		credLen := uint32(unsafe.Sizeof(cred))
		_, _, errno := syscall.Syscall6(
			syscall.SYS_GETSOCKOPT,
			fd,
			syscall.SOL_SOCKET,
			syscall.SO_PEERCRED,
			uintptr(unsafe.Pointer(&cred)),
			uintptr(unsafe.Pointer(&credLen)),
			0,
		)
		if errno != 0 {
			serr = errno
		}
	})
	if err != nil {
		return 0, err
	}
	if serr != nil {
		return 0, serr
	}
	return cred.Uid, nil
}

func (b *BridgeServer) serveConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

	uid, err := peerUID(conn)
	allowed := err == nil && (uid == 0 || (b.allowSelfUIDForTest && int(uid) == os.Getuid()))
	if !allowed {
		writeBridgeResp(conn, map[string]any{"ok": 0, "error": "unauthorized_peer"})
		return
	}

	r := bufio.NewReader(io.LimitReader(conn, maxBridgeRequestBytes+1))
	line, err := r.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	if len(line) > maxBridgeRequestBytes {
		writeBridgeResp(conn, map[string]any{"ok": false, "error": "request too large"})
		return
	}
	var req map[string]any
	if err := json.Unmarshal(line, &req); err != nil {
		writeBridgeResp(conn, map[string]any{"ok": false, "error": "invalid JSON"})
		return
	}
	switch strings.TrimSpace(jsonStr(req["action"])) {
	case "lock_get", "lock_set", "sms_send", "modem_reset", "data_reconnect",
		"hotspot_set", "hotspot_config_set", "apn_set", "cpu_apply", "accel_set",
		"euicc_status", "euicc_scan", "sim_pin_unlock", "sim_pin_verify", "sim_pin_set", "sim_pin_change", "sim_pin_unblock":
		_ = conn.SetDeadline(time.Now().Add(65 * time.Second))
	}
	resp := b.dispatch(req)
	writeBridgeResp(conn, resp)
}

func writeBridgeResp(w io.Writer, resp map[string]any) {
	raw, err := json.Marshal(resp)
	if err != nil {
		raw = []byte(`{"ok":false,"error":"marshal error"}`)
	}
	raw = append(raw, '\n')
	_, _ = w.Write(raw)
}

func parseSlotArg(raw any, def int) (int, bool) {
	if raw == nil {
		return def, true
	}
	switch v := raw.(type) {
	case float64:
		n := int(v)
		return n, n == 0 || n == 1
	case int:
		return v, v == 0 || v == 1
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil && (n == 0 || n == 1)
	}
	return 0, false
}

func parseBoolArg(raw any) (bool, bool) {
	switch v := raw.(type) {
	case bool:
		return v, true
	case float64:
		if v == 0 {
			return false, true
		}
		if v == 1 {
			return true, true
		}
	case int:
		if v == 0 {
			return false, true
		}
		if v == 1 {
			return true, true
		}
	case string:
		s := strings.ToLower(strings.TrimSpace(v))
		if s == "1" || s == "true" || s == "on" || s == "yes" {
			return true, true
		}
		if s == "0" || s == "false" || s == "off" || s == "no" {
			return false, true
		}
	}
	return false, false
}

func (b *BridgeServer) dispatch(req map[string]any) map[string]any {
	action := strings.TrimSpace(jsonStr(req["action"]))
	switch action {
	case "ping":
		return map[string]any{"ok": true, "ts": time.Now().Unix(), "control": true, "backend": "android-hyperos"}
	case "qmi_status":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": false, "error": "slot must be 0 or 1"}
		}
		return b.handleQmiStatus(slot)
	case "dmail_info":
		fresh, _ := req["fresh"].(bool)
		return b.handleDmailInfo(fresh)
	case "sim_slots":
		return b.handleSimSlots()
	case "sim_radio_get":
		return b.handleSimRadioGet()
	case "sim_pin_get":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": 0, "error": "slot must be 0 or 1"}
		}
		return b.handleSimPinGet(slot)
	case "sim_pin_unlock", "sim_pin_verify":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": 0, "error": "slot must be 0 or 1"}
		}
		return b.handleSimPinOp(slot, "unlock", jsonStr(req["pin"]), "", "")
	case "sim_pin_set":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": 0, "error": "slot must be 0 or 1"}
		}
		op := strings.TrimSpace(jsonStr(req["op"]))
		if op == "" {
			if on, okBool := parseBoolArg(req["enabled"]); okBool {
				if on {
					op = "enable"
				} else {
					op = "disable"
				}
			}
		}
		pin := nonEmpty(jsonStr(req["pin"]), jsonStr(req["old_pin"]))
		return b.handleSimPinOp(slot, op, pin, jsonStr(req["new_pin"]), jsonStr(req["puk"]))
	case "sim_pin_change":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": 0, "error": "slot must be 0 or 1"}
		}
		oldPin := nonEmpty(jsonStr(req["old_pin"]), jsonStr(req["pin"]))
		return b.handleSimPinOp(slot, "change", oldPin, jsonStr(req["new_pin"]), "")
	case "sim_pin_unblock":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": 0, "error": "slot must be 0 or 1"}
		}
		return b.handleSimPinOp(slot, "unblock", "", jsonStr(req["new_pin"]), jsonStr(req["puk"]))
	case "roaming_get":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": 0, "error": "slot must be 0 or 1"}
		}
		return b.handleRoamingGet(slot)
	case "roaming_set":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": 0, "error": "slot must be 0 or 1"}
		}
		on, okBool := parseBoolArg(req["enabled"])
		if !okBool {
			on, okBool = parseBoolArg(req["on"])
		}
		if !okBool {
			return map[string]any{"ok": 0, "error": "enabled must be boolean"}
		}
		return b.handleRoamingSet(slot, on)
	case "apn_get":
		hasSlot := req["slot"] != nil
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": 0, "error": "slot must be 0 or 1"}
		}
		return b.handleApnGet(slot, hasSlot)
	case "apn_set":
		return b.handleApnSet(req)
	case "lock_get":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": false, "error": "slot must be 0 or 1"}
		}
		return b.handleLockGet(slot)
	case "lock_set":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": false, "error": "slot must be 0 or 1"}
		}
		return b.handleLockSet(slot, jsonStr(req["kind"]), jsonStr(req["val"]))
	case "plmn_scan":
		return map[string]any{"ok": false, "error": "原厂系统请在「设置 → 移动网络 → 运营商」中搜网"}
	case "plmn_set":
		return map[string]any{"ok": false, "error": "原厂系统请在「设置 → 移动网络 → 运营商」中选网"}

	// Hotspot
	case "hotspot_status":
		return b.handleHotspotStatus()
	case "hotspot_clients":
		return b.handleHotspotClients()
	case "hotspot_config_get":
		return b.handleHotspotConfigGet()
	case "hotspot_config_set":
		cfg := req["config"]
		if cfg == nil {
			cfg = req
		}
		return b.handleHotspotConfigSet(cfg)
	case "hotspot_set":
		on, ok := parseBoolArg(req["on"])
		if !ok {
			return map[string]any{"ok": false, "error": "on must be boolean"}
		}
		return b.handleHotspotSet(on)
	case "hotspot_kick":
		return b.handleHotspotKick(jsonStr(req["mac"]))
	case "hotspot_qr":
		return b.handleHotspotQR()
	case "hotspot_idle_get":
		return b.handleHotspotIdleGet()
	case "hotspot_idle_set":
		return b.handleHotspotIdleSet(req["minutes"])
	case "hotspot_fixed_ip_set":
		return b.handleHotspotFixedIpSet(req["fixed_ip"])

	// Mobile data / radio / modem
	case "data_set":
		on, ok := parseBoolArg(req["on"])
		if !ok {
			return map[string]any{"ok": false, "error": "on must be boolean"}
		}
		return b.handleDataSet(on)
	case "data_reconnect":
		return b.handleDataReconnect()
	case "data_sim_set":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": false, "error": "slot must be 0 or 1"}
		}
		return b.handleDataSimSet(slot)
	case "radio_set":
		on, ok := parseBoolArg(req["on"])
		if !ok {
			return map[string]any{"ok": false, "error": "on must be boolean"}
		}
		hasSlot := req["slot"] != nil
		slot, okSlot := parseSlotArg(req["slot"], 0)
		if !okSlot {
			return map[string]any{"ok": false, "error": "slot must be 0 or 1"}
		}
		return b.handleRadioSet(slot, hasSlot, on)
	case "modem_reset":
		return b.handleModemReset()

	// SMS
	case "sms_list":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": false, "error": "slot must be 0 or 1"}
		}
		return b.handleSmsList(slot, jsonInt(req["page"], 1))
	case "sms_show":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": false, "error": "slot must be 0 or 1"}
		}
		msgID := jsonInt(req["id"], -1)
		if msgID <= 0 {
			return map[string]any{"ok": false, "error": "invalid message id"}
		}
		return b.handleSmsShow(slot, msgID)
	case "sms_sync":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": false, "error": "slot must be 0 or 1"}
		}
		afterID := jsonInt(req["after_id"], 0)
		if afterID < 0 {
			afterID = 0
		}
		return b.handleSmsSync(slot, afterID)
	case "sms_send":
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": false, "error": "slot must be 0 or 1"}
		}
		return b.handleSmsSend(slot, jsonStr(req["num"]), jsonStr(req["text"]))
	case "sms_delete":
		hasSlot := req["slot"] != nil
		slot, ok := parseSlotArg(req["slot"], 0)
		if !ok {
			return map[string]any{"ok": false, "error": "slot must be 0 or 1"}
		}
		msgID := jsonInt(req["id"], -1)
		return b.handleSmsDelete(slot, hasSlot, msgID)

	// TTL / Netperf / Accel / CPU / NFC / USB
	case "ttl_get":
		return b.handleTTLGet()
	case "ttl_set":
		return b.handleTTLSet(req["value"])
	case "netperf_get":
		return b.handleNetperfGet()
	case "netperf_set":
		return b.handleNetperfSet(req["algorithm"])
	case "accel_get":
		return b.handleAccelGet()
	case "accel_set":
		return b.handleAccelSet(req)
	case "cpu_get":
		return b.handleCpuGet()
	case "cpu_apply":
		payload := req["payload"]
		if payload == nil {
			payload = req["config"]
		}
		return b.handleCpuApply(payload)
	case "cpu_forget":
		return b.handleCpuForget()
	case "cpu_cores_get":
		return b.handleCpuCoresGet()
	case "cpu_cores_apply":
		payload := req["payload"]
		if payload == nil {
			payload = req["config"]
		}
		return b.handleCpuCoresApply(payload)
	case "nfc_get":
		return b.handleNfcGet()
	case "nfc_set":
		on, ok := parseBoolArg(req["enabled"])
		if !ok {
			return map[string]any{"ok": false, "error": "nfc_invalid"}
		}
		return b.handleNfcSet(on)
	case "usb_role_set":
		return b.handleUsbRoleSet(req["role"])

	// Native eUICC (QMI-QRTR APDU via static bixi-lpac + Go embedded-CA HTTP-stdio executor)
	case "euicc_status", "euicc_scan":
		return b.handleEuiccScanDirect(req)
	case "euicc_job_start":
		return b.handleEuiccJobStart(req)
	case "euicc_job_status":
		return b.handleEuiccJobStatus(jsonStr(req["job"]))
	case "euicc_job_current":
		return b.handleEuiccJobCurrent()
	case "euicc_job_answer":
		return b.handleEuiccJobAnswer(req)
	case "euicc_job_cancel":
		return b.handleEuiccJobCancel(jsonStr(req["job"]))
	}

	return map[string]any{"ok": false, "error": "unsupported action: " + action}
}
