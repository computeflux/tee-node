// proxy-agent 节点 sidecar：外拨 proxy-server（mTLS），把隧道里的 L7 请求
// 经连接池回源到本机 tee-node（明文 HTTP）。对 tee-node 零改动、零入站端口。
// 设计文档：../../design.md
//
// 配置全部走 NP_* 环境变量（与 tee-node 风格一致），见 configs/agent.env.example。
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/computeflux/nodeproxy/internal/proxyagent"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLevel(envStr("NP_LOG_LEVEL", "info")),
	}))

	cfg := proxyagent.Config{
		ServerURLs:        splitCSV(envStr("NP_SERVER_URLS", "")),
		NodeID:            envStr("NP_NODE_ID", ""),
		LocalTarget:       envStr("NP_LOCAL_TARGET", ""),
		CertFile:          envStr("NP_CERT", ""),
		KeyFile:           envStr("NP_KEY", ""),
		CAFile:            envStr("NP_CA", ""),
		Version:           envStr("NP_VERSION", "dev"),
		HeartbeatInterval: envDur("NP_HEARTBEAT", 15*time.Second),
		IdleTimeout:       envDur("NP_IDLE_TIMEOUT", 10*time.Minute),

		// 统计端点（GET /stats JSON，供 loader 面板 Agent 页）；空 = 关闭零暴露。
		StatsAddr: envStr("NP_STATS_ADDR", ""),

		// 默认允许 127.0.0.1:19000（local_tunnel）；其他非回环目标需显式配置。
		AllowedForwardTargets: splitCSV(envStr("NP_FORWARD_TARGETS", "127.0.0.1:19000")),
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := proxyagent.Run(ctx, cfg, logger); err != nil {
		logger.Error("agent exited", "err", err)
		os.Exit(1)
	}
	logger.Info("proxy-agent stopped")
}

func envStr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envDur(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
