package main

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"
)

const defaultFixedLanIP = "192.168.43.1"

var (
	fixedIPMu        sync.Mutex
	boundFixedIface  string
	boundFixedIP     string
	boundFixedOwned  bool
	lastFixedErrText string
)

// validateFixedLanIP validates an optional fixed hotspot host IPv4 address.
// Empty / "off" / "none" / "0" disables fixed IP binding.
// Non-empty values must be RFC1918 private unicast host addresses (no .0 network or .255 broadcast).
func validateFixedLanIP(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	low := strings.ToLower(s)
	if low == "" || low == "off" || low == "none" || low == "0" || low == "false" || low == "disabled" {
		return "", nil
	}
	ip := net.ParseIP(s)
	if ip == nil {
		return "", fmt.Errorf("无效的 IPv4 地址: %q", s)
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return "", fmt.Errorf("仅支持 IPv4 私网地址: %q", s)
	}
	isRFC1918 := ip4[0] == 10 ||
		(ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31) ||
		(ip4[0] == 192 && ip4[1] == 168)
	if !isRFC1918 {
		return "", fmt.Errorf("固定热点 IP 须为私网地址 (10.x / 172.16-31.x / 192.168.x): %s", ip4.String())
	}
	if ip4[3] == 0 || ip4[3] == 255 {
		return "", fmt.Errorf("固定热点 IP 不能以 .0 或 .255 结尾: %s", ip4.String())
	}
	return ip4.String(), nil
}

func ifaceHasIPv4(name, targetIP string) bool {
	if name == "" || targetIP == "" {
		return false
	}
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return false
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ip4 := ipNet.IP.To4(); ip4 != nil && ip4.String() == targetIP {
			return true
		}
	}
	return false
}

// ifaceAllPrivateIPv4s returns all private IPv4 addresses assigned to an interface.
func ifaceAllPrivateIPv4s(name string) []string {
	if name == "" {
		return nil
	}
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return nil
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return nil
	}
	var out []string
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
			out = append(out, ip4.String())
		}
	}
	return out
}

// hasNonHotspotIPConflict checks whether another active (UP) non-hotspot interface
// already holds the exact desiredIPv4 address.
func hasNonHotspotIPConflict(hotspotIface, desiredIP string) (string, bool) {
	if desiredIP == "" {
		return "", false
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", false
	}
	for _, ifc := range ifaces {
		if ifc.Name == hotspotIface || (ifc.Flags&net.FlagUp) == 0 || (ifc.Flags&net.FlagLoopback) != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ip4 := ipNet.IP.To4(); ip4 != nil && ip4.String() == desiredIP {
				return ifc.Name, true
			}
		}
	}
	return "", false
}

func removeOwnedFixedIPLocked() {
	if boundFixedOwned && boundFixedIface != "" && boundFixedIP != "" {
		_, _, _ = runAndroidCmd(3*time.Second, "/system/bin/ip", "addr", "del", boundFixedIP+"/32", "dev", boundFixedIface)
	}
	boundFixedIface = ""
	boundFixedIP = ""
	boundFixedOwned = false
}

func cleanupFixedHotspotIP() {
	fixedIPMu.Lock()
	defer fixedIPMu.Unlock()
	removeOwnedFixedIPLocked()
	lastFixedErrText = ""
}

