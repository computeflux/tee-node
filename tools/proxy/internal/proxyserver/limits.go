package proxyserver

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrLimitTotal   = errors.New("global connection limit reached")
	ErrLimitIPConns = errors.New("per-IP concurrent connection limit reached")
	ErrLimitIPRate  = errors.New("per-IP new-connection rate limit reached")
)

type ipState struct {
	conns    int
	winStart time.Time
	winCount int
}

// limiter 入口防护：全局连接上限 + per-IP 并发/新建速率。
// 低流量场景用单 mutex + map 足够；per-IP 条目在连接归零时删除，
// 内存上界 = 活跃客户端 IP 数。
type limiter struct {
	mu        sync.Mutex
	perIP     map[string]*ipState
	total     atomic.Int64
	maxPerIP  int
	newPerSec int
	maxTotal  int
}

func newLimiter(cfg LimitsConfig) *limiter {
	return &limiter{
		perIP:     make(map[string]*ipState),
		maxPerIP:  cfg.MaxConnsPerIP,
		newPerSec: cfg.NewConnsPerIPPerSec,
		maxTotal:  cfg.MaxConnsTotal,
	}
}

func (l *limiter) tryAccept(ip string) error {
	if l.maxTotal > 0 && l.total.Load() >= int64(l.maxTotal) {
		return ErrLimitTotal
	}
	now := time.Now()
	l.mu.Lock()
	st := l.perIP[ip]
	if st == nil {
		st = &ipState{winStart: now}
		l.perIP[ip] = st
	}
	if l.maxPerIP > 0 && st.conns >= l.maxPerIP {
		l.mu.Unlock()
		return ErrLimitIPConns
	}
	if l.newPerSec > 0 {
		if now.Sub(st.winStart) >= time.Second {
			st.winStart = now
			st.winCount = 0
		}
		if st.winCount >= l.newPerSec {
			l.mu.Unlock()
			return ErrLimitIPRate
		}
		st.winCount++
	}
	st.conns++
	l.mu.Unlock()
	l.total.Add(1)
	return nil
}

func (l *limiter) release(ip string) {
	l.total.Add(-1)
	l.mu.Lock()
	if st := l.perIP[ip]; st != nil {
		st.conns--
		if st.conns <= 0 {
			delete(l.perIP, ip)
		}
	}
	l.mu.Unlock()
}
