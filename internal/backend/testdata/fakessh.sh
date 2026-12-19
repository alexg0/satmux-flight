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
# FAKE_BREAK_VERSION does the same for the version record, which is written after the pid.
# FAKE_IGNORE_TERM starts everything the script launches with SIGTERM ignored, as a wedged relay would be; the
# ignore is set before the relay starts, so the request can never land in its start-up.
[ -n "$FAKE_IGNORE_TERM" ] && script="trap '' TERM; $script"
[ -n "$FAKE_BREAK_VERSION" ] && script="${script//> version/> /no-such-dir/version}"
cd "$FAKE_REMOTE_HOME" && HOME="$FAKE_REMOTE_HOME" exec bash -c "$script"
