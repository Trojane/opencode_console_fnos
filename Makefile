# opencode 控制台（飞牛 FPK）构建入口
#
# 这是唯一入口：CI、发布、本地开发都走这里，别直接调 tools/build.py。
# tools/build.py 是跨平台实现（Windows / Linux / macOS 都能跑），Makefile 只是
# 把它按常见任务包一层，并补上 tools/build.py 里没有的 test / check / clean。
#
#   make                 构建 x86 包（默认，也是唯一对外发布的架构）
#   make test            后端 + 前端测试
#   make check           前端 typecheck + lint + test，后端 go vet
#   make release V=1.0.9 校验 manifest 版本、跑 check，再构建 x86 包
#   make clean           清掉构建产物（不动 node_modules）
#
# 变量：
#   GO_BIN   指定 go（默认 PATH 里的 go）
#   NPM_BIN  指定 npm（默认 PATH 里的 npm）
#   OUT      产物输出目录（默认仓库上一级）
#
# 注意：本机（Windows）无法 `go test`。backend 直接调用 Linux 专有 API
# （syscall.Kill / Getpgid / SysProcAttr.Setpgid / Statfs），Windows 上连编译都过不去，
# 也没有 build tag 隔离。后端测试请在 Linux（NAS / 容器 / CI）上跑；
# Windows 上 `make test` 只会跑前端测试。

SHELL := /bin/sh

REPO      := $(CURDIR)
GO_DIR    := $(REPO)/opencode-console-go/backend
FE_DIR    := $(REPO)/opencode-console-go/frontend
FPK_DIR   := $(REPO)/opencode-console-fpk
MANIFEST  := $(FPK_DIR)/manifest
OUT       ?= $(abspath $(REPO)/..)

PYTHON    ?= python3
GO        ?= go
NPM       ?= npm

VERSION   := $(shell sed -n 's/^version=//p' $(MANIFEST) | head -n 1)

# 交叉编译到飞牛（Linux），与 tools/build.py 的 build_backend 保持一致。
# vet 只是类型检查（不运行产物），因此可以在任意宿主上用 GOOS=linux 校验。
CROSS_ENV := CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOFLAGS=-buildvcs=false

.DEFAULT_GOAL := build
.PHONY: build release test test-backend test-frontend check vet frontend backend clean help

## build：构建默认架构（x86）的 FPK
build:
	$(PYTHON) tools/build.py --arch x86 --out-dir "$(OUT)"

## release：校验版本号一致 → check → 构建。用法：make release V=1.0.9
release: check
	@test -n "$(V)" || { echo "用法：make release V=<版本号>"; exit 1; }
	@test "$(V)" = "$(VERSION)" || \
	  { echo "版本不一致：manifest=$(VERSION)，命令行=$(V)"; exit 1; }
	$(PYTHON) tools/build.py --arch x86 --out-dir "$(OUT)"

## test：后端 + 前端测试
test: test-backend test-frontend

## test-backend：go test ./...（只能在 Linux 上跑，见文件头说明）
test-backend:
	@case "$$(uname -s 2>/dev/null)" in \
	  Linux*) \
	    cd $(GO_DIR) && GOFLAGS=-buildvcs=false $(GO) test ./... ;; \
	  *) \
	    echo "跳过后端测试：backend 用了 syscall.Kill / Setpgid / Statfs，只能在 Linux 上编译运行。"; \
	    echo "  Linux 上执行：cd $(GO_DIR) && go test ./..." ;; \
	esac

## test-frontend：vitest
test-frontend:
	cd $(FE_DIR) && $(NPM) test

## vet：后端 go vet（按 Linux 目标做类型检查）
vet:
	cd $(GO_DIR) && $(CROSS_ENV) $(GO) vet ./...

## check：前端 typecheck + lint + test，后端 vet
check: vet
	cd $(FE_DIR) && $(NPM) run typecheck
	cd $(FE_DIR) && $(NPM) run lint
	cd $(FE_DIR) && $(NPM) test

## frontend：只构建前端并同步到 backend/embed
frontend:
	$(PYTHON) tools/build.py --arch x86 --skip-backend --out-dir "$(OUT)"

## backend：只交叉编译后端（复用现有 embed）
backend:
	$(PYTHON) tools/build.py --arch x86 --skip-frontend --out-dir "$(OUT)"

## clean：清掉构建产物
clean:
	rm -rf $(FE_DIR)/dist
	rm -rf "$(OUT)"/opencodeconsole_*.fpk
	@# embed 里除 .gitkeep 之外都是前端产物，go:embed 需要目录非空
	@find $(GO_DIR)/embed -mindepth 1 ! -name '.gitkeep' -exec rm -rf {} + 2>/dev/null || true
	@echo "已清理构建产物（node_modules 与 backend/app/bin 未动）"

## help：列出所有目标
help:
	@sed -n 's/^## //p' $(MAKEFILE_LIST)
