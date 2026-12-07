#!/usr/bin/env bash
# Build release archives of cinc-server-backup into dist/: a .tar.gz per
# Linux and macOS platform, a .zip per Windows platform, and SHA256SUMS.
#
#   VERSION=v1.2.3 .github/scripts/dist.sh
set -euo pipefail

: "${VERSION:?set VERSION, e.g. VERSION=v1.2.3}"
BINARY=cinc-server-backup
PLATFORMS="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64"
LDFLAGS="-s -w -X github.com/cinc-project/cinc-server-backup/internal/cli.Version=${VERSION}"

cd "$(dirname "$0")/../.."
rm -rf dist
mkdir -p dist

for platform in $PLATFORMS; do
	goos=${platform%/*}
	goarch=${platform#*/}
	name="${BINARY}_${VERSION}_${goos}_${goarch}"
	exe=$BINARY
	[ "$goos" = windows ] && exe=$BINARY.exe
	mkdir -p "dist/$name"
	CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch \
		go build -trimpath -ldflags "$LDFLAGS" -o "dist/$name/$exe" ./cmd/cinc-server-backup
	cp LICENSE README.md "dist/$name/"
	if [ "$goos" = windows ]; then
		(cd dist && zip -qr "$name.zip" "$name")
	else
		tar -C dist -czf "dist/$name.tar.gz" "$name"
	fi
	rm -rf "dist/${name:?}"
done

cd dist
if command -v sha256sum >/dev/null; then
	sha256sum -- *.tar.gz *.zip >SHA256SUMS
else
	shasum -a 256 -- *.tar.gz *.zip >SHA256SUMS
fi
