#!/bin/sh
# Builds the Windows executables into build/.
set -e
cd "$(dirname "$0")"

go vet ./...
go test -race -count=1 ./...

LDFLAGS="-s -w"
build() {
    GOOS=windows GOARCH="$1" CGO_ENABLED=0 \
        go build -trimpath -ldflags "$LDFLAGS" -o "build/$2" .
    echo "  build/$2"
}

mkdir -p build
echo "building:"
build amd64 tcp-dns.exe
build 386   tcp-dns-x86.exe
build arm64 tcp-dns-arm64.exe
