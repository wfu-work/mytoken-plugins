.DEFAULT_GOAL := help
ifeq ($(OS),Windows_NT)
SHELL := $(subst /libexec/git-core,/../bin/bash.exe,$(shell git --exec-path))
else
SHELL := /bin/bash
endif
override CGO_ENABLED := 0
export CGO_ENABLED
export GOTOOLCHAIN ?= go1.27.3
PLUGIN_TARGETS ?=
MARKET_DIST ?= $(CURDIR)/build/market
export MARKET_DIST
FULL ?= 0
export FULL

.PHONY: help gate review test test-sdk test-plugins plugins starter-plugins market-plan market-build market-check market-sign market-release fmt tidy

help: ## 列出构建、校验和发布命令
	@awk 'BEGIN { FS=":.*## " } /^[a-z-]+:.*## / { printf "  %-20s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

gate: review test test-sdk test-plugins ## 校验清单和签名索引，测试工具、SDK 和所有官方插件

review: ## 校验市场、投稿、签名快照与官方源码清单
	@go run . review
	@go run . review -registry submissions
	@go run . verify -dir . -index-only

test: ## 验证市场工具和打包工具
	@go vet ./... && go test -count=1 ./...

test-sdk: ## 验证独立 Go SDK
	@cd sdk/plugin-go && go vet ./... && go test -count=1 ./...

test-plugins: ## 逐个验证嵌套的 Go 模块
	@set -e; for dir in plugins/*/; do \
	  echo "[plugin] $$dir"; \
	  (cd "$$dir" && test -f go.mod && go vet ./... && go test -count=1 ./...); \
	done

plugins: ## 构建本机插件，设置 PLUGIN_TARGETS 可指定多个目标
	@bash scripts/release/package-plugins.sh --clean --targets "$(PLUGIN_TARGETS)"

starter-plugins: ## 仅构建三个离线插件供本地测试
	@bash scripts/release/package-plugins.sh --starter --clean --targets "$(PLUGIN_TARGETS)"

market-plan: ## 对照上一版签名索引预览构建、复用和移除项
	@bash scripts/release/publish-market.sh plan

market-build: review ## 增量构建六个平台的发行归档，FULL=1 强制全量构建
	@bash scripts/release/publish-market.sh build

market-check: ## 验证本机签名配置与公钥
	@bash scripts/release/publish-market.sh check

market-sign: ## 本地签名并验证已构建的归档，不上传
	@bash scripts/release/publish-market.sh sign

market-release: gate ## 构建、签名并发布到 GitHub Releases
	@bash scripts/release/publish-market.sh release "$(MARKET_TAG)"

fmt: ## 格式化工具、SDK 与插件
	@gofmt -s -w *.go tools sdk/plugin-go plugins

tidy: ## 整理所有模块依赖
	@set -e; for dir in . sdk/plugin-go plugins/*/; do (cd "$$dir" && go mod tidy); done
