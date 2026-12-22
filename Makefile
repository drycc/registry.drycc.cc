GO ?= go
BIN := bin

.PHONY: build build-binary test test-style test-unit test-integration test-restore test-clients test-external clean

build:
	@mkdir -p $(BIN)
	CGO_ENABLED=0 $(GO) build -o $(BIN)/distributiond ./cmd/distributiond
	CGO_ENABLED=0 $(GO) build -o $(BIN)/syncd ./cmd/syncd
	CGO_ENABLED=0 $(GO) build -o $(BIN)/distctl ./cmd/distctl

build-binary:
	@mkdir -p _dist
	for arch in amd64 arm64; do \
		for cmd in distributiond syncd distctl; do \
			CGO_ENABLED=0 GOOS=linux GOARCH=$$arch $(GO) build -o _dist/$$cmd-linux-$$arch ./cmd/$$cmd || exit 1; \
		done; \
	done

test-style:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "unformatted files:"; echo "$$out"; exit 1; fi
	golangci-lint run ./...

test-unit:
	$(GO) test ./... -race

test: test-style test-unit

test-integration:
	$(GO) test -tags=integration ./test/...

test-restore:
	./scripts/restore-drill.sh

test-clients:
	./scripts/test-clients.sh

test-external:
	$(GO) test -tags=external ./test/...

clean:
	rm -rf $(BIN) _dist
