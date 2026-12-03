# sec-risk 常用命令。GOFLAGS/CGO 与 Dockerfile 保持一致。
BINARY := sec-risk
VERSION ?= dev
PKGS    := ./cmd/... ./mod/jinx/... ./mod/mcp/... ./mod/secRiskDatasource/...

.PHONY: build test test-race vet run docker compose clean

# 构建：注入版本号（与 Dockerfile 相同的 ldflags）
build:
	go build -trimpath -ldflags "-s -w -X 'github.com/juanjiTech/jframe/conf.SysVersion=$(VERSION)'" -o $(BINARY) .

# 单元测试（不访问外网；api/integration_test.go 需 SUYUAN_API_KEY 才会执行）
test:
	go test $(PKGS)

test-race:
	go test -race $(PKGS)

vet:
	go vet $(PKGS)

# 本地运行：需要 ./config.yaml（从 config.example.yaml 复制并填写 token 与 API key）
run:
	JIN_MODE=release go run . server -c config.yaml

docker:
	docker build --build-arg VERSION=$(VERSION) -t $(BINARY) .

compose:
	docker compose up -d

clean:
	rm -f $(BINARY) latest.log
