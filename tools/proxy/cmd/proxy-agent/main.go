// proxy-agent 节点 sidecar：外拨 proxy-server（mTLS），把隧道连接盲转到
// 本机 tee-node。对 tee-node 零改动、零入站端口。设计文档：../../design.md
//
// 配置全部走 NP_* 环境变量（与 tee-node 风格一致），见 configs/agent.env.example。
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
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
		ServerURLs:         splitCSV(envStr("NP_SERVER_URLS", "")),
		NodeID:             envStr("NP_NODE_ID", ""),
		LocalTarget:        envStr("NP_LOCAL_TARGET", ""),
		CertFile:           envStr("NP_CERT", ""),
		KeyFile:            envStr("NP_KEY", ""),
		CAFile:             envStr("NP_CA", ""),
		Version:            envStr("NP_VERSION", "dev"),
		ForwardProxyHeader: envBool("NP_FORWARD_PROXY_HEADER", false),
		HeartbeatInterval:  envDur("NP_HEARTBEAT", 15*time.Second),
		IdleTimeout:        envDur("NP_IDLE_TIMEOUT", 10*time.Minute),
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

func envBool(key string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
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
