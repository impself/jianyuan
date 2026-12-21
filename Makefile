# Yuanjian 构建与验证 Makefile
#
# SQLite 驱动以 CGO 内嵌，FTS5 / JSON 是编译期开关：
# Go 1.27 起 -tags 仅接受空格分隔列表，因此所有 go 命令必须加引号传参。
APP_NAME      := yuanjian
BIN_DIR       := bin
GO_TAGS       := sqlite_fts5 sqlite_json
PROD_TAGS     := production $(GO_TAGS)
ACCEPT_TAGS   := acceptance $(GO_TAGS)
LDFLAGS       := -w -s -H windowsgui
EXE           := $(BIN_DIR)/$(APP_NAME).exe
ACCEPT_EXE    := $(BIN_DIR)/$(APP_NAME)-acceptance.exe

.DEFAULT_GOAL := help

.PHONY: help build build-go build-frontend build-runner build-acceptance \
	bindings install install-frontend install-runner \
	govet typecheck test test-go test-frontend test-runner \
	dev-frontend run clean

help:
	@echo "Yuanjian make targets:"
	@echo "  make build             Build all (pi-runner + frontend + Go exe)"
	@echo "  make build-runner      Build pi-runner (pi-runner/dist)"
	@echo "  make build-frontend    Build frontend (frontend/dist)"
	@echo "  make build-go          Build production Go exe ($(EXE))"
	@echo "  make build-acceptance  Build acceptance exe with debug port ($(ACCEPT_EXE))"
	@echo "  make bindings          Regenerate frontend/bindings TypeScript bindings"
	@echo "  make install           Install frontend and pi-runner dependencies (npm ci)"
	@echo "  make typecheck         Run frontend and pi-runner typecheck"
	@echo "  make govet             Run go vet and go test -race"
	@echo "  make test              Run all tests (Go + frontend + pi-runner)"
	@echo "  make test-go           Run Go tests with FTS5/JSON tags and -race"
	@echo "  make test-frontend     Run frontend typecheck and unit tests"
	@echo "  make test-runner       Run pi-runner build, typecheck, and smoke tests"
	@echo "  make dev-frontend      Start Vite frontend dev server"
	@echo "  make run               Build and launch desktop app ($(EXE))"
	@echo "  make clean             Clean build outputs (keeps frontend/dist/.gitkeep)"

build: build-runner build-frontend build-go

build-runner:
	npm --prefix pi-runner run build

build-frontend:
	npm --prefix frontend run build

build-go:
	mkdir -p "$(BIN_DIR)"
	CGO_ENABLED=1 go build -tags "$(PROD_TAGS)" -trimpath -buildvcs=false -ldflags="$(LDFLAGS)" -o "$(EXE)" ./cmd/yuanjian

build-acceptance: build-runner build-frontend
	mkdir -p "$(BIN_DIR)"
	CGO_ENABLED=1 go build -tags "$(ACCEPT_TAGS)" -trimpath -buildvcs=false -ldflags="$(LDFLAGS)" -o "$(ACCEPT_EXE)" ./cmd/yuanjian

bindings:
	CGO_ENABLED=1 wails3 generate bindings -d frontend/bindings -ts -i -f '-tags "$(GO_TAGS)"' ./cmd/yuanjian

install: install-frontend install-runner

install-frontend:
	npm --prefix frontend ci

install-runner:
	npm --prefix pi-runner ci

typecheck:
	npm --prefix frontend run typecheck && npm --prefix pi-runner run typecheck

govet:
	CGO_ENABLED=1 go vet -tags "$(GO_TAGS)" ./... && CGO_ENABLED=1 go test -race -tags "$(GO_TAGS)" ./...

test: test-go test-frontend test-runner

test-go:
	CGO_ENABLED=1 go test -count=1 -race -tags "$(GO_TAGS)" ./...

test-frontend:
	npm --prefix frontend run test

test-runner:
	npm --prefix pi-runner test

dev-frontend:
	npm --prefix frontend run dev

run: build
	exec "./$(EXE)"

clean:
	rm -f "$(EXE)" "$(ACCEPT_EXE)"
	rm -rf pi-runner/dist frontend/dist/assets frontend/dist/index.html frontend/dist/favicon.svg
