package main

import (
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

const defaultFixedLanIP = "192.168.43.1"

var (
	fixedIPMu       sync.Mutex
	boundFixedIface string
	boundFixedIP    string
	boundFixedOwned bool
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
}

// ensureFixedHotspotIP idempotently attaches desiredIP/32 (with noprefixroute) to the active
// Android hotspot interface without touching Android's primary dynamic IP, dnsmasq, or IPA offload.
func ensureFixedHotspotIP(iface, dynamicIP, desiredIP string) (activeIP string, conflict string) {
	fixedIPMu.Lock()
	defer fixedIPMu.Unlock()

	cleanIP, err := validateFixedLanIP(desiredIP)
	if err != nil {
		removeOwnedFixedIPLocked()
		return "", err.Error()
	}

	if iface == "" || dynamicIP == "" || cleanIP == "" {
		removeOwnedFixedIPLocked()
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
		return cleanIP, ""
	}

	if otherIf, clash := hasNonHotspotIPConflict(iface, cleanIP); clash {
		removeOwnedFixedIPLocked()
		return "", fmt.Sprintf("固定 IP %s 与网卡 %s 冲突，已跳过绑定", cleanIP, otherIf)
	}

	if !ifaceHasIPv4(iface, cleanIP) {
		rc, out, errStr := runAndroidCmd(3*time.Second, "/system/bin/ip", "addr", "replace", cleanIP+"/32", "dev", iface, "noprefixroute")
		if rc != 0 && !ifaceHasIPv4(iface, cleanIP) {
			// Fallback without noprefixroute on older iproute2 builds
			rc2, out2, errStr2 := runAndroidCmd(3*time.Second, "/system/bin/ip", "addr", "add", cleanIP+"/32", "dev", iface)
			if rc2 != 0 && !ifaceHasIPv4(iface, cleanIP) {
				return "", lastLine(errStr+"\n"+out+"\n"+errStr2+"\n"+out2, "绑定固定热点 IP 失败")
			}
		}
	}

	if !ifaceHasIPv4(iface, cleanIP) {
		return "", fmt.Sprintf("固定 IP %s 未能生效于 %s", cleanIP, iface)
	}

	boundFixedIface = iface
	boundFixedIP = cleanIP
	boundFixedOwned = true
	return cleanIP, ""
}

// startNetlinkAddrWatcher opens an epoll-backed AF_NETLINK NETLINK_ROUTE socket subscribed to
// link and IPv4 address changes with zero periodic standby wakeups.
// Uses trailing-edge debouncing so a rapid RTM_NEWLINK -> RTM_NEWADDR sequence during hotspot
// startup never drops the address assignment notification, and recovers seamlessly from ENOBUFS.
func startNetlinkAddrWatcher(stopCh <-chan struct{}, notifyCh chan<- struct{}) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC|syscall.SOCK_NONBLOCK, syscall.NETLINK_ROUTE)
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

	epfd, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		_ = syscall.Close(fd)
		return
	}
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		_ = syscall.Close(epfd)
		_ = syscall.Close(fd)
		return
	}
	_ = syscall.SetNonblock(int(wakeR.Fd()), true)

	evNL := syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(fd)}
	evWake := syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(wakeR.Fd())}
	if err := syscall.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, fd, &evNL); err != nil {
		_ = wakeR.Close()
		_ = wakeW.Close()
		_ = syscall.Close(epfd)
		_ = syscall.Close(fd)
		return
	}
	if err := syscall.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, int(wakeR.Fd()), &evWake); err != nil {
		_ = wakeR.Close()
		_ = wakeW.Close()
		_ = syscall.Close(epfd)
		_ = syscall.Close(fd)
		return
	}

	go func() {
		<-stopCh
		_, _ = wakeW.Write([]byte{1})
		_ = wakeW.Close()
	}()

	go func() {
		defer syscall.Close(fd)
		defer syscall.Close(epfd)
		defer wakeR.Close()

		const debounceMs = 350
		events := make([]syscall.EpollEvent, 4)
		buf := make([]byte, 16384)
		pending := false
		var fireAt time.Time

		emit := func() {
			select {
			case notifyCh <- struct{}{}:
			default:
			}
		}

		for {
			waitMs := -1
			if pending {
				rem := time.Until(fireAt)
				if rem <= 0 {
					pending = false
					emit()
					continue
				}
				waitMs = int(rem.Milliseconds())
				if waitMs < 1 {
					waitMs = 1
				}
			}

			nEv, err := syscall.EpollWait(epfd, events, waitMs)
			if err != nil {
				if err == syscall.EINTR {
					continue
				}
				return
			}
			if nEv == 0 && pending {
				pending = false
				emit()
				continue
			}

			gotEvent := false
			for i := 0; i < nEv; i++ {
				if int(events[i].Fd) == int(wakeR.Fd()) {
					return
				}
				if int(events[i].Fd) == fd {
					// Drain all queued netlink packets (and recover cleanly on ENOBUFS).
					for {
						n, _, rerr := syscall.Recvfrom(fd, buf, 0)
						if rerr != nil {
							if rerr == syscall.EAGAIN || rerr == syscall.EWOULDBLOCK {
								break
							}
							if rerr == syscall.EINTR {
								continue
							}
							if rerr == syscall.ENOBUFS {
								gotEvent = true
								break
							}
							return
						}
						if n > 0 {
							gotEvent = true
						}
					}
				}
			}
			if gotEvent {
				pending = true
				fireAt = time.Now().Add(debounceMs * time.Millisecond)
			}
		}
	}()
}
