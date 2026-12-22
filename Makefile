BIN := bin/droidmux-server
MAX_BYTES := 15728640  # 15 MiB hard limit

.PHONY: build size-check test generate-protocol web-build release e2e

build:
	@mkdir -p $(dir $(BIN))
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w -buildid=" -o $(BIN) ./server/cmd/server

size-check: build
	@sz=$$(stat -c %s $(BIN)); \
	echo "binary size: $$sz bytes (limit: $(MAX_BYTES), 15 MiB)"; \
	if [ "$$sz" -gt "$(MAX_BYTES)" ]; then \
		echo "ERROR: $(BIN) exceeds the 15 MiB size limit" >&2; \
		exit 1; \
	fi

test:
	go test ./... -race

generate-protocol:
	go generate ./protocol

web-build:
	cd server/web && npm ci --no-audit --no-fund && npm run build

release: web-build
	$(MAKE) build
	@if command -v upx >/dev/null 2>&1; then upx --best $(BIN); else echo "upx not installed; skipping UPX"; fi

e2e:
	./scripts/e2e.sh
