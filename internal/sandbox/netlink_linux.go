//go:build linux

package sandbox

// 受控出口所需的 Linux rtnetlink 原语：veth 建立/删除、跨网络命名空间移动、
// 接口状态/地址、单点默认路由与私网/链路本地黑洞路由。全部经 AF_NETLINK
// 原始消息完成，不依赖 iproute2 或新增运行时依赖；调用方须持有相关命名空间
// 的 CAP_NET_ADMIN（宿主侧由 buildexecd 文件能力授予，沙箱侧为 userns 虚拟
// root 在自身网络命名空间内的能力）。
//
// 消息编码与 uapi 常量均为内核稳定 ABI（linux include/uapi/linux/rtnetlink.h、
// if_link.h、if_addr.h），不随 Go 版本漂移。

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"unsafe"
)

// rtnetlink / 路由 ABI 常量。rtnetlink 消息（nlmsghdr、rtattr、ifinfomsg、
// ifaddrmsg、rtmsg）一律为**主机字节序**（与内核 struct 定义一致，x86/amd64 即
// LittleEndian）；仅 IFA_LOCAL/IFA_ADDRESS/RTA_DST/RTA_GATEWAY 的 IPv4 载荷为
// 网络字节序（BigEndian）。曾误用 BigEndian 写 nlmsg/rtattr 头导致内核按未知
// 消息类型静默丢弃、无 ACK、Recvfrom 永久阻塞（2026-11-30 round4 实测）。
const (
	rtnlRoute      = 0
	nlmRequest     = 0x1
	nlmAck         = 0x4
	nlmCreate      = 0x400
	nlmExcl        = 0x200
	rtmNewLink     = 16
	rtmDelLink     = 17
	rtmSetLink     = 19
	rtmNewAddr     = 20
	rtmNewRoute    = 24
	iflaIfname     = 3
	iflaLinkinfo   = 18
	iflaNetNsPid   = 19
	iflaInfoKind   = 1
	iflaInfoData   = 2
	iflaVethPeer   = 1
	ifaAddress     = 1
	ifaLocal       = 2
	rtaDst         = 1
	rtaOif         = 4
	rtaGateway     = 5
	rtTableMain    = 254
	rtProtoBoot    = 3
	rtnUnicast     = 1
	rtnBlackhole   = 6
	iffUp          = 0x1
	nlmsgAlign     = 4
	nlaAlign       = 4
	afUnspec       = 0
	afInet         = 2
	nlmsgErrorType = 0x2
)

// nlmsg 序列号使用调用进程 PID，单 socket 顺序收发足够唯一。
var nlseqCounter uint32

func nextNLSeq() uint32 {
	nlseqCounter++
	return nlseqCounter + uint32(os.Getpid())
}

// nlAttr 编码一个 rtattr（rta_len/rta_type 均主机序、载荷 4 字节对齐）。
func nlAttr(typ uint16, payload []byte) []byte {
	rawLen := 4 + len(payload)
	aligned := (rawLen + nlaAlign - 1) &^ (nlaAlign - 1)
	buf := make([]byte, aligned)
	binary.LittleEndian.PutUint16(buf[0:2], uint16(rawLen))
	binary.LittleEndian.PutUint16(buf[2:4], typ)
	copy(buf[4:], payload)
	return buf
}

// nlAttrStr 编码一个 C 字符串 rtattr（以 NUL 结尾）。
func nlAttrStr(typ uint16, value string) []byte {
	return nlAttr(typ, append([]byte(value), 0))
}

// nlMsg 编码一个 nlmsghdr + body（len/type/flags/seq 均主机序）。
func nlMsg(typ uint16, flags uint16, seq uint32, body []byte) []byte {
	buf := make([]byte, 16+len(body))
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(buf)))
	binary.LittleEndian.PutUint16(buf[4:6], typ)
	binary.LittleEndian.PutUint16(buf[6:8], flags)
	binary.LittleEndian.PutUint32(buf[8:12], seq)
	copy(buf[16:], body)
	return buf
}