// ensureFixedHotspotIP idempotently attaches desiredIP/32 (with noprefixroute) to the active
// Android hotspot interface without touching Android's primary dynamic IP, dnsmasq, or IPA offload.
func ensureFixedHotspotIP(iface, dynamicIP, desiredIP string) (activeIP string, conflict string) {
	fixedIPMu.Lock()
	defer fixedIPMu.Unlock()

	cleanIP, err := validateFixedLanIP(desiredIP)
	if err != nil {
		removeOwnedFixedIPLocked()
		lastFixedErrText = err.Error()
		return "", err.Error()
	}

	if iface == "" || dynamicIP == "" || cleanIP == "" {
		removeOwnedFixedIPLocked()
		lastFixedErrText = ""
		return "", ""
	}

	// Remove stale alias if iface or target IP changed
	if boundFixedOwned && (boundFixedIface != iface || boundFixedIP != cleanIP) {
		removeOwnedFixedIPLocked()
	}

	// Rare coincidence: Android already picked the exact desired IP as primary address
	if dynamicIP == cleanIP {
		boundFixedIface = iface
		boundFixedIP = cleanIP
		boundFixedOwned = false
		lastFixedErrText = ""
		return cleanIP, ""
	}

	if otherIf, clash := hasNonHotspotIPConflict(iface, cleanIP); clash {
		removeOwnedFixedIPLocked()
		msg := fmt.Sprintf("固定 IP %s 与网卡 %s 冲突，已跳过绑定", cleanIP, otherIf)
		lastFixedErrText = msg
		return "", msg
	}

	if !ifaceHasIPv4(iface, cleanIP) {
		rc, out, errStr := runAndroidCmd(3*time.Second, "/system/bin/ip", "addr", "replace", cleanIP+"/32", "dev", iface, "noprefixroute")
		if rc != 0 && !ifaceHasIPv4(iface, cleanIP) {
			// Fallback without noprefixroute on older iproute2 builds
			rc2, out2, errStr2 := runAndroidCmd(3*time.Second, "/system/bin/ip", "addr", "add", cleanIP+"/32", "dev", iface)
			if rc2 != 0 && !ifaceHasIPv4(iface, cleanIP) {
				msg := lastLine(errStr+"\n"+out+"\n"+errStr2+"\n"+out2, "绑定固定热点 IP 失败")
				lastFixedErrText = msg
				return "", msg
			}
		}
	}

	if !ifaceHasIPv4(iface, cleanIP) {
		msg := fmt.Sprintf("固定 IP %s 未能生效于 %s", cleanIP, iface)
		lastFixedErrText = msg
		return "", msg
	}

	boundFixedIface = iface
	boundFixedIP = cleanIP
	boundFixedOwned = true
	lastFixedErrText = ""
	return cleanIP, ""
}

// startNetlinkAddrWatcher opens a blocking AF_NETLINK NETLINK_ROUTE socket subscribed to
// link and IPv4 address changes (0% standby CPU). Any hotspot interface bring-up or address
// assignment triggers a debounced notification on notifyCh in <1s.
func startNetlinkAddrWatcher(stopCh <-chan struct{}, notifyCh chan<- struct{}) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.NETLINK_ROUTE)
	if err != nil {
		return
	}
	// Linux <linux/rtnetlink.h>: RTMGRP_LINK = 1, RTMGRP_IPV4_IFADDR = 0x10.
	const (
		rtmgrpLink       = uint32(0x1)
		rtmgrpIPv4IfAddr = uint32(0x10)
	)
	sa := &syscall.SockaddrNetlink{
		Family: syscall.AF_NETLINK,
		Groups: rtmgrpLink | rtmgrpIPv4IfAddr,
	}
	if err := syscall.Bind(fd, sa); err != nil {
		_ = syscall.Close(fd)
		return
	}

	// Set a 2s recv timeout so goroutine exits promptly when stopCh closes without busy spinning.
	tv := syscall.Timeval{Sec: 2, Usec: 0}
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)

	go func() {
		defer syscall.Close(fd)
		buf := make([]byte, 8192)
		var lastSent time.Time
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			n, _, err := syscall.Recvfrom(fd, buf, 0)
			if err != nil {
				if err == syscall.EINTR || err == syscall.EAGAIN || err == syscall.EWOULDBLOCK {
					continue
				}
				return
			}
			if n <= 0 {
				continue
			}
			now := time.Now()
			if now.Sub(lastSent) < 350*time.Millisecond {
				continue
			}
			lastSent = now
			select {
			case notifyCh <- struct{}{}:
			default:
			}
		}
	}()
}
