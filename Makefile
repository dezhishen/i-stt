SHELL := /bin/bash

# 生产默认：Vulkan 后端 + whispercpp 构建标签（DESIGN.md R2）
TAGS ?= whispercpp
GGML_VULKAN ?= ON
export GGML_VULKAN

VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
BIN := bin/stt
CLI := bin/sttctl

.PHONY: all build cli deps whisper silk test sdk-test fmt vet check run docker clean

all: build cli

# 拉取并编译 whisper.cpp 静态库（third_party/whisper.cpp/lib）
whisper:
	./scripts/build-whisper.sh

# 编译并安装 silk 解码器（需要写 /usr/local/bin，可能要 sudo）
silk:
	./scripts/build-silk.sh --prefix /usr/local/bin

deps: whisper

# 编译服务。注意必须有 whisper.cpp 静态库，否则链接失败。
build:
	mkdir -p bin
	CGO_ENABLED=1 go build -tags "$(TAGS)" -trimpath \
		-ldflags "-s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.built=$(DATE)" \
		-o $(BIN) ./cmd/stt
	@echo "==> $(BIN) 构建完成"

# 编译 CLI（纯 Go，从 SDK 构建，无 cgo 依赖）
cli:
	mkdir -p bin
	cd sdk/go && CGO_ENABLED=0 go build -trimpath \
		-ldflags "-s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)" \
		-o ../../$(CLI) ./cmd/sttctl
	@echo "==> $(CLI) 构建完成（$(VERSION)）"

install-cli: cli
	install -m 0755 $(CLI) /usr/local/bin/sttctl

# 无推理后端的构建（只用于跑 HTTP/词典单测，启动会显式失败）
build-nocgo:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -o bin/stt-nocgo ./cmd/stt

test:
	go test ./...

sdk-test:
	cd sdk/go && go test ./...

fmt:
	gofmt -l -w .
	cd sdk/go && gofmt -l -w .

vet:
	go vet ./...
	cd sdk/go && go vet ./...

check: fmt vet test sdk-test

run: build
	STT_BIND=127.0.0.1 STT_PORT=8788 ./$(BIN)

docker:
	docker build -t i-stt:latest .

clean:
	rm -rf bin
