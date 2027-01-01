# syntax=docker/dockerfile:1
# proxy-agent 小镜像：Go 静态二进制 + alpine（仅加 ca-certificates——外拨 mTLS/QUIC
# 需要系统 CA bundle；无 shell 工具链）。
# ⚠️ 以 root 运行（与栈内 tee-node/pccs 容器一致）：证书目录是宿主用户属主的
# 600 私钥 bind-mount，容器内非 root 用户读不了（permission denied）。
# 构建：./build-agent-image.sh（或手动 docker build -f Dockerfile --build-arg VERSION=<tag> .）

FROM golang:1.26-alpine AS build
WORKDIR /src
# 依赖先行（层缓存）：go.mod/go.sum 不变则不重复下载模块
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/proxy-agent ./cmd/proxy-agent

FROM alpine:3.20
RUN apk add --no-cache ca-certificates
ARG VERSION=dev
ENV NP_VERSION=${VERSION}
COPY --from=build /out/proxy-agent /usr/local/bin/proxy-agent
ENTRYPOINT ["proxy-agent"]