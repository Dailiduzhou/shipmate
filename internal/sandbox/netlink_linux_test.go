//go:build linux

package sandbox

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// nlAttr 长度/类型均主机序（rtnetlink 非网络字节序），整体按 4 字节对齐。
func TestNLAttrEncoding(t *testing.T) {
	attr := nlAttr(iflaIfname, []byte("x\x00"))
	if len(attr) != 8 {
		t.Fatalf("attr length = %d, want 8 (aligned)", len(attr))
	}
	if got := binary.LittleEndian.Uint16(attr[0:2]); got != 6 {
		t.Fatalf("attr raw len = %d, want 6", got)
	}
	if got := binary.LittleEndian.Uint16(attr[2:4]); got != iflaIfname {
		t.Fatalf("attr type = %d, want %d", got, iflaIfname)
	}
	if !bytes.Equal(attr[4:6], []byte("x\x00")) {
		t.Fatalf("attr payload = %q", attr[4:6])
	}
}

// nlMsg 头：len/type/flags/seq 全部主机序（rtnetlink 原生布局）。
func TestNLMsgHeader(t *testing.T) {
	msg := nlMsg(rtmNewLink, nlmRequest|nlmCreate|nlmExcl, 42, make([]byte, 16))
	if got := binary.LittleEndian.Uint32(msg[0:4]); got != 32 {
		t.Fatalf("nlmsg len = %d, want 32", got)
	}
	if got := binary.LittleEndian.Uint16(msg[4:6]); got != rtmNewLink {
		t.Fatalf("nlmsg type = %d, want %d", got, rtmNewLink)
	}
	if got := binary.LittleEndian.Uint32(msg[8:12]); got != 42 {
		t.Fatalf("nlmsg seq = %d, want 42", got)
	}
}

// veth 装配消息体必须携带宿主端名、kind=veth 与 peer 名（编码层回归，
// 避免手写 rtattr 布局漂移）。
func TestVethLinkBodyEncoding(t *testing.T) {
	peerInfo := append(ifInfMsg(afUnspec, 0, 0, 0), nlAttrStr(iflaIfname, "sbxE0001-1")...)
	vethData := nlAttr(iflaVethPeer, peerInfo)
	linkInfo := append(nlAttrStr(iflaInfoKind, "veth"), nlAttr(iflaInfoData, vethData)...)
	body := append(ifInfMsg(afUnspec, 0, 0, 0), nlAttrStr(iflaIfname, "sbxE0001-0")...)
	body = append(body, nlAttr(iflaLinkinfo, linkInfo)...)
	joined := string(body)
	for _, want := range []string{"sbxE0001-0", "sbxE0001-1", "veth"} {
		if !bytes.Contains(body, []byte(want)) {
			t.Fatalf("veth body missing %q: %q", want, joined)
		}
	}
}

// ifaddrmsg / rtmsg 头布局：family/prefixlen/table/protocol/scope/type 各就各位。
func TestAddrAndRouteHeaders(t *testing.T) {
	am := ifAddrMsg(afInet, 30, 0, 0, 7)
	if am[0] != afInet || am[1] != 30 || binary.LittleEndian.Uint32(am[4:8]) != 7 {
		t.Fatalf("ifaddrmsg layout wrong: %v", am)
	}
	rm := rtMsg(afInet, 16, rtTableMain, rtProtoBoot, 0, rtnBlackhole)
	if rm[0] != afInet || rm[1] != 16 || rm[4] != rtTableMain || rm[5] != rtProtoBoot || rm[7] != rtnBlackhole {
		t.Fatalf("rtmsg layout wrong: %v", rm)
	}
}