// ifInfMsg 编码 struct ifinfomsg（16 字节，多字节字段主机序）。
func ifInfMsg(family uint8, index int32, flags, change uint32) []byte {
	buf := make([]byte, 16)
	buf[0] = family
	binary.LittleEndian.PutUint16(buf[2:4], 0)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(index))
	binary.LittleEndian.PutUint32(buf[8:12], flags)
	binary.LittleEndian.PutUint32(buf[12:16], change)
	return buf
}

// ifAddrMsg 编码 struct ifaddrmsg（8 字节，index 主机序）。
func ifAddrMsg(family, prefixlen, flags, scope uint8, index uint32) []byte {
	buf := make([]byte, 8)
	buf[0] = family
	buf[1] = prefixlen
	buf[2] = flags
	buf[3] = scope
	binary.LittleEndian.PutUint32(buf[4:8], index)
	return buf
}

// rtMsg 编码 struct rtmsg（12 字节）。
func rtMsg(family, dstLen, table, protocol, scope, typ uint8) []byte {
	buf := make([]byte, 12)
	buf[0] = family
	buf[1] = dstLen
	buf[4] = table
	buf[5] = protocol
	buf[6] = scope
	buf[7] = typ
	return buf
}

// nlLinkAddVeth 在当前网络命名空间创建 veth 对（宿主端 host、沙箱端 peer）。
func nlLinkAddVeth(host, peer string) error {
	peerInfo := append(ifInfMsg(afUnspec, 0, 0, 0), nlAttrStr(iflaIfname, peer)...)
	vethData := nlAttr(iflaVethPeer, peerInfo)
	linkInfo := append(
		nlAttrStr(iflaInfoKind, "veth"),
		nlAttr(iflaInfoData, vethData)...,
	)
	body := append(
		ifInfMsg(afUnspec, 0, 0, 0),
		nlAttrStr(iflaIfname, host)...,
	)
	body = append(body, nlAttr(iflaLinkinfo, linkInfo)...)
	return netlinkExec(rtmNewLink, nlmRequest|nlmCreate|nlmExcl, body)
}

// nlLinkDel 按名删除接口（veth 对一端被删即整对销毁）。
func nlLinkDel(name string) error {
	body := append(ifInfMsg(afUnspec, 0, 0, 0), nlAttrStr(iflaIfname, name)...)
	return netlinkExec(rtmDelLink, nlmRequest, body)
}

// nlLinkSetUp 设置接口 UP。
func nlLinkSetUp(name string) error {
	body := append(
		ifInfMsg(afUnspec, 0, iffUp, iffUp),
		nlAttrStr(iflaIfname, name)...,
	)
	return netlinkExec(rtmNewLink, nlmRequest, body)
}

// nlLinkSetNs 把当前命名空间内的接口移入 pid 所属网络命名空间。
func nlLinkSetNs(name string, pid int) error {
	pidPayload := make([]byte, 4)
	binary.LittleEndian.PutUint32(pidPayload, uint32(pid))
	body := append(
		ifInfMsg(afUnspec, 0, 0, 0),
		nlAttrStr(iflaIfname, name)...,
	)
	body = append(body, nlAttr(iflaNetNsPid, pidPayload)...)
	return netlinkExec(rtmSetLink, nlmRequest, body)
}

// nlAddrAdd 为接口添加 IPv4 地址（CIDR 由调用方给定，如 10.77.1.2/30）。
func nlAddrAdd(name, cidr string) error {
	ip, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return fmt.Errorf("parse egress CIDR %q: %w", cidr, err)
	}
	prefixLen, _ := ipnet.Mask.Size()
	index, err := ifNameToIndex(name)
	if err != nil {
		return fmt.Errorf("if_nametoindex %s: %w", name, err)
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return fmt.Errorf("egress address %s is not IPv4", cidr)
	}
	body := append(
		ifAddrMsg(afInet, uint8(prefixLen), 0, 0, uint32(index)),
		nlAttr(ifaLocal, ip4)...,
	)
	body = append(body, nlAttr(ifaAddress, ip4)...)
	return netlinkExec(rtmNewAddr, nlmRequest|nlmCreate|nlmExcl, body)
}

