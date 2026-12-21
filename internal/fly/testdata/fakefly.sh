#!/bin/bash
# Stand-in for flyctl used by the tests. State lives in $FAKE_DIR: apps (one name per line), calls.log
# (every argument list), secrets-<app> (stdin of secrets import), machines-<app>, ips-<app>.
# FAKE_WHOAMI picks the `auth whoami` answer: ok | notoken | rejected | proxy. FAKE_FAIL names a subcommand that fails.
D="$FAKE_DIR"; mkdir -p "$D"; touch "$D/apps"
echo "$*" >>"$D/calls.log"
app=""; prev=""
for a in "$@"; do [ "$prev" = "-a" ] && app="$a"; prev="$a"; done
if [ -n "${FAKE_FAIL:-}" ] && [ "$1 $2" = "$FAKE_FAIL" ]; then echo "Error: simulated $FAKE_FAIL failure: card has no payment method" >&2; exit 1; fi
case "$1 $2" in
  "auth whoami")
    case "${FAKE_WHOAMI:-ok}" in
      ok) echo "${FAKE_ACCOUNT:-me@example.com}" ;;
      notoken) echo "Error: no access token available. Please login with 'flyctl auth login'" >&2; exit 1 ;;
      rejected) echo "Error: You must be authenticated to view this." >&2; exit 1 ;;
      proxy) echo 'Error: Post "https://api.fly.io/graphql": proxyconnect tcp: dial tcp 127.0.0.1:8118: connect: connection refused' >&2; exit 1 ;;
    esac ;;
  "apps list")
    if [ -n "${FAKE_APPS_FAIL:-}" ]; then echo 'Error: dial tcp: lookup api.fly.io: no such host' >&2; exit 1; fi
    printf '['; sep=""; while read -r n; do [ -n "$n" ] && { printf '%s{"Name":"%s","ID":"%s"}' "$sep" "$n" "$( [ -n "${FAKE_NO_ID:-}" ] && echo "" || echo "id-$n${FAKE_ID_SUFFIX:-}")"; sep=","; }; done <"$D/apps"; printf ']\n' ;;
  "apps create") echo "$3" >>"$D/apps"; if [ -n "${FAKE_CREATE_AMBIG:-}" ]; then echo "Error: context deadline exceeded" >&2; exit 1; fi ;;
  "apps destroy") grep -vx "$3" "$D/apps" >"$D/apps.new"; mv "$D/apps.new" "$D/apps"; rm -f "$D/machines-$3" "$D/ips-$3" "$D/meta-$3" "$D/events-$3" "$D/phone-events-$3" ;;
  "secrets import") cat >"$D/secrets-$app"; [ -n "${FAKE_LOCK_DIR:-}" ] && chmod 500 "$FAKE_LOCK_DIR"; true ;;
  "ips allocate-v4") echo "${FAKE_IPV4:-203.0.113.$((RANDOM % 200 + 1))}" >"$D/ips-$app" ;;
  "ips list") if [ -s "$D/ips-$app" ]; then echo "[{\"Type\":\"v4\",\"Address\":\"$(cat "$D/ips-$app")\"},{\"Type\":\"v6\",\"Address\":\"2001:db8::1\"}]"; else echo '[]'; fi ;;
  "machine list")
    # events-<app> / phone-events-<app> hold a machine's event timestamp in milliseconds (an exit event);
    # meta-<app> holds the satmux_expires metadata of the relay machine.
    ev() { [ -s "$1" ] && printf ',"events":[{"type":"exit","status":"stopped","timestamp":%s},{"type":"start","status":"started","timestamp":1}]' "$(cat "$1")"; true; }
    printf '['; sep=""
    if [ -s "$D/machines-$app" ]; then
      md=""; [ -s "$D/meta-$app" ] && md=',"metadata":{"satmux_expires":"'"$(cat "$D/meta-$app")"'"}'
      printf '%s{"id":"m1","name":"relay","state":"%s","config":{"image":"%s"%s}%s}' "$sep" "$(cat "$D/machines-$app")" "$(cat "$D/relay-image-$app" 2>/dev/null)" "$md" "$(ev "$D/events-$app")"; sep=","
    fi
    if [ -s "$D/phone-$app" ]; then printf '%s{"id":"p1","name":"satmux-phone","state":"%s","config":{"image":"%s"%s}%s}' "$sep" "$(cat "$D/phone-$app")" "$(cat "$D/phone-image-$app")" "$([ -s "$D/phone-meta-$app" ] && printf ',"metadata":{"satmux_expires":"%s"}' "$(cat "$D/phone-meta-$app")")" "$(ev "$D/phone-events-$app")"; fi
    printf ']\n' ;;
  "machine metadata") for a in "$@"; do case "$a" in satmux_expires=*) echo "${a#satmux_expires=}" >"$D/meta-$app" ;; esac; done ;;
  "machine run") name=""; img="$3"; prev=""; for a in "$@"; do [ "$prev" = "--name" ] && name="$a"; prev="$a"; done
    [ "$name" = "satmux-phone" ] && { echo "${FAKE_PHONE_STATE:-stopped}" >"$D/phone-$app"; echo "$img" >"$D/phone-image-$app"; }; echo "Machine ID: p1" ;;
  "machine update") id="$3"; img=""; prev=""; for a in "$@"; do [ "$prev" = "--image" ] && img="$a"; prev="$a"; done
    [ "${FAKE_FAIL_UPDATE:-}" = "$id" ] && { echo "Error: simulated machine update failure" >&2; exit 1; }
    [ "$id" = "p1" ] && echo "$img" >"$D/phone-image-$app" ;;
  "machine destroy") rm -f "$D/phone-$app" "$D/phone-image-$app" ;;
  "ssh console")
    # netstat of the sing-box machine: one ESTABLISHED line for each connection a local sing-box holds on 8444
    n=$(lsof -nP -a -c sing-box -iTCP:8444 -sTCP:ESTABLISHED -t 2>/dev/null | wc -l | tr -d ' ')
    i=0; while [ "$i" -lt "$n" ]; do echo "tcp        0      0 10.0.0.1:8444    203.0.113.9:$((50000 + i))   ESTABLISHED"; i=$((i + 1)); done ;;
  "secrets unset") echo "$3" >>"$D/unset-$app" ;;
  "platform regions")
    if [ -n "${FAKE_REGIONS:-}" ]; then printf '['; sep=""; for c in $FAKE_REGIONS; do printf '%s{"Code":"%s","Deprecated":false}' "$sep" "$c"; sep=","; done; printf ']\n'; exit 0; fi
    echo '[{"Code":"iad","Deprecated":false},{"Code":"sjc","Deprecated":false},{"Code":"lhr","Deprecated":false},{"Code":"fra","Deprecated":true},{"Code":"sin","Deprecated":false},{"Code":"nrt","Deprecated":false}]' ;;
  *) case "$1" in deploy) echo stopped >"$D/machines-$app"; prev=""; for a in "$@"; do [ "$prev" = "--image" ] && echo "$a" >"$D/relay-image-$app"; prev="$a"; done ;; *) echo "fakefly: unhandled $*" >&2; exit 9 ;; esac ;;
esac
