// Package protocol 定义 nodeproxy（公网转发层）与 agent（节点 sidecar）
// 之间的控制面与数据面协议。设计文档见 ../../design.md。
//
// 数据面（L7，协议 v2）：每条客户端请求对应一条 yamux stream，stream 头部先写一个
// PROXY protocol v2 兼容的元数据帧（真实客户端地址 + connID + 时间戳），
// 之后是 HTTP/1.1 报文（server 侧 ReverseProxy → agent 侧 ReverseProxy → 明文
// HTTP 回源）。agent 读帧仅用于审计日志；帧格式遵循 PPv2 规范：未知 TLV 会被
// 规范解析器跳过，将来 tee-node 若支持 PROXY protocol，可把原始帧直接写入
// 节点连接而无需改协议。
//
// 控制面：agent 在 session 上打开的第一条 stream 固定为控制流，
// 用 length-prefixed JSON（同 localtunnel 握手模式）承载
// register / ack / heartbeat / error 消息。
package protocol

import (
	crand "crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// ProtoVersion 协议版本；注册时不匹配直接拒绝。
// v2：业务口从 L4 盲管道升级为 L7——数据流 = 元数据帧 + HTTP/1.1
// （server 侧 ReverseProxy → 隧道 → agent 侧 ReverseProxy → 明文 HTTP 回源）。
// v1 agent（盲管道语义）与 v2 server 数据面不兼容，注册一律拒绝，防止混部。
const ProtoVersion = 2

const (
	ppv2Signature  = "\x0D\x0A\x0D\x0A\x00\x0D\x0A\x51\x55\x49\x54\x0A" // PPv2 固定签名（12 字节）
	verCmdPROXYv2  = 0x21                                               // version=2, command=PROXY
	famINETStream  = 0x11                                               // TCP over IPv4
	famINET6Stream = 0x21                                               // TCP over IPv6

	// 自定义 TLV 类型（私有段）。PPv2 规范解析器会跳过未知 TLV，
	// 故与未来 tee-node 的 PROXY protocol 支持前向兼容。
	tlvConnID    = 0xE0
	tlvTimestamp = 0xE1
	// tlvTarget：可选，非空表示该 stream 是 raw TCP 转发（而非 HTTP/1.1），
	// 值为 agent 侧要拨的节点本机目标 host:port（经鉴权隧道，仅允许回环/白名单）。
	tlvTarget = 0xE2

	// maxMetaPayload 对「地址 + TLV」的合理性上限（IPv4=16B / IPv6=36B + 少量 TLV）。
	maxMetaPayload = 512
)

var (
	ErrBadSignature = errors.New("protocol: bad PPv2 signature")
	ErrBadVerCmd    = errors.New("protocol: unexpected version/command byte")
	ErrBadFamily    = errors.New("protocol: unsupported address family")
	ErrTruncated    = errors.New("protocol: truncated frame")
)

// NewConnID 生成随机 16 字节连接级唯一 ID（三段审计日志对账用）。
func NewConnID() [16]byte {
	var id [16]byte
	crand.Read(id[:])
	return id
}

// MetaFrame 元数据帧：真实客户端地址 + 路由/审计信息。
type MetaFrame struct {
	ConnID    [16]byte
	Timestamp time.Time // TLV 缺失时为零值
	SrcIP     net.IP    // 真实客户端 IP
	SrcPort   uint16
	DstIP     net.IP // 公开入口（参考信息，审计链以 src 为准）
	DstPort   uint16
	// Target 仅 raw TCP 端口转发流设置（非空 → agent 走盲转发而非 HTTP）。
	Target string
}

// WriteMetaFrame 写入元数据帧。
// PPv2 要求 src/dst 地址同族；族不一致（如客户端 v4、公开地址 v6）时
// dst 填 src 同族的零地址——dst 仅为参考信息。
func WriteMetaFrame(w io.Writer, f MetaFrame) error {
	var fam uint16
	var srcAddr []byte
	if v4 := f.SrcIP.To4(); v4 != nil {
		fam, srcAddr = famINETStream, v4
	} else if v6 := f.SrcIP.To16(); v6 != nil {
		fam, srcAddr = famINET6Stream, v6
	} else {
		return fmt.Errorf("protocol: invalid source ip %v", f.SrcIP)
	}

	dstAddr := make([]byte, len(srcAddr))
	if len(srcAddr) == 4 {
		if d := f.DstIP.To4(); d != nil {
			copy(dstAddr, d)
		}
	} else if d := f.DstIP.To16(); d != nil {
		copy(dstAddr, d)
	}

	var ts uint64
	if !f.Timestamp.IsZero() {
		ts = uint64(f.Timestamp.UnixNano())
	}

	payload := make([]byte, 0, 2*len(srcAddr)+4+3+16+3+8)
	payload = append(payload, srcAddr...)
	payload = append(payload, dstAddr...)
	payload = binary.BigEndian.AppendUint16(payload, f.SrcPort)
	payload = binary.BigEndian.AppendUint16(payload, f.DstPort)
	payload = append(payload, tlvConnID, 0, 16)
	payload = append(payload, f.ConnID[:]...)
	payload = append(payload, tlvTimestamp, 0, 8)
	payload = binary.BigEndian.AppendUint64(payload, ts)
	if f.Target != "" {
		t := []byte(f.Target)
		if len(t) > maxMetaPayload {
			return fmt.Errorf("protocol: target too large: %d", len(t))
		}
		payload = append(payload, tlvTarget)
		payload = binary.BigEndian.AppendUint16(payload, uint16(len(t)))
		payload = append(payload, t...)
	}

	if len(payload) > maxMetaPayload {
		return fmt.Errorf("protocol: meta payload too large: %d", len(payload))
	}

	buf := make([]byte, 0, 17+len(payload))
	buf = append(buf, ppv2Signature...)
	buf = append(buf, verCmdPROXYv2)
	buf = binary.BigEndian.AppendUint16(buf, fam)
	buf = binary.BigEndian.AppendUint16(buf, uint16(len(payload)))
	buf = append(buf, payload...)

	_, err := w.Write(buf)
	return err
}

// ReadMetaFrame 读取元数据帧。返回值还包括原始帧字节（raw），
// 供将来 tee-node 支持 PROXY protocol 时原样转发给目标（L7 下 agent
// 仅读帧做审计，不使用 raw）。
func ReadMetaFrame(r io.Reader) (*MetaFrame, []byte, error) {
	var head [17]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, nil, ErrTruncated
		}
		return nil, nil, err
	}
	if string(head[:12]) != ppv2Signature {
		return nil, nil, ErrBadSignature
	}
	if head[12] != verCmdPROXYv2 {
		return nil, nil, ErrBadVerCmd
	}
	fam := binary.BigEndian.Uint16(head[13:15])
	length := int(binary.BigEndian.Uint16(head[15:17]))
	if length > maxMetaPayload {
		return nil, nil, fmt.Errorf("protocol: meta payload too large: %d", length)
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, nil, ErrTruncated
	}

	raw := make([]byte, 0, 17+length)
	raw = append(raw, head[:]...)
	raw = append(raw, payload...)

	var addrLen int
	switch fam {
	case famINETStream:
		addrLen = 4
	case famINET6Stream:
		addrLen = 16
	default:
		return nil, nil, ErrBadFamily
	}
	if len(payload) < 2*addrLen+4 {
		return nil, nil, ErrTruncated
	}

	f := &MetaFrame{}
	off := 0
	f.SrcIP = net.IP(payload[off : off+addrLen])
	off += addrLen
	off += addrLen // dst 仅参考，不单独解析
	f.SrcPort = binary.BigEndian.Uint16(payload[off : off+2])
	off += 2
	f.DstPort = binary.BigEndian.Uint16(payload[off : off+2])
	off += 2

	// TLV 循环：未知类型按 PPv2 规范跳过。
	for off < len(payload) {
		if off+3 > len(payload) {
			return nil, nil, ErrTruncated
		}
		t := payload[off]
		l := int(binary.BigEndian.Uint16(payload[off+1 : off+3]))
		off += 3
		if off+l > len(payload) {
			return nil, nil, ErrTruncated
		}
		v := payload[off : off+l]
		off += l
		switch t {
		case tlvConnID:
			if l == len(f.ConnID) {
				copy(f.ConnID[:], v)
			}
		case tlvTimestamp:
			if l == 8 {
				f.Timestamp = time.Unix(0, int64(binary.BigEndian.Uint64(v)))
			}
		case tlvTarget:
			f.Target = string(v)
		}
	}
	return f, raw, nil
}
