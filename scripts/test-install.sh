#!/bin/sh
# Run install.sh against a local fake release: good download, latest-version lookup, tampered download, no PATH entry.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/satmux-install-test.XXXXXX")
server_pid=
cleanup() { [ -z "$server_pid" ] || kill "$server_pid" 2>/dev/null || true; rm -rf "$work"; }
trap cleanup EXIT INT TERM

case "$(uname -s)" in Darwin) os=darwin ;; *) os=linux ;; esac
case "$(uname -m)" in arm64 | aarch64) arch=arm64 ;; *) arch=amd64 ;; esac
version=9.8.7
rel="$work/rel/download/v$version"
mkdir -p "$rel" "$work/stage"

(cd "$root" && go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$work/stage/satmux-flight" ./cmd/satmux-flight)
tar -czf "$rel/satmux-flight_${version}_${os}_${arch}.tar.gz" -C "$work/stage" satmux-flight
(cd "$rel" && if command -v sha256sum >/dev/null 2>&1; then sha256sum ./*.tar.gz; else shasum -a 256 ./*.tar.gz; fi | sed 's| \./| |' >checksums.txt)

# GitHub answers /releases/latest with a redirect to /releases/tag/v<version>.
cat >"$work/serve.py" <<PY
import http.server, os, sys
os.chdir(sys.argv[1])
class H(http.server.SimpleHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/latest":
            self.send_response(302); self.send_header("Location", "/tag/v$version"); self.end_headers(); return
        if self.path == "/tag/v$version":
            self.send_response(200); self.end_headers(); return
        return super().do_GET()
    def log_message(self, *a): pass
srv = http.server.HTTPServer(("127.0.0.1", 0), H)
print(srv.server_port, flush=True)
srv.serve_forever()
PY
python3 "$work/serve.py" "$work/rel" >"$work/port" &
server_pid=$!
i=0
while [ ! -s "$work/port" ]; do
	i=$((i + 1)); [ $i -lt 100 ] || { echo "test server did not start" >&2; exit 1; }
	sleep 0.1
done
base="http://127.0.0.1:$(cat "$work/port")"

fail() { echo "FAIL: $*" >&2; exit 1; }

# 1. latest release, installed under a scratch HOME, PATH without the bin dir.
home="$work/home"; mkdir -p "$home"
out=$(HOME="$home" PATH=/usr/bin:/bin SATMUX_FLIGHT_BASE_URL="$base" sh "$root/install.sh" 2>&1) || fail "install failed: $out"
[ -L "$home/.local/bin/satmux-flight" ] || fail "no link in ~/.local/bin"
[ "$("$home/.local/bin/satmux-flight" --version)" = "$version" ] || fail "installed binary reports the wrong version"
printf '%s' "$out" | grep -q 'Add it to your PATH' || fail "no PATH hint"
printf '%s' "$out" | grep -q 'brew install flyctl' || fail "no flyctl hint"
[ ! -e "$home/.local/bin/satmux" ] || fail "installed a satmux alias"

# 2. a pinned version works the same.
home2="$work/home2"; mkdir -p "$home2"
HOME="$home2" SATMUX_FLIGHT_VERSION=v$version SATMUX_FLIGHT_BASE_URL="$base" sh "$root/install.sh" >/dev/null 2>&1 || fail "pinned install failed"

# 3. a download that does not match checksums.txt installs nothing.
printf 'tampered' >>"$rel/satmux-flight_${version}_${os}_${arch}.tar.gz"
home3="$work/home3"; mkdir -p "$home3"
if out=$(HOME="$home3" SATMUX_FLIGHT_VERSION=$version SATMUX_FLIGHT_BASE_URL="$base" sh "$root/install.sh" 2>&1); then
	fail "installed a tampered download"
fi
printf '%s' "$out" | grep -q 'SHA-256 mismatch' || fail "no mismatch message: $out"
[ ! -e "$home3/.local/bin/satmux-flight" ] || fail "tampered download was linked"

echo "install.sh tests passed"
