package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain points the background-process start at a stand-in program: the reaper exits at once, and a client
// or supervisor shows the command line it was given and sleeps, which is all the tests read of it.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "satmux-flight-self")
	if err != nil {
		panic(err)
	}
	stub := filepath.Join(dir, "satmux-flight")
	script := "#!/bin/sh\ncase \"$1\" in _reap) exit 0 ;; esac\nexec -a \"satmux-flight $*\" sleep 120\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		panic(err)
	}
	executable = func() (string, error) { return stub, nil }
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
