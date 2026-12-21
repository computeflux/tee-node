// Package stunlite 实现最小可用的 STUN Binding（RFC 5389）服务端原语：
// 只处理 Binding Request → Binding Success Response（带 XOR-MAPPED-ADDRESS）。
//
// proxy-server 在公网 VPS 上用它做 P2P 打洞的地址反射服务（观察并返回
// 客户端源地址）。经隧道转发到节点无法替代：节点看到的源地址会变成 VPS/agent。
package stunlite

import (
	crand "crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
)

const (
	magicCookie = uint32(0x2112A442)
	bindingReq  = uint16(0x0001)
	bindingResp = uint16(0x0101)
	attrXORAddr = uint16(0x0020)
	famIPv4     = byte(0x01)
	famIPv6     = byte(0x02)
	headerLen   = 20
)

// NewBindingRequest 构造一个标准 Binding Request（20 字节，无属性）。
func NewBindingRequest() []byte {
	b := make([]byte, headerLen)
	binary.BigEndian.PutUint16(b[0:2], bindingReq)
	binary.BigEndian.PutUint32(b[4:8], magicCookie)
	_, _ = crand.Read(b[8:20])
	return b
}

// HandleRequest 解析 Binding Request 并生成 Binding Success Response。
// ok=false 表示不是合法 Binding Request（调用方应丢弃）。
func HandleRequest(req []byte, src net.Addr) ([]byte, bool) {
	if len(req) < headerLen {
		return nil, false
	}
	if binary.BigEndian.Uint16(req[0:2]) != bindingReq {
		return nil, false
	}
	msgLen := int(binary.BigEndian.Uint16(req[2:4]))
	if msgLen%4 != 0 || headerLen+msgLen > len(req) {
		return nil, false
	}
	if binary.BigEndian.Uint32(req[4:8]) != magicCookie {
		return nil, false
	}
	udp, ok := src.(*net.UDPAddr)
	if !ok {
		return nil, false
	}

	xport := uint16(udp.Port) ^ uint16(magicCookie>>16)
	var attr []byte
	if v4 := udp.IP.To4(); v4 != nil {
		attr = make([]byte, 8) // 4B 未用/族/端口 + 4B 地址
		attr[1] = famIPv4
		binary.BigEndian.PutUint16(attr[2:4], xport)
		cookie := make([]byte, 4)
		binary.BigEndian.PutUint32(cookie, magicCookie)
		for i := 0; i < 4; i++ {
			attr[4+i] = v4[i] ^ cookie[i]
		}
	} else if v6 := udp.IP.To16(); v6 != nil {
		attr = make([]byte, 20) // 4B 未用/族/端口 + 16B 地址
		attr[1] = famIPv6
		binary.BigEndian.PutUint16(attr[2:4], xport)
		mask := make([]byte, 16)
		binary.BigEndian.PutUint32(mask[0:4], magicCookie)
		copy(mask[4:], req[8:20]) // transaction ID
		for i := 0; i < 16; i++ {
			attr[4+i] = v6[i] ^ mask[i]
		}
	} else {
		return nil, false
	}

	resp := make([]byte, headerLen+4+len(attr))
	binary.BigEndian.PutUint16(resp[0:2], bindingResp)
	binary.BigEndian.PutUint16(resp[2:4], uint16(4+len(attr)))
	binary.BigEndian.PutUint32(resp[4:8], magicCookie)
	copy(resp[8:20], req[8:20]) // transaction ID 原样回传
	binary.BigEndian.PutUint16(resp[20:22], attrXORAddr)
	binary.BigEndian.PutUint16(resp[22:24], uint16(len(attr)))
	copy(resp[24:], attr)
	return resp, true
}

// MappedAddr 解析 Binding Success Response 中的 XOR-MAPPED-ADDRESS（测试/客户端用）。
func MappedAddr(resp []byte) (*net.UDPAddr, error) {
	if len(resp) < headerLen {
		return nil, errors.New("stunlite: response too short")
	}
	if binary.BigEndian.Uint16(resp[0:2]) != bindingResp {
		return nil, errors.New("stunlite: not a binding success response")
	}
	if binary.BigEndian.Uint32(resp[4:8]) != magicCookie {
		return nil, errors.New("stunlite: bad magic cookie")
	}
	msgLen := int(binary.BigEndian.Uint16(resp[2:4]))
	end := headerLen + msgLen
	if msgLen%4 != 0 || end > len(resp) {
		return nil, errors.New("stunlite: bad message length")
	}

	off := headerLen
	for off+4 <= end {
		typ := binary.BigEndian.Uint16(resp[off : off+2])
		l := int(binary.BigEndian.Uint16(resp[off+2 : off+4]))
		off += 4
		if off+l > end {
			return nil, fmt.Errorf("stunlite: truncated attribute type=0x%04x", typ)
		}
		if typ == attrXORAddr {
			if l < 4 {
				return nil, errors.New("stunlite: short XOR-MAPPED-ADDRESS")
			}
			fam := resp[off+1]
			port := int(binary.BigEndian.Uint16(resp[off+2:off+4]) ^ uint16(magicCookie>>16))
			switch fam {
			case famIPv4:
				if l < 8 {
					return nil, errors.New("stunlite: short IPv4 XOR-MAPPED-ADDRESS")
				}
				b := make([]byte, 4)
				cookie := make([]byte, 4)
				binary.BigEndian.PutUint32(cookie, magicCookie)
				for i := 0; i < 4; i++ {
					b[i] = resp[off+4+i] ^ cookie[i]
				}
				return &net.UDPAddr{IP: net.IP(b), Port: port}, nil
			case famIPv6:
				if l < 20 {
					return nil, errors.New("stunlite: short IPv6 XOR-MAPPED-ADDRESS")
				}
				mask := make([]byte, 16)
				binary.BigEndian.PutUint32(mask[0:4], magicCookie)
				copy(mask[4:], resp[8:20])
				b := make([]byte, 16)
				for i := 0; i < 16; i++ {
					b[i] = resp[off+4+i] ^ mask[i]
				}
				return &net.UDPAddr{IP: net.IP(b), Port: port}, nil
			default:
				return nil, fmt.Errorf("stunlite: unknown address family %d", fam)
			}
		}
		// 属性值按 4 字节对齐（尾部 padding 不计入 length）
		off += l
		if pad := (4 - l%4) % 4; pad > 0 {
			off += pad
		}
	}
	return nil, errors.New("stunlite: XOR-MAPPED-ADDRESS not found")
}
