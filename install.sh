#!/bin/sh
# Install satmux-flight: download the release binary for this machine, check its SHA-256, link it into ~/.local/bin.
#   curl -fsSL https://raw.githubusercontent.com/alexg0/satmux-flight/master/install.sh | sh
# Environment (all optional):
#   SATMUX_FLIGHT_VERSION   a version such as 0.1.0 (default: the latest release)
#   SATMUX_FLIGHT_BIN_DIR   where to link the command (default: ~/.local/bin)
#   SATMUX_FLIGHT_BASE_URL  release download base, for mirrors and tests
# It never uses sudo and changes nothing outside the two folders above and below.
set -eu

REPO=alexg0/satmux-flight
BASE_URL=${SATMUX_FLIGHT_BASE_URL:-https://github.com/$REPO/releases}
BIN_DIR=${SATMUX_FLIGHT_BIN_DIR:-$HOME/.local/bin}
SHARE_DIR=${XDG_DATA_HOME:-$HOME/.local/share}/satmux-flight

say() { printf '%s\n' "$*"; }
die() { printf 'install: %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] && say "install: running as root; files will go under $HOME. Run as your normal user to avoid that." >&2

case "$(uname -s)" in
Darwin) os=darwin ;;
Linux) os=linux ;;
*) die "unsupported system $(uname -s); satmux-flight supports macOS and Linux" ;;
esac
case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
arm64 | aarch64) arch=arm64 ;;
*) die "unsupported CPU $(uname -m); satmux-flight supports x86-64 and arm64" ;;
esac

if command -v curl >/dev/null 2>&1; then
	fetch() { curl -fsSL --retry 3 -o "$2" "$1"; }
	final_url() { curl -fsSL -o /dev/null -w '%{url_effective}' "$1"; }
elif command -v wget >/dev/null 2>&1; then
	fetch() { wget -q -O "$2" "$1"; }
	final_url() { wget -q --spider -S "$1" 2>&1 | sed -n 's/^ *[Ll]ocation: *//p' | tail -n 1 | tr -d '\r'; }
else
	die "need curl or wget"
fi

if command -v sha256sum >/dev/null 2>&1; then
	sha256() { sha256sum "$1" | cut -d ' ' -f 1; }
elif command -v shasum >/dev/null 2>&1; then
	sha256() { shasum -a 256 "$1" | cut -d ' ' -f 1; }
else
	die "need sha256sum or shasum to verify the download"
fi

version=${SATMUX_FLIGHT_VERSION:-}
version=${version#v}
if [ -z "$version" ]; then
	# The "latest" page redirects to the tag's page, so no API token or rate limit is involved.
	tag=$(final_url "$BASE_URL/latest" | sed 's|.*/||') || tag=
	version=${tag#v}
	[ -n "$version" ] && [ "$version" != latest ] || die "could not find the latest release; set SATMUX_FLIGHT_VERSION=0.1.0 (or similar)"
fi

archive="satmux-flight_${version}_${os}_${arch}.tar.gz"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/satmux-flight.XXXXXX") || die "cannot make a temporary folder"
trap 'rm -rf "$tmp"' EXIT INT TERM

say "Installing satmux-flight $version for $os/$arch"
fetch "$BASE_URL/download/v$version/$archive" "$tmp/$archive" || die "download failed: $BASE_URL/download/v$version/$archive"
fetch "$BASE_URL/download/v$version/checksums.txt" "$tmp/checksums.txt" || die "download failed: checksums.txt for v$version"

want=$(awk -v f="$archive" '$2 == f { print $1 }' "$tmp/checksums.txt")
[ -n "$want" ] || die "checksums.txt has no entry for $archive"
got=$(sha256 "$tmp/$archive")
[ "$got" = "$want" ] || die "SHA-256 mismatch for $archive (expected $want, got $got); nothing was installed"

mkdir -p "$tmp/x" "$SHARE_DIR/$version" "$BIN_DIR"
tar -xzf "$tmp/$archive" -C "$tmp/x" satmux-flight
chmod 0755 "$tmp/x/satmux-flight"
mv -f "$tmp/x/satmux-flight" "$SHARE_DIR/$version/satmux-flight"
ln -sfn "$SHARE_DIR/$version/satmux-flight" "$BIN_DIR/satmux-flight"

say "Linked $BIN_DIR/satmux-flight -> $SHARE_DIR/$version/satmux-flight"

case ":$PATH:" in
*":$BIN_DIR:"*) ;;
*) say "Add it to your PATH:  export PATH=\"$BIN_DIR:\$PATH\"  (put that line in ~/.zshrc or ~/.bashrc)" ;;
esac

if command -v flyctl >/dev/null 2>&1 || command -v fly >/dev/null 2>&1; then
	say "Found flyctl. Log in once, on the ground:  fly auth login"
else
	say "satmux-flight starts its relay on Fly.io and needs flyctl, which this installer does not install."
	say "  macOS:  brew install flyctl"
	say "  other:  curl -L https://fly.io/install.sh | sh    (https://fly.io/docs/flyctl/install/)"
	say "Then log in once, on the ground:  fly auth login"
fi

say ""
say "Next: satmux-flight doctor    (before you board)"
say "      satmux-flight up        (on or before your flight)"