// nlRouteAddDefault 添加默认路由：唯一下一跳为受控出口网关（宿主 veth 端）。
func nlRouteAddDefault(gateway, iface string) error {
	gw := net.ParseIP(gateway).To4()
	if gw == nil {
		return fmt.Errorf("egress gateway %s is not IPv4", gateway)
	}
	index, err := ifNameToIndex(iface)
	if err != nil {
		return fmt.Errorf("if_nametoindex %s: %w", iface, err)
	}
	oif := make([]byte, 4)
	binary.LittleEndian.PutUint32(oif, uint32(index))
	body := rtMsg(afInet, 0, rtTableMain, rtProtoBoot, 0, rtnUnicast)
	body = append(body, nlAttr(rtaOif, oif)...)
	body = append(body, nlAttr(rtaGateway, gw)...)
	return netlinkExec(rtmNewRoute, nlmRequest|nlmCreate|nlmExcl, body)
}

// nlRouteAddBlackhole 添加 IPv4 黑洞路由：私网/链路本地/云元数据段在沙箱内
// 直接丢弃（比“默认路由到网关再被宿主拒绝”更强，不产生任何对外报文）。
func nlRouteAddBlackhole(cidr string) error {
	ip, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return fmt.Errorf("parse blackhole CIDR %q: %w", cidr, err)
	}
	prefixLen, _ := ipnet.Mask.Size()
	ip4 := ip.To4()
	if ip4 == nil {
		return fmt.Errorf("blackhole CIDR %s is not IPv4", cidr)
	}
	body := rtMsg(afInet, uint8(prefixLen), rtTableMain, rtProtoBoot, 0, rtnBlackhole)
	body = append(body, nlAttr(rtaDst, ip4)...)
	return netlinkExec(rtmNewRoute, nlmRequest|nlmCreate|nlmExcl, body)
}

// ifNameToindex 经 SIOCGIFINDEX 查询接口索引（Go syscall 不导出 If_nametoindex）。
func ifNameToIndex(name string) (int, error) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer syscall.Close(fd)
	var ifreq struct {
		name  [16]byte
		index int32
	}
	copy(ifreq.name[:], name)
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd),
		uintptr(syscall.SIOCGIFINDEX), uintptr(unsafe.Pointer(&ifreq)))
	if errno != 0 {
		return 0, errno
	}
	return int(ifreq.index), nil
}

// netlinkExec 发送一条 rtnetlink 消息并等待对应 seq 的 NLMSG_ERROR 应答。
func netlinkExec(typ uint16, flags uint16, body []byte) error {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, rtnlRoute)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return err
	}
	seq := nextNLSeq()
	// 恒置 NLM_F_ACK：请求执行后内核必回 NLMSG_ERROR(0)，否则 Recvfrom 会永久
	// 阻塞（2026-11-30 round3 实测：无 ACK 时 veth 装配不返回，exec 全部超时）。
	msg := nlMsg(typ, flags|nlmAck, seq, body)
	if err := syscall.Sendto(fd, msg, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return err
	}
	buf := make([]byte, 8192)
	for {
		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			return err
		}
		if n < 16 {
			continue
		}
		if binary.LittleEndian.Uint32(buf[8:12]) != seq {
			continue
		}
		switch binary.LittleEndian.Uint16(buf[4:6]) {
		case nlmsgErrorType:
			code := int32(binary.LittleEndian.Uint32(buf[16:20]))
			if n < 20 {
				return errors.New("netlink: short NLMSG_ERROR")
			}
			if code == 0 {
				return nil
			}
			return syscall.Errno(-code)
		default:
			// 非错误应答（如接口事件）忽略，继续等本 seq 的错误应答。
		}
	}
}
