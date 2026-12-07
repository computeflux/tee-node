// Package pipe 提供盲隧道双向字节搬运（带 idle 收割）。
package pipe

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/libp2p/go-yamux/v5"
)

// Result 一次搬运的统计。
type Result struct {
	A2B  int64 // a→b 字节数
	B2A  int64 // b→a 字节数
	Err  error // 首个非良性错误（两侧都干净 EOF 时为 nil）
	Idle bool  // 是否由 idle 收割触发关闭
}

// Bidir 在 a、b 之间双向拷贝字节，直到任一侧结束
// （EOF / 错误 / idle 超时 / ctx 取消），随后关闭两侧。
//
// MVP 语义：任一侧结束即整体关闭（不做半关闭）——对 HTTP/1.1、
// WebSocket、SSE 场景足够（连接只以 close 结束）；半死连接
// （如对端掉线无 FIN）由 idleTimeout 收割。将来如需严格半关闭，
// 可经接口断言升级：yamux.Stream 与 net.TCPConn 均支持 CloseWrite。
func Bidir(ctx context.Context, a, b net.Conn, idleTimeout time.Duration) Result {
	var a2b, b2a atomic.Int64
	var lastAct atomic.Int64
	touch := func() { lastAct.Store(time.Now().UnixNano()) }
	touch()

	var closeOnce sync.Once
	idleFlag := atomic.Bool{}
	closeBoth := func() {
		closeOnce.Do(func() {
			a.Close()
			b.Close()
		})
	}

	var (
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(err error) {
		if benign(err) {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}

	copyDir := func(dst, src net.Conn, counter *atomic.Int64) {
		buf := make([]byte, 32*1024)
		for {
			n, rerr := src.Read(buf)
			if n > 0 {
				counter.Add(int64(n))
				touch()
				if _, werr := dst.Write(buf[:n]); werr != nil {
					recordErr(werr)
					return
				}
			}
			if rerr != nil {
				recordErr(rerr)
				return
			}
		}
	}

	copiesDone := make(chan struct{})
	watchdogDone := make(chan struct{})

	go func() {
		defer close(watchdogDone)
		interval := idleTimeout / 2
		if interval < time.Second {
			interval = time.Second
		}
		if interval > 5*time.Second {
			interval = 5 * time.Second
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				closeBoth()
				return
			case <-copiesDone:
				return
			case <-t.C:
				if idleTimeout > 0 && time.Now().UnixNano()-lastAct.Load() > int64(idleTimeout) {
					idleFlag.Store(true)
					closeBoth()
					return
				}
			}
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); copyDir(b, a, &a2b); closeBoth() }()
	go func() { defer wg.Done(); copyDir(a, b, &b2a); closeBoth() }()
	go func() { wg.Wait(); close(copiesDone) }()

	wg.Wait()
	closeBoth()
	<-watchdogDone

	errMu.Lock()
	res := Result{A2B: a2b.Load(), B2A: b2a.Load(), Err: firstErr, Idle: idleFlag.Load()}
	errMu.Unlock()
	return res
}

// benign 判定「连接对端/本端正常关闭或中止」类错误，不计入 Result.Err。
// 涵盖：TCP 正常关闭（net.ErrClosed）、net.Pipe（io.ErrClosedPipe）、
// yamux stream 生命周期（本地关闭/会话关闭/对端 reset），以及客户端
// 中途取消（RST→ECONNRESET / 写已断连接→EPIPE，浏览器取消下载等场景
// 极常见，不计为错误以免淡没真实故障；中止仍可通过字节数观察）。
func benign(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, yamux.ErrStreamClosed) ||
		errors.Is(err, yamux.ErrSessionShutdown) ||
		errors.Is(err, yamux.ErrStreamReset)
}
