#!/bin/sh
# Fill npm/vendor with the four binaries the launcher picks from.
#   scripts/stage-npm.sh build            compile them with go (CI and local checks)
#   scripts/stage-npm.sh archives <dir>   unpack release archives satmux-flight_<version>_<os>_<arch>.tar.gz from <dir>
set -eu

cd "$(dirname "$0")/.."
vendor=npm/vendor
rm -rf "$vendor"

mode=${1:-}
case "$mode" in
build)
	version=${VERSION:-dev}
	for os in darwin linux; do
		for arch in amd64 arm64; do
			mkdir -p "$vendor/$os-$arch"
			CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
				-ldflags "-s -w -X main.version=$version" \
				-o "$vendor/$os-$arch/satmux-flight" ./cmd/satmux-flight
		done
	done
	;;
archives)
	dir=${2:?usage: stage-npm.sh archives <dir>}
	for os in darwin linux; do
		for arch in amd64 arm64; do
			set -- "$dir"/satmux-flight_*_"${os}_${arch}".tar.gz
			[ -f "$1" ] && [ $# -eq 1 ] || { echo "stage-npm: expected one archive for $os/$arch in $dir" >&2; exit 1; }
			mkdir -p "$vendor/$os-$arch"
			tar -xzf "$1" -C "$vendor/$os-$arch" satmux-flight
		done
	done
	;;
*)
	echo "usage: stage-npm.sh build | archives <dir>" >&2
	exit 2
	;;
esac
chmod 0755 "$vendor"/*/satmux-flight
