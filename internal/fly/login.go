package fly

import (
	"context"
	"errors"
	"strings"
)

// Login is the sorted result of `fly auth whoami`.
type Login int

const (
	SignedIn Login = iota
	NoToken
	Rejected
	Unreachable
	Unknown
)

func (l Login) String() string {
	return [...]string{"signed in", "no token", "rejected", "unreachable", "unknown"}[l]
}

// ClassifyLogin sorts the output of `fly auth whoami` into four cases, using the messages captured on a
// laptop in flight: "no access token available" (never logged in), "You must be authenticated to view this"
// (token rejected or expired), and a proxyconnect or dial error (Fly cannot be reached). Anything else that
// failed is Unknown, and is shown to the user as is.
func ClassifyLogin(output string, err error) Login {
	t := strings.ToLower(output)
	if err == nil && strings.TrimSpace(t) != "" {
		return SignedIn
	}
	switch {
	case strings.Contains(t, "no access token"):
		return NoToken
	case strings.Contains(t, "must be authenticated"), strings.Contains(t, "unauthorized"),
		strings.Contains(t, "token is invalid"), strings.Contains(t, "token has expired"), strings.Contains(t, "session expired"):
		return Rejected
	case strings.Contains(t, "proxyconnect"), strings.Contains(t, "dial tcp"), strings.Contains(t, "no such host"),
		strings.Contains(t, "i/o timeout"), strings.Contains(t, "network is unreachable"), strings.Contains(t, "connection refused"),
		strings.Contains(t, "context deadline exceeded"), strings.Contains(t, "tls handshake"), strings.Contains(t, "eof"):
		return Unreachable
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Unreachable
	}
	return Unknown
}
