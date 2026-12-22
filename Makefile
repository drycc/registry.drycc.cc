GO ?= go
BIN := bin
GOOS ?= linux
GOARCH ?= $(shell $(GO) env GOARCH)
VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build build-binary test test-style test-unit test-integration test-compose test-restore test-clients test-external clean

build:
	@mkdir -p $(BIN)
	CGO_ENABLED=0 $(GO) build -o $(BIN)/signpostd ./cmd/signpostd
	CGO_ENABLED=0 $(GO) build -o $(BIN)/syncd ./cmd/syncd
	CGO_ENABLED=0 $(GO) build -o $(BIN)/signctl ./cmd/signctl

build-binary:
	@mkdir -p _dist
	@for cmd in signpostd syncd signctl; do \
		CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) $(GO) build -trimpath \
			-ldflags '$(LDFLAGS)' -o _dist/$${cmd}_$(GOOS)_$(GOARCH) ./cmd/$$cmd || exit 1; \
	done

test-style:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "unformatted files:"; echo "$$out"; exit 1; fi
	golangci-lint run ./...

test-unit:
	$(GO) test ./... -race

test: test-style test-unit

test-integration:
	$(GO) test -tags=integration ./test/...

test-compose:
	./scripts/compose-smoke.sh

test-restore:
	./scripts/restore-drill.sh

test-clients:
	./scripts/test-clients.sh

test-external:
	$(GO) test -tags=external ./test/...

clean:
	rm -rf $(BIN) _dist
