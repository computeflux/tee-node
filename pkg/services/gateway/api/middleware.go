package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/computeflux/tee-provider/pkg/services/gateway/api/protocol"
)

// ctxRequestID 保存 RequestIDMiddleware 生成的请求 ID，供错误日志关联。
const ctxRequestID contextKey = "gateway_request_id"

// ── Panic Recovery ───────────────────────────────────────

func RecoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				GATEWAYLOG().Printf("[PANIC] %s %s: %v\n%s", r.Method, r.URL.Path, err, debug.Stack())
				// 不将 panic 详情泄露给客户端，返回通用 500
				writeProtocolError(w, r, http.StatusInternalServerError,
					"internal server error", "server_error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" {
			b := make([]byte, 4)
			rand.Read(b)
			id = fmt.Sprintf("%d-%x", time.Now().UnixNano(), b)
		}
		w.Header().Set("X-Request-Id", id)
		r = r.WithContext(context.WithValue(r.Context(), ctxRequestID, id))
		next.ServeHTTP(w, r)
	})
}

// ── Logger ────────────────────────────────────────────────

func LoggerMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := &responseWriter{ResponseWriter: w, statusCode: 200}
		next.ServeHTTP(ww, r)
		elapsed := time.Since(start)
		GATEWAYLOG().Printf("[HTTP] %s %s | %d | %v | %s",
			r.Method, r.URL.Path, ww.statusCode, elapsed, r.RemoteAddr)
	})
}

type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// Unwrap 让 http.ResponseController 能穿透包装层找到底层 ResponseWriter。
// 没有它，HandleRelay 里为长流式响应清除 per-request 写超时的
// NewResponseController(...).SetWriteDeadline(time.Time{}) 会返回 ErrNotSupported
// 而静默失效，长流（> 全局 WriteTimeout）会被服务端强制掐断。
func (rw *responseWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}

// Flush 实现 http.Flusher，支持 SSE 流式响应。
func (rw *responseWriter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// ── GZip Decode ──────────────────────────────────────────

func GzipDecodeMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Encoding") == "gzip" {
			gr, err := gzip.NewReader(r.Body)
			if err != nil {
				GATEWAYLOG().Printf("[GATEWAY] gzip decode failed | method=%s | path=%s | remote=%s | req_id=%s | err=%v",
					r.Method, r.URL.Path, r.RemoteAddr, requestIDFrom(r), err)
				writeProtocolError(w, r, http.StatusBadRequest, "invalid gzip body", "invalid_request")
				return
			}
			defer gr.Close()
			r.Body = io.NopCloser(gr)
		}
		next.ServeHTTP(w, r)
	})
}

// ── In-Memory Rate Limiter ───────────────────────────────

type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string][]time.Time
}

var limiter = &rateLimiter{buckets: make(map[string][]time.Time)}

func (rl *rateLimiter) allow(key string, maxReq int, duration time.Duration) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	now := time.Now()
	window := now.Add(-duration)
	bucket := rl.buckets[key]

	// 清理过期
	filtered := make([]time.Time, 0, len(bucket))
	for _, t := range bucket {
		if t.After(window) {
			filtered = append(filtered, t)
		}
	}

	if len(filtered) >= maxReq {
		rl.buckets[key] = filtered
		return false
	}

	filtered = append(filtered, now)
	rl.buckets[key] = filtered
	return true
}

func RateLimitMiddleware(maxReq int, duration time.Duration) func(http.Handler) http.Handler {
	if maxReq <= 0 {
		return func(next http.Handler) http.Handler { return next }
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.RemoteAddr
			if !limiter.allow(key, maxReq, duration) {
				writeProtocolError(w, r, http.StatusTooManyRequests, "rate limit exceeded", "rate_limit")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ── Cache Control ────────────────────────────────────────

func CacheMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Header().Set("Cache-Control", "no-cache")
		} else {
			w.Header().Set("Cache-Control", "max-age=604800")
		}
		next.ServeHTTP(w, r)
	})
}

// ── Provider Monitor ──────────────────────────────────────

type providerMetric struct {
	recent []bool // true=success, false=fail
}

var (
	providerMetrics   = make(map[uint64]*providerMetric)
	providerMetricsMu sync.Mutex
)

