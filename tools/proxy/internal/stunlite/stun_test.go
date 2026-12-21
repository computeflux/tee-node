package stunlite

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHandleRequestIPv4(t *testing.T) {
	req := NewBindingRequest()
	src := &net.UDPAddr{IP: net.ParseIP("203.0.113.7"), Port: 54321}

	resp, ok := HandleRequest(req, src)
	require.True(t, ok)
	require.Equal(t, req[8:20], resp[8:20], "transaction id 必须原样回传")

	mapped, err := MappedAddr(resp)
	require.NoError(t, err)
	require.Equal(t, 54321, mapped.Port)
	require.True(t, mapped.IP.Equal(src.IP), "mapped=%v want=%v", mapped.IP, src.IP)

	// 非 Binding Request / 截断包 / 错 magic 一律拒绝
	_, ok = HandleRequest([]byte("short"), src)
	require.False(t, ok)
	bad := NewBindingRequest()
	bad[0] = 0x09
	_, ok = HandleRequest(bad, src)
	require.False(t, ok)
	badCookie := NewBindingRequest()
	badCookie[7] ^= 0xff
	_, ok = HandleRequest(badCookie, src)
	require.False(t, ok)
}

func TestHandleRequestIPv6(t *testing.T) {
	req := NewBindingRequest()
	src := &net.UDPAddr{IP: net.ParseIP("2001:db8::42"), Port: 40000}

	resp, ok := HandleRequest(req, src)
	require.True(t, ok)
	mapped, err := MappedAddr(resp)
	require.NoError(t, err)
	require.Equal(t, 40000, mapped.Port)
	require.True(t, mapped.IP.Equal(src.IP), "mapped=%v want=%v", mapped.IP, src.IP)
}
