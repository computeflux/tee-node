// Package tunnelx 抽象 agent↔proxy-server 的多路复用隧道 Session，
// 让上层（registry / 业务口 dialTunnel / forward 盲转发 / proxyagent 数据面）
// 与具体承载传输解耦。两种可互换实现：
//
//   - TCP + mTLS + yamux（WrapYamux）——既有默认信道；
//   - QUIC over UDP + mTLS（WrapQUIC，quic-go）——原生多路复用、无跨流
//     队头阻塞，适合弱网/国际链路延迟对比测试。
//
// 信道选择是配置：agent 侧由 NP_SERVER_URLS 的 scheme 决定
// （"host:port" = TCP；"quic://" / "udp://" = QUIC）；server 侧可同时监听
// 两种信道（server.yaml tunnel_listen=TCP + tunnel_udp_listen=UDP），
// 两种 agent 可混跑（同一 registry，按节点各自信道转发）。
//
// 控制面/数据面帧协议（internal/protocol）在两种信道上完全一致：
// session 的第一条双向流为控制流（register/ack/heartbeat），其余流为
// 「元数据帧 + HTTP/1.1」或 raw 盲管道。
package tunnelx

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/libp2p/go-yamux/v5"
	"github.com/quic-go/quic-go"
)

// ALPN QUIC 隧道的 TLS ALPN 协议标识（agent 与 server 必须一致；quic-go 要求显式设置）。
const ALPN = "nodeproxy-tunnel/1"

// Session 一条已建立的复用隧道会话。
type Session interface {
	// OpenStream 打开一条双向流；ctx 控制打开超时。返回的 net.Conn 支持
	// SetDeadline 等期限操作（注册确认等控制面消息依赖）。
	OpenStream(ctx context.Context) (net.Conn, error)
	// AcceptStream 接受对端打开的双向流；阻塞直到有流或会话结束。
	AcceptStream() (net.Conn, error)
	// IsClosed 会话是否已结束（registry 健康判定 / watchdog）。
	IsClosed() bool
	// Close 幂等关闭会话（含底层连接）。
	Close() error
	// Closed 返回会话结束时关闭的 channel（select 等待会话终止）。
	Closed() <-chan struct{}
	// Transport 信道名（"tcp" / "quic"，日志与审计标识）。
	Transport() string
}

// RegisterWindowSetter Session 可选实现：设置/清除「注册窗口」底层读期限，
// 防「连接已建立但始终不开控制流」的挂死占用 goroutine/fd。
// server 在接受控制流前 SetRegisterWindow(registerTimeout)，拿到控制流后清零。
type RegisterWindowSetter interface {
	// SetRegisterWindow d>0 从当前时刻起生效；d<=0 清除期限。
	SetRegisterWindow(d time.Duration)
}

// DefaultQUICConfig server 监听与 agent 拨号共用的 QUIC 参数（改一处即两端同改）：
//   - KeepAlivePeriod 10s / MaxIdleTimeout 30s：对齐 yamux 的 keepalive 10s +
//     写停滞容忍 30s；空闲连接靠 PING/PONG 保活，真死对端 30s 内回收。
//   - 单流接收窗口上限 1MB：对齐 yamux MaxStreamWindowSize=1MB 的防
//     bufferbloat 策略（国际链路在途数据限制）；初始 512KB 为 quic-go 默认。
func DefaultQUICConfig() *quic.Config {
	return &quic.Config{
		KeepAlivePeriod:            10 * time.Second,
		MaxIdleTimeout:             30 * time.Second,
		InitialStreamReceiveWindow: 512 * 1024,
		MaxStreamReceiveWindow:     1024 * 1024,
	}
}

// -------------------------------------------------
// TCP + yamux（既有默认信道）
// -------------------------------------------------

type yamuxSession struct {
	sess *yamux.Session
	base net.Conn // yamux 之下的 TLS 连接（SetRegisterWindow 用；可为 nil）
}

// WrapYamux 包装 yamux session。base 为承载它的底层连接（server 侧传 mTLS
// conn 以支持注册窗口期限）；agent 侧或无需期限时传 nil。
func WrapYamux(s *yamux.Session, base net.Conn) Session {
	return &yamuxSession{sess: s, base: base}
}

func (y *yamuxSession) OpenStream(ctx context.Context) (net.Conn, error) {
	st, err := y.sess.OpenStream(ctx)
	if err != nil {
		return nil, err
	}
	return st, nil
}

func (y *yamuxSession) AcceptStream() (net.Conn, error) {
	st, err := y.sess.AcceptStream()
	if err != nil {
		return nil, err
	}
	return st, nil
}

func (y *yamuxSession) SetRegisterWindow(d time.Duration) {
	if y.base == nil {
		return
	}
	if d <= 0 {
		_ = y.base.SetReadDeadline(time.Time{})
		return
	}
	_ = y.base.SetReadDeadline(time.Now().Add(d))
}

