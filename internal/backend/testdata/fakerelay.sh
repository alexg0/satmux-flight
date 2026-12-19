#!/bin/sh
# Stand-in for the relay binary: listens on the --listen port. args: relay --listen :PORT
port=${3#:}
exec python3 -m http.server "$port" --bind 127.0.0.1 >/dev/null 2>&1
