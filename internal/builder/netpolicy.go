package builder

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

// 防 DNS 重绑定拨号阻断网段（对齐 cmd/buildexecd/AGENTS.md 三.1）：
// TCP 拨号在 DNS 解析后的最终目标 IP 上强制阻断 loopback、私网、链路本地、
// CGNAT（100.64.0.0/10）与 IPv6 本地地址；IPv4-mapped IPv6 私网地址经 To4
// 归并到 IPv4 规则。
var (
	deniedV4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/32"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("169.254.0.0/16"), // 含云元数据 169.254.169.254
		netip.MustParsePrefix("100.64.0.0/10"),
	}
	deniedV6Prefixes = []netip.Prefix{
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("fe80::/10"),
	}
)

// DenyDialControl 是 net.Dialer.Control 回调：对解析后的最终目标 IP 判定，
// 命中任一阻断网段即拒绝拨号（防 DNS 重绑定与云元数据/私网直连）。
// unix 域套接字不受约束；无法解析的地址交由操作系统网络栈处理（不放大阻断面）。
func DenyDialControl(network, address string, _ syscall.RawConn) error {
	if strings.HasPrefix(network, "unix") {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return nil // 非字面 IP（理论上 Control 收到的是已解析地址），交由系统处理
	}
	if DeniedIP(ip) {
		return &net.OpError{
			Op:  "dial",
			Net: network,
			Err: errors.New("builder: egress to loopback/private/link-local address blocked (anti DNS-rebinding)"),
		}
	}
	return nil
}

// DeniedIP 判定单个 IP 是否命中阻断网段（IPv4-mapped IPv6 归并为 IPv4）。
func DeniedIP(ip netip.Addr) bool {
	ip = ip.WithZone("")
	if v4 := ip.Unmap(); v4.Is4() {
		for _, p := range deniedV4Prefixes {
			if p.Contains(v4) {
				return true
			}
		}
		return false
	}
	for _, p := range deniedV6Prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// RestrictedTransport 返回拨号层阻断私网/回环/链路本地的 HTTP 传输
// （buildexecd 内置受控正向代理专用；对外仅代理白名单包源，禁跨域重定向）。
// 响应自动解压与重定向跟随由调用方（代理）另行禁用。
func RestrictedTransport() *http.Transport {
	t := &http.Transport{
		Proxy: nil, // 直连，禁止经任何上游代理转发（防二次逃逸）
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
			Control:   DenyDialControl,
		}).DialContext,
		DisableCompression:     true,
		MaxIdleConns:           8,
		MaxResponseHeaderBytes: 64 << 10,
	}
	t.DisableKeepAlives = false
	return t
}

// FormatDeniedNetwork 输出阻断网段清单（日志/证据用，稳定顺序）。
func FormatDeniedNetwork() string {
	parts := make([]string, 0, len(deniedV4Prefixes)+len(deniedV6Prefixes))
	for _, p := range deniedV4Prefixes {
		parts = append(parts, p.String())
	}
	for _, p := range deniedV6Prefixes {
		parts = append(parts, p.String())
	}
	return fmt.Sprintf("ipv4=%s ipv6=%s", strings.Join(parts[:len(deniedV4Prefixes)], ","), strings.Join(parts[len(deniedV4Prefixes):], ","))
}