func EmitProviderMetric(providerID uint64, success bool) {
	providerMetricsMu.Lock()
	defer providerMetricsMu.Unlock()

	m, ok := providerMetrics[providerID]
	if !ok {
		m = &providerMetric{}
		providerMetrics[providerID] = m
	}

	queueSize := 100
	if len(m.recent) >= queueSize {
		m.recent = m.recent[1:]
	}
	m.recent = append(m.recent, success)

	// 监控低成功率 provider（只记录日志，不修改本地 DB；Provider 状态由合约管理）
	threshold := 0.3
	if len(m.recent) >= queueSize {
		successCount := 0
		for _, s := range m.recent {
			if s {
				successCount++
			}
		}
		rate := float64(successCount) / float64(len(m.recent))
		if rate < threshold {
			GATEWAYLOG().Printf("[MONITOR] provider %d success rate %.2f < %.2f, alerting",
				providerID, rate, threshold)
			m.recent = nil
		}
	}
}

// ── JSON helpers ─────────────────────────────────────────

func writeError(w http.ResponseWriter, code int, msg, typ string) {
	writeErrorWithCode(w, code, msg, typ, "")
}

// writeErrorWithCode 写 OpenAI 风格错误 JSON；errorCode 非空时写入 error.code
// （OpenAI 错误对象的标准字段），为空时保持原有两字段形态不变。
func writeErrorWithCode(w http.ResponseWriter, code int, msg, typ, errorCode string) {
	errObj := map[string]string{"message": msg, "type": typ}
	if errorCode != "" {
		errObj["code"] = errorCode
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{
		"error": errObj,
	})
}

// writeProtocolError 根据入口协议返回对应格式的错误响应。
func writeProtocolError(w http.ResponseWriter, r *http.Request, code int, msg, typ string) {
	writeProtocolErrorWithCode(w, r, code, msg, typ, "")
}

// writeProtocolErrorWithCode 按入口协议写错误响应，并携带专用错误码（QA-R3）。
//   - OpenAI 入口：写入 error.code（OpenAI 错误对象的标准字段）；
//   - Anthropic 入口：错误对象无 code 字段，为不破坏其固定结构，
//     将 [code] 前缀拼入 message，保留机器可读信号。
//
// errorCode 为空时与 writeProtocolError 完全一致。
func writeProtocolErrorWithCode(w http.ResponseWriter, r *http.Request, code int, msg, typ, errorCode string) {
	logGatewayError(w, r, code, msg, typ, errorCode)
	if protocol.IsAnthropic(protocol.FromContext(r)) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		outMsg := msg
		if errorCode != "" {
			outMsg = "[" + errorCode + "] " + msg
		}
		w.Write(protocol.AnthropicErrorResponse(outMsg, typ))
		return
	}
	writeErrorWithCode(w, code, msg, typ, errorCode)
}

// requestIDFrom 返回 RequestIDMiddleware 写入的请求 ID（上下文优先，其次请求头）。
func requestIDFrom(r *http.Request) string {
	if r == nil {
		return ""
	}
	if id, ok := r.Context().Value(ctxRequestID).(string); ok && id != "" {
		return id
	}
	return r.Header.Get("X-Request-Id")
}

// logGatewayError 记录所有错误响应的详细信息。
// 注意：只记录错误元信息与消息，不记录请求体/Authorization，避免泄露密钥与 prompt。
func logGatewayError(w http.ResponseWriter, r *http.Request, code int, msg, typ, errorCode string) {
	if GATEWAYLOG() == nil {
		return
	}
	reqID := ""
	if w != nil {
		reqID = w.Header().Get("X-Request-Id")
	}
	if reqID == "" {
		reqID = requestIDFrom(r)
	}
	method, path, remote, model, protoName := "", "", "", "", ""
	if r != nil {
		method = r.Method
		path = r.URL.Path
		remote = r.RemoteAddr
		model = GetModelNameFromContext(r)
		protoName = string(protocol.FromContext(r))
	}
	GATEWAYLOG().Printf("[ERROR] [gateway] error response | status=%d | type=%s | code=%s | msg=%q | method=%s | path=%s | remote=%s | req_id=%s | model=%s | proto=%s",
		code, typ, errorCode, truncateLogString(msg, 2048), method, path, remote, reqID, model, protoName)
}

// truncateLogString 截断过长的错误消息，避免异常响应撑爆单行日志。
func truncateLogString(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + fmt.Sprintf("...[truncated %d bytes]", len(s))
}

func readRequestBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewBuffer(body))
	return body, nil
}

func init() {
	// 预留：若后续需要在 init 中注册全局中间件顺序，可在此扩展
}
