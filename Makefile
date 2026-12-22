GO ?= go
BIN := bin
GOOS ?= linux
GOARCH ?= $(shell $(GO) env GOARCH)
VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build build-binary build-release test test-style test-unit test-integration test-compose test-restore test-clients test-external clean

build:
	@mkdir -p $(BIN)
	CGO_ENABLED=0 $(GO) build -o $(BIN)/signpostd ./cmd/signpostd
	CGO_ENABLED=0 $(GO) build -o $(BIN)/syncd ./cmd/syncd
	CGO_ENABLED=0 $(GO) build -o $(BIN)/signctl ./cmd/signctl
	CGO_ENABLED=0 $(GO) build -o $(BIN)/geoipupdate ./cmd/geoipupdate

build-binary:
	@mkdir -p _dist
	@for cmd in signpostd syncd signctl geoipupdate; do \
		CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) $(GO) build -trimpath \
			-ldflags '$(LDFLAGS)' -o _dist/$${cmd}_$(GOOS)_$(GOARCH) ./cmd/$$cmd || exit 1; \
	done

# build-release packages the four binaries and the licence into one archive
# per architecture. The version keeps its build-time spelling but the leading v
# is dropped from the archive name.
build-release: build-binary
	@set -e; \
	version=$$(printf '%s' '$(VERSION)' | sed 's/^v//'); \
	archive="_dist/signpost_$${version}_$(GOOS)_$(GOARCH).tar.gz"; \
	stage=$$(mktemp -d); \
	trap 'rm -rf "$$stage"' EXIT; \
	cp _dist/signpostd_$(GOOS)_$(GOARCH) "$$stage/signpostd"; \
	cp _dist/syncd_$(GOOS)_$(GOARCH) "$$stage/syncd"; \
	cp _dist/signctl_$(GOOS)_$(GOARCH) "$$stage/signctl"; \
	cp _dist/geoipupdate_$(GOOS)_$(GOARCH) "$$stage/geoipupdate"; \
	cp LICENSE "$$stage/LICENSE"; \
	tar -czf "$$archive" -C "$$stage" signpostd syncd signctl geoipupdate LICENSE; \
	ls -l "$$archive"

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
