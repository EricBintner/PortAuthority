.PHONY: build vet test mac-app mac-universal mac-release windows clean

HOST_ARCH := $(shell uname -m)
ifeq ($(HOST_ARCH),arm64)
GO_HOST_ARCH := arm64
else
GO_HOST_ARCH := amd64
endif

build:
	mkdir -p bin
	CGO_ENABLED=0 GOARCH=$(GO_HOST_ARCH) go build -ldflags="-s -w" -o bin/port-authority ./cmd/port-authority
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

windows:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o dist/pa.exe ./cmd/port-authority

clean:
	rm -rf bin dist macos/.build
