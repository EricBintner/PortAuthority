.PHONY: build vet test mac-app mac-universal mac-release cli-release verify-mac verify-mac-bundle windows clean

HOST_ARCH := $(shell uname -m)
ifeq ($(HOST_ARCH),arm64)
GO_HOST_ARCH := arm64
else
GO_HOST_ARCH := amd64
endif

build:
	mkdir -p bin
	rm -f bin/port-authority
	CGO_ENABLED=0 GOARCH=$(GO_HOST_ARCH) go build -trimpath -ldflags="-s -w" -o bin/port-authority ./cmd/port-authority
	ln -sf port-authority bin/pa

vet:
	go vet ./...

test:
	go test -race ./...

mac-app:
	chmod +x scripts/build-macos.sh scripts/release-macos.sh
	./scripts/build-macos.sh

mac-universal:
	chmod +x scripts/build-macos.sh scripts/release-macos.sh
	./scripts/build-macos.sh --universal

mac-release:
	chmod +x scripts/build-macos.sh scripts/release-macos.sh
	./scripts/release-macos.sh

cli-release:
	chmod +x scripts/release-cli.sh
	./scripts/release-cli.sh

verify-mac-bundle:
	@APP_DIR="dist/Port Authority.app"; \
	APP_BIN="$$APP_DIR/Contents/MacOS/PortAuthorityApp"; \
	SPARKLE_FW="$$APP_DIR/Contents/Frameworks/Sparkle.framework"; \
	test -x "$$APP_BIN"; \
	test -d "$$SPARKLE_FW"; \
	if ! otool -L "$$APP_BIN" | grep -q "@executable_path/../Frameworks/Sparkle.framework/"; then \
		echo "ERROR: PortAuthorityApp does not reference embedded Sparkle.framework:" >&2; \
		otool -L "$$APP_BIN" >&2; \
		exit 1; \
	fi; \
	if otool -L "$$APP_BIN" | grep -q WebKit; then \
		echo "ERROR: PortAuthorityApp unexpectedly links against WebKit:" >&2; \
		otool -L "$$APP_BIN" >&2; \
		exit 1; \
	fi; \
	codesign --verify --deep --strict "$$APP_DIR"; \
	echo "OK: $$APP_DIR verified (Sparkle embedded, signature valid, zero WebKit linkage)."

verify-mac: vet test mac-app verify-mac-bundle

windows:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/pa.exe ./cmd/port-authority

clean:
	rm -rf bin dist macos/.build
