BIN := bin/droidmux-server
MAX_BYTES := 15728640  # 15 MiB hard limit
VERSION ?= $(shell git describe --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -buildid= -X main.version=$(VERSION)

.PHONY: build size-check test generate-protocol web-build release e2e verify

build:
	@mkdir -p $(dir $(BIN))
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="$(LDFLAGS)" -o $(BIN) ./server/cmd/server

size-check: build
	@sz=$$(stat -c %s $(BIN)); \
	echo "binary size: $$sz bytes (limit: $(MAX_BYTES), 15 MiB)"; \
	if [ "$$sz" -gt "$(MAX_BYTES)" ]; then \
		echo "ERROR: $(BIN) exceeds the 15 MiB size limit" >&2; \
		exit 1; \
	fi

test:
	go test ./... -race

verify:
	./scripts/verify.sh

generate-protocol:
	go generate ./protocol

web-build:
	cd server/web && npm ci --no-audit --no-fund && npm run build

release: web-build
	$(MAKE) build
	@if command -v upx >/dev/null 2>&1; then upx --best $(BIN); else echo "upx not installed; skipping UPX"; fi

e2e:
	./scripts/e2e.sh
