# 构建阶段：go.mod 要求 go 1.24+。
FROM golang:1.24 AS builder

ARG GOPROXY
ARG VERSION=dev
# GOPROXY 为 Go 默认值；内网构建时传入 --build-arg GOPROXY=https://goproxy.baidu-int.com,direct
ENV GOPROXY=${GOPROXY:-https://proxy.golang.org,direct} CGO_ENABLED=0

COPY . /build
WORKDIR /build

RUN go build -trimpath -ldflags "-s -w -extldflags '-static' -X 'github.com/juanjiTech/jframe/conf.SysVersion=${VERSION}'" -o sec-risk .

# 运行阶段：alpine，以非 root 用户运行。
# 时区数据与 CA 证书直接从构建阶段复制，运行阶段不需要 apk 联网（内网访问不到 dl-cdn.alpinelinux.org）。
FROM alpine:3.21

RUN adduser -D -u 10001 sec-risk \
    && mkdir -p /Serve/config \
    && chown -R sec-risk:sec-risk /Serve

COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

WORKDIR /Serve
COPY --from=builder --chown=sec-risk:sec-risk /build/sec-risk /Serve/sec-risk

# 上海时区；关闭 jin 的路由调试输出；配置目录由 docker-compose 挂载到 /Serve/config
ENV TZ=Asia/Shanghai JIN_MODE=release
EXPOSE 8080

USER sec-risk
ENTRYPOINT ["/Serve/sec-risk", "server", "-c", "/Serve/config/config.yaml"]
