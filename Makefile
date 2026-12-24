GO      ?= go
BIN     := bin
SERVER  := $(BIN)/tsopen-server
CLIENT  := $(BIN)/tsopen-client
VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build build-opus test test-opus test-fast run-server run-client ui vet clean docker

build:
	$(GO) build -ldflags "$(LDFLAGS)" -o $(SERVER) ./cmd/tsopen-server
	$(GO) build -ldflags "$(LDFLAGS)" -o $(CLIENT) ./cmd/tsopen-client

# Needs libopus headers + pkg-config (e.g. apt install libopus-dev).
build-opus:
	CGO_ENABLED=1 $(GO) build -tags opus -o $(SERVER) ./cmd/tsopen-server
	CGO_ENABLED=1 $(GO) build -tags opus -o $(CLIENT) ./cmd/tsopen-client

test:
	$(GO) test ./... -count=1 -timeout 200s

test-opus:
	CGO_ENABLED=1 $(GO) test -tags opus ./... -count=1 -timeout 200s

test-fast:
	$(GO) test ./... -short -count=1 -timeout 120s

vet:
	$(GO) vet ./...

run-server: build
	$(SERVER) -config config.toml

run-client: build
	$(CLIENT) -ui 127.0.0.1:8765 -url ws://localhost:9987/ws -name alice

ui:
	@echo "UI is embedded from internal/client/web - open the -ui address in a browser"

clean:
	rm -rf $(BIN)

docker:
	docker build --build-arg VERSION=$(VERSION) -t tsopen:$(VERSION) .
