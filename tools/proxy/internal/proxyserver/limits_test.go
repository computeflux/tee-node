package proxyserver

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLimiterPerIPConcurrent(t *testing.T) {
	l := newLimiter(LimitsConfig{MaxConnsPerIP: 2})

	require.NoError(t, l.tryAccept("1.2.3.4"))
	require.NoError(t, l.tryAccept("1.2.3.4"))
	require.ErrorIs(t, l.tryAccept("1.2.3.4"), ErrLimitIPConns)

	// 其他 IP 不受影响
	require.NoError(t, l.tryAccept("5.6.7.8"))

	// 释放一个后可再进
	l.release("1.2.3.4")
	require.NoError(t, l.tryAccept("1.2.3.4"))
}

func TestLimiterPerIPRate(t *testing.T) {
	l := newLimiter(LimitsConfig{NewConnsPerIPPerSec: 2})

	require.NoError(t, l.tryAccept("1.2.3.4"))
	require.NoError(t, l.tryAccept("1.2.3.4"))
	require.ErrorIs(t, l.tryAccept("1.2.3.4"), ErrLimitIPRate)

	// 窗口滑动后可再进
	time.Sleep(1100 * time.Millisecond)
	require.NoError(t, l.tryAccept("1.2.3.4"))
}

func TestLimiterTotal(t *testing.T) {
	l := newLimiter(LimitsConfig{MaxConnsTotal: 1})
	require.NoError(t, l.tryAccept("1.2.3.4"))
	require.ErrorIs(t, l.tryAccept("5.6.7.8"), ErrLimitTotal)
	l.release("1.2.3.4")
	require.NoError(t, l.tryAccept("5.6.7.8"))
}

func TestLimiterReleaseCleansMap(t *testing.T) {
	l := newLimiter(LimitsConfig{MaxConnsPerIP: 10})
	require.NoError(t, l.tryAccept("1.2.3.4"))
	l.release("1.2.3.4")
	l.mu.Lock()
	_, exists := l.perIP["1.2.3.4"]
	l.mu.Unlock()
	require.False(t, exists)
}
