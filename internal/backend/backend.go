// Package backend defines the five verbs every relay host answers, and the exit codes they share with the command.
package backend

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Exit codes shared by the command and plugin backends.
const (
	ExitUsage   = 2 // bad flag or value
	ExitLogin   = 3 // the backend needs a login the user must do
	ExitNetwork = 4 // the backend cannot be reached
	ExitBackend = 5 // the backend refused or failed
	ExitClient  = 6 // the local client did not connect
)

// Error is a failure with an exit code and, where one exists, a fix to try.
type Error struct {
	Code int
	Msg  string
	Hint string
	// Untouched marks a refusal that left an existing resource exactly as it was; a caller must not undo it.
	Untouched bool
	// Acquired marks a failure that came after this very call confirmed a new resource, which a caller may then
	// undo. An error without it says nothing about what exists: that node is kept, not ended, until reviewed.
	Acquired bool
}

func (e *Error) Error() string {
	if e.Hint != "" {
		return e.Msg + "\n  -> " + e.Hint
	}
	return e.Msg
}

// Errf makes an Error.
func Errf(code int, hint, format string, a ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, a...), Hint: hint}
}

// CodeOf returns the exit code carried by err, or ExitBackend for any other error.
func CodeOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ExitBackend
}

// MarkAcquired flags err as following a resource that this call confirmed it newly made.
func MarkAcquired(err error) error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		e.Acquired = true
		return err
	}
	return &Error{Code: ExitBackend, Msg: err.Error(), Acquired: true}
}

// Endpoint is where a running relay can be reached. ID names the node for status and delete.
type Endpoint struct {
	Host string
	Port int
	ID   string
	// Created is true only when this Up call made the node (a new app, a relay it started) rather than finding
	// one already there. A backend that cannot tell leaves it false, so a failed start never ends that node.
	Created bool
}

// Backend is one place to run the relay. Key is the encoded relay identity (keys.Key.Encode); it is only
// ever handed to Up, and a backend passes it on over stdin or an encrypted channel, never in arguments.
type Backend interface {
	Name() string
	// Check reports whether the backend can be used now: nil, or an *Error with code ExitLogin or ExitNetwork.
	Check(ctx context.Context) error
	// Up makes sure a relay holding key is running, reusing one that exists and cancelling a pending delete.
	Up(ctx context.Context, key string) (Endpoint, error)
	// Status describes the node in a line or two.
	Status(ctx context.Context) (string, error)
	// Down stops billing for the node after delay (0 means now) and returns a one-line description.
	Down(ctx context.Context, delay time.Duration) (string, error)
	// Destroy deletes a node this tool created, now.
	Destroy(ctx context.Context) error
}

// ShellQuote quotes s as one word for a POSIX shell.
func ShellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// LastLines returns the last n lines of s with surrounding whitespace trimmed, for error messages.
func LastLines(s string, n int) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}
