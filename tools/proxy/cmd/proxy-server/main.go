// proxy-server 公网转发层：L7 HTTP 反代（可选 TLS 终结）+ GeoIP 地域分流
// + agent 隧道终结（mTLS + yamux 多路复用）。设计文档：../../design.md
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/computeflux/nodeproxy/internal/geo"
	"github.com/computeflux/nodeproxy/internal/proxyserver"
	"gopkg.in/yaml.v3"
)

func main() {
	configPath := flag.String("config", "server.yaml", "配置文件路径（yaml）")
	logLevel := flag.String("log-level", "info", "日志级别 debug|info|warn|error")
	flag.Parse()

	data, err := os.ReadFile(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read config:", err)
		os.Exit(1)
	}
	var cfg proxyserver.Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		fmt.Fprintln(os.Stderr, "parse config:", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLevel(*logLevel),
	}))

	// GeoIP 解析器按配置构建（生产 geoip2=GeoLite2；开发/测试可 cidr）
	resolver, err := geo.New(cfg.GeoIP)
	if err != nil {
		fmt.Fprintln(os.Stderr, "geo:", err)
		os.Exit(1)
	}
	defer resolver.Close()

	srv, err := proxyserver.New(cfg, resolver, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "proxy-server:", err)
		os.Exit(1)
	}
	logger.Info("proxy-server starting",
		"business", srv.BusinessAddr(),
		"business_extra", srv.ExtraAddrs(),
		"business_tls", cfg.BusinessTLS.Cert != "" || len(cfg.BusinessTLS.Certs) > 0,
		"tunnel", srv.TunnelAddr(),
		"tunnel_udp", srv.TunnelUDPAddr(),
		"forwards", srv.ForwardAddrs(),
		"public_addr", cfg.PublicAddr,
		"geo", resolver.String(),
		"nodes", len(cfg.Nodes),
		"policy", cfg.Policy.Fallback,
	)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := srv.Run(ctx); err != nil {
		logger.Error("run", "err", err)
		os.Exit(1)
	}
	logger.Info("proxy-server stopped")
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