func (y *yamuxSession) IsClosed() bool          { return y.sess.IsClosed() }
func (y *yamuxSession) Close() error            { return y.sess.Close() }
func (y *yamuxSession) Closed() <-chan struct{} { return y.sess.CloseChan() }
func (y *yamuxSession) Transport() string       { return "tcp" }

// -------------------------------------------------
// QUIC / UDP（新增信道）
// -------------------------------------------------

type quicSession struct {
	conn *quic.Conn

	mu           sync.Mutex
	acceptCtx    context.Context    // AcceptStream 用的 ctx；默认跟随连接生命周期，SetRegisterWindow 临时收紧
	cancelAccept context.CancelFunc // 临时期限 ctx 的 cancel（清除窗口时释放，防泄漏）
}

// WrapQUIC 包装 quic-go 连接（server accept 与 client dial 两端同一包装）。
func WrapQUIC(c *quic.Conn) Session {
	return &quicSession{conn: c, acceptCtx: c.Context()}
}

func (q *quicSession) OpenStream(ctx context.Context) (net.Conn, error) {
	st, err := q.conn.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	return newQUICConn(st, q.conn), nil
}

func (q *quicSession) AcceptStream() (net.Conn, error) {
	q.mu.Lock()
	ctx := q.acceptCtx
	q.mu.Unlock()
	st, err := q.conn.AcceptStream(ctx)
	if err != nil {
		return nil, err
	}
	return newQUICConn(st, q.conn), nil
}

// SetRegisterWindow 实现 RegisterWindowSetter：d>0 时给「下一次 accept」
// 挂临时期限 ctx（到期未开控制流 → AcceptStream 报错 → handler 回收连接）；
// d<=0 恢复跟随连接生命周期。期限 ctx 由 timer/连接取消自动释放，无需保存 cancel。
func (q *quicSession) SetRegisterWindow(d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.cancelAccept != nil {
		q.cancelAccept()
		q.cancelAccept = nil
	}
	if d <= 0 {
		q.acceptCtx = q.conn.Context()
		return
	}
	q.acceptCtx, q.cancelAccept = context.WithTimeout(q.conn.Context(), d)
}

func (q *quicSession) IsClosed() bool {
	select {
	case <-q.conn.Context().Done():
		return true
	default:
		return false
	}
}

func (q *quicSession) Close() error {
	// quic-go 无普通 Close()：CloseWithError 阻塞到连接真正关闭，放异步避免调用方卡住；
	// 重复调用安全（内部 CAS + ctx.Done 立即返回）。
	go func() { _ = q.conn.CloseWithError(0, "tunnel closed") }()
	return nil
}

func (q *quicSession) Closed() <-chan struct{} { return q.conn.Context().Done() }
func (q *quicSession) Transport() string       { return "quic" }

// streamDoneCode 完全关闭流时 RESET_STREAM 携带的错误码（非 HTTP/3 语境，
// 码值无协议含义，仅作区分）。
const streamDoneCode quic.StreamErrorCode = 1

// quicConn 把 *quic.Stream 适配成 net.Conn：Stream 缺 LocalAddr/RemoteAddr，
// 用所属连接的地址补齐（流级地址在 QUIC 里本就是端点地址）。
type quicConn struct {
	*quic.Stream
	local, remote net.Addr
}

func newQUICConn(st *quic.Stream, c *quic.Conn) *quicConn {
	return &quicConn{Stream: st, local: c.LocalAddr(), remote: c.RemoteAddr()}
}

func (c *quicConn) LocalAddr() net.Addr  { return c.local }
func (c *quicConn) RemoteAddr() net.Addr { return c.remote }

// Close 完全关闭流（双向）并归还流额度。net.Conn/TCP/yamux 的 Close 语义是
// 双向全关，但 quic-go 的 Stream.Close() 只关写方向（发 FIN）；读方向不收尾
// 会导致：① 流永不「完成」→ 对端不获 MAX_STREAMS 额度回补，长连接跑久了
// 并发流预算耗尽、OpenStreamSync 全部超时（2026-12-31 test-api 502 事故根因：
// 客户端流式中途断开后 server 只发 FIN，agent 侧响应写被流控窗口永久卡住）；
// ② 对端在途写无人消费 → 永久阻塞泄漏 goroutine。故 Close 后补 CancelRead
// 发 RESET_STREAM：双向彻底终止、立即解锁对端在途写、两端各自归还额度。
// 幂等：重复 Close/CancelRead 均为安全 no-op（quic-go 内部去重）。
func (c *quicConn) Close() error {
	err := c.Stream.Close() // 写方向 FIN：告知对端本端已写完
	c.Stream.CancelRead(streamDoneCode)
	return err
}
