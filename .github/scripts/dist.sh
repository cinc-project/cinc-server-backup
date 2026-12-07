#!/usr/bin/env bash
# Build release assets of cinc-server-backup into dist/: a .tar.gz per Linux
# and macOS platform, a .zip per Windows platform, a .deb and an .rpm per Linux
# platform, and SHA256SUMS.
#
# Run it from the root of the source tree to build; the packaging config is
# read from next to this script, so the release workflow can build an older tag
# with the current tooling.
#
#   VERSION=v1.2.3 .github/scripts/dist.sh
#
# The .deb and .rpm need nfpm on PATH:
#   go install github.com/goreleaser/nfpm/v2/cmd/nfpm@<version>
set -euo pipefail

: "${VERSION:?set VERSION, e.g. VERSION=v1.2.3}"
BINARY=cinc-server-backup
PLATFORMS="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64"
LDFLAGS="-s -w -X github.com/cinc-project/cinc-server-backup/internal/cli.Version=${VERSION}"
PACKAGING=$(cd "$(dirname "$0")/../packaging" && pwd)

if ! grep -qs '^module github.com/cinc-project/cinc-server-backup$' go.mod; then
	echo "run this from the root of the cinc-server-backup source" >&2
	exit 1
fi
command -v nfpm >/dev/null || { echo "nfpm is not on PATH" >&2; exit 1; }

rm -rf dist
mkdir -p dist/.stage/completions
stage=$PWD/dist/.stage

# Completions don't depend on the platform, so a native build writes them.
go build -o "$stage/$BINARY" ./cmd/cinc-server-backup
"$stage/$BINARY" completion bash >"$stage/completions/$BINARY.bash"
"$stage/$BINARY" completion zsh >"$stage/completions/_$BINARY"
"$stage/$BINARY" completion fish >"$stage/completions/$BINARY.fish"
rm "$stage/$BINARY"
cp LICENSE README.md "$stage/"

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
	if [ "$goos" = linux ]; then
		cp "dist/$name/$exe" "$stage/$BINARY"
		# Named like the archives: GitHub rewrites the "~" of a deb or rpm
		# pre-release version in asset names, which would break SHA256SUMS.
		for packager in deb rpm; do
			(cd "$stage" && PKG_VERSION=${VERSION#v} PKG_ARCH=$goarch \
				nfpm package --config "$PACKAGING/nfpm.yaml" --packager "$packager" --target "$stage/../$name.$packager" >/dev/null)
		done
		rm "$stage/$BINARY"
	fi
	rm -rf "dist/${name:?}"
done
rm -rf "$stage"

cd dist
if command -v sha256sum >/dev/null; then
	sha256sum -- * >SHA256SUMS
else
	shasum -a 256 -- * >SHA256SUMS
fi
