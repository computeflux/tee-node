package pipe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/libp2p/go-yamux/v5"
	"github.com/stretchr/testify/require"
)

// newPipePair 返回两对 net.Pipe 端点：(a1,a2) 与 (b1,b2)。
// Bidir(a2, b2) 拥有中间段；测试在 a1/b1 端驱动流量。
func newPipePair(t *testing.T) (a1, a2, b1, b2 net.Conn) {
	t.Helper()
	a1, a2 = net.Pipe()
	b1, b2 = net.Pipe()
	t.Cleanup(func() {
		a1.Close()
		a2.Close()
		b1.Close()
		b2.Close()
	})
	return
}

func TestBidirTransferBothDirections(t *testing.T) {
	a1, a2, b1, b2 := newPipePair(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resCh := make(chan Result, 1)
	go func() { resCh <- Bidir(ctx, a2, b2, 0) }()

	// a → b
	go func() { a1.Write([]byte("ping")) }()
	buf := make([]byte, 16)
	n, err := b1.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf[:n]))

	// b → a
	go func() { b1.Write([]byte("pong")) }()
	n, err = a1.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "pong", string(buf[:n]))

	// a 侧关闭 → Bidir 应收尾返回
	a1.Close()
	select {
	case res := <-resCh:
		require.Equal(t, int64(4), res.A2B)
		require.Equal(t, int64(4), res.B2A)
		require.False(t, res.Idle)
		require.NoError(t, res.Err)
	case <-time.After(3 * time.Second):
		t.Fatal("Bidir did not return after side close")
	}
}

func TestBidirIdleReap(t *testing.T) {
	a1, a2, b1, b2 := newPipePair(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resCh := make(chan Result, 1)
	start := time.Now()
	go func() { resCh <- Bidir(ctx, a2, b2, 300*time.Millisecond) }()

	// 无流量 → 应被 idle 收割
	select {
	case res := <-resCh:
		require.True(t, res.Idle)
		require.Less(t, time.Since(start), 3*time.Second)
	case <-time.After(3 * time.Second):
		t.Fatal("idle connection was not reaped")
	}
	_ = a1
	_ = b1
}

func TestBidirActivityRefreshesIdle(t *testing.T) {
	a1, a2, b1, b2 := newPipePair(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resCh := make(chan Result, 1)
	go func() { resCh <- Bidir(ctx, a2, b2, 800*time.Millisecond) }()

	// 每 200ms 打一次流量，远小于 idle 800ms → 不应被收割
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		buf := []byte("x")
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				a1.Write(buf)
				b1.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
				b1.Read(make([]byte, 1)) // 消费掉，保持双向活动
				b1.SetReadDeadline(time.Time{})
			}
		}
	}()

	time.Sleep(1500 * time.Millisecond) // > idle timeout，但有活动
	select {
	case res := <-resCh:
		t.Fatalf("connection reaped despite activity: %+v", res)
	default:
	}

	close(stop)
	cancel() // 收尾
	select {
	case <-resCh:
	case <-time.After(2 * time.Second):
		t.Fatal("Bidir did not return after ctx cancel")
	}
}

func TestBidirContextCancel(t *testing.T) {
	a1, a2, b1, b2 := newPipePair(t)
	_ = a1
	_ = b1

	ctx, cancel := context.WithCancel(context.Background())
	resCh := make(chan Result, 1)
	go func() { resCh <- Bidir(ctx, a2, b2, 0) }()

	cancel()
	select {
	case <-resCh:
	case <-time.After(2 * time.Second):
		t.Fatal("Bidir did not return after ctx cancel")
	}
}

func TestBenign(t *testing.T) {
	benignErrs := []error{
		io.EOF,
		io.ErrClosedPipe,
		net.ErrClosed,
		os.ErrClosed,
		context.Canceled,
		syscall.ECONNRESET,
		syscall.EPIPE,
		yamux.ErrStreamClosed,
		yamux.ErrSessionShutdown,
		yamux.ErrStreamReset,
		fmt.Errorf("wrapped: %w", syscall.ECONNRESET),
	}
	for _, err := range benignErrs {
		require.True(t, benign(err), "expected benign: %v", err)
	}
	require.False(t, benign(errors.New("boom")))
	require.False(t, benign(yamux.ErrTimeout))
}
