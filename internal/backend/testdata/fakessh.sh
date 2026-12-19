#!/bin/bash
# Stand-in for ssh: runs the remote command in a local shell whose HOME is $FAKE_REMOTE_HOME.
if [ "$1" = "-G" ]; then echo "hostname 127.0.0.1"; exit 0; fi
while [ "$1" = "-o" ]; do shift 2; done
[ "$1" = "--" ] && shift
shift # host
script="$1"
if [ "$script" = "uname -sm" ]; then echo "Linux x86_64"; exit 0; fi
# FAKE_BREAK_PID makes the relay's pid record unwritable, as a full disk would.
[ -n "$FAKE_BREAK_PID" ] && script="${script//> pid/> /no-such-dir/pid}"
cd "$FAKE_REMOTE_HOME" && HOME="$FAKE_REMOTE_HOME" exec bash -c "$script"
