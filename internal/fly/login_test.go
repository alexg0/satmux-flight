package fly

import (
	"context"
	"errors"
	"testing"
)

// Intent (SCR-595 capture): fly auth whoami is sorted into signed in, no token, rejected and unreachable.
// The texts are the messages flyctl printed on the laptop; the proxy text is a stale proxy pointing at a dead client.
func TestClassifyLogin(t *testing.T) {
	fail := errors.New("exit status 1")
	cases := []struct {
		name string
		out  string
		err  error
		want Login
	}{
		{"signed in", "alexg@alexland.org\n", nil, SignedIn},
		{"no token", "Error: no access token available. Please login with 'flyctl auth login'\n", fail, NoToken},
		{"rejected", "Error: You must be authenticated to view this.\n", fail, Rejected},
		{"stale proxy", "Error: failed to fetch an authentication token: Post \"https://api.fly.io/graphql\": proxyconnect tcp: dial tcp 127.0.0.1:8118: connect: connection refused\n", fail, Unreachable},
		{"dns", "Error: Post \"https://api.fly.io/graphql\": dial tcp: lookup api.fly.io: no such host\n", fail, Unreachable},
		{"timeout", "", context.DeadlineExceeded, Unreachable},
		{"cabin wifi", "Error: Get \"https://api.fly.io/\": net/http: TLS handshake timeout\n", fail, Unreachable},
		{"something else", "Error: flyctl exploded\n", fail, Unknown},
		{"empty success is not signed in", "", nil, Unknown},
	}
	for _, c := range cases {
		if got := ClassifyLogin(c.out, c.err); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}
