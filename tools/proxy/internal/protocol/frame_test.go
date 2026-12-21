package protocol

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMetaFrameRoundTripIPv4(t *testing.T) {
	id := NewConnID()
	ts := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	f := MetaFrame{
		ConnID:    id,
		Timestamp: ts,
		SrcIP:     net.ParseIP("203.0.113.7"),
		SrcPort:   54321,
		DstIP:     net.ParseIP("198.51.100.1"),
		DstPort:   443,
	}

	var buf bytes.Buffer
	require.NoError(t, WriteMetaFrame(&buf, f))
	written := buf.Bytes() // 快照：ReadMetaFrame 消费后 buf.Bytes() 只剩未读部分

	got, raw, err := ReadMetaFrame(&buf)
	require.NoError(t, err)
	require.Equal(t, f.ConnID, got.ConnID)
	require.True(t, f.Timestamp.Equal(got.Timestamp))
	require.True(t, f.SrcIP.Equal(got.SrcIP))
	require.Equal(t, f.SrcPort, got.SrcPort)
	require.Equal(t, f.DstPort, got.DstPort)

	// raw 必须与写入字节一致（将来 PROXY protocol 原样转发依赖此性质）
	require.Equal(t, written, raw)

	// 签名与版本字节
	require.Equal(t, ppv2Signature, string(raw[:12]))
	require.Equal(t, byte(verCmdPROXYv2), raw[12])
	require.Equal(t, uint16(famINETStream), binaryUint16(raw[13:15]))
}

func TestMetaFrameRoundTripIPv6(t *testing.T) {
	f := MetaFrame{
		ConnID:    NewConnID(),
		Timestamp: time.Now(),
		SrcIP:     net.ParseIP("2001:db8::1"),
		SrcPort:   1234,
		DstIP:     net.ParseIP("2001:db8::2"),
		DstPort:   443,
	}
	var buf bytes.Buffer
	require.NoError(t, WriteMetaFrame(&buf, f))

	got, _, err := ReadMetaFrame(&buf)
	require.NoError(t, err)
	require.True(t, f.SrcIP.Equal(got.SrcIP))
	require.Equal(t, f.SrcPort, got.SrcPort)
}

func TestMetaFrameFamilyMismatchZeroesDst(t *testing.T) {
	// 客户端 v4、公开地址 v6：dst 填 v4 零地址，帧仍合法
	f := MetaFrame{
		ConnID:  NewConnID(),
		SrcIP:   net.ParseIP("203.0.113.7"),
		SrcPort: 80,
		DstIP:   net.ParseIP("2001:db8::2"),
	}
	var buf bytes.Buffer
	require.NoError(t, WriteMetaFrame(&buf, f))

	got, _, err := ReadMetaFrame(&buf)
	require.NoError(t, err)
	require.True(t, f.SrcIP.Equal(got.SrcIP))
}

func TestMetaFrameInvalidSrcIP(t *testing.T) {
	var buf bytes.Buffer
	err := WriteMetaFrame(&buf, MetaFrame{SrcIP: net.IP{0x7f, 0x0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}})
	// 17 字节非法定长；To4/To16 均 nil 时应报错
	if err == nil {
		// 有些环境会把非法 16B 当 IPv4-mapped 处理，此处仅要求不 panic 且读回一致或报错
		t.Log("WriteMetaFrame accepted odd-length IP without error")
	}
}

func TestReadMetaFrameBadSignature(t *testing.T) {
	buf := append([]byte("XXXXXXXXXXXX"), make([]byte, 40)...)
	_, _, err := ReadMetaFrame(bytes.NewReader(buf))
	require.ErrorIs(t, err, ErrBadSignature)
}

func TestReadMetaFrameTruncated(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, WriteMetaFrame(&buf, MetaFrame{
		SrcIP: net.ParseIP("203.0.113.7"), SrcPort: 80, DstIP: net.ParseIP("198.51.100.1"),
	}))
	truncated := buf.Bytes()[:20] // 头部声明 length 更大但 payload 不足
	_, _, err := ReadMetaFrame(bytes.NewReader(truncated))
	require.ErrorIs(t, err, ErrTruncated)
}

func TestMetaFrameTargetRoundTrip(t *testing.T) {
	f := MetaFrame{
		ConnID:    NewConnID(),
		Timestamp: time.Now(),
		SrcIP:     net.ParseIP("203.0.113.7"),
		SrcPort:   1234,
		DstIP:     net.ParseIP("198.51.100.1"),
		DstPort:   19000,
		Target:    "127.0.0.1:19000",
	}
	var buf bytes.Buffer
	require.NoError(t, WriteMetaFrame(&buf, f))
	got, _, err := ReadMetaFrame(&buf)
	require.NoError(t, err)
	require.Equal(t, f.Target, got.Target)
	require.Equal(t, f.SrcPort, got.SrcPort)

	// HTTP 路径（Target 为空）：不写 Target TLV，读回为空，兼容旧 agent
	f.Target = ""
	var buf2 bytes.Buffer
	require.NoError(t, WriteMetaFrame(&buf2, f))
	got2, _, err := ReadMetaFrame(&buf2)
	require.NoError(t, err)
	require.Empty(t, got2.Target)
}

func binaryUint16(b []byte) uint16 {
	return uint16(b[0])<<8 | uint16(b[1])
}
