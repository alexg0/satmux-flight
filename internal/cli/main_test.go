package cli

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// TestMain points the background-process start at a stand-in program, so no test starts the test binary as a
// background process. The stand-in shows the command line it was given, which is all the tests read of it, and
// sleeps; the reaper stand-in stays alive too, because the code that starts it records its start time and treats
// one that has already exited as a failed start. It is a bash script because only bash can set the name a
// process shows (`exec -a`). Every command line carries a token made for this run, and the run ends exactly the
// processes still showing it, so a reused pid or another satmux-flight process is never signaled.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "satmux-flight-self")
	if err != nil {
		panic(err)
	}
	tokenBytes := make([]byte, 8)
	if _, err := rand.Read(tokenBytes); err != nil {
		panic(err)
	}
	token := "standin-" + hex.EncodeToString(tokenBytes)
	stub := filepath.Join(dir, "satmux-flight")
	pids := filepath.Join(dir, "pids")
	script := "#!/usr/bin/env bash\n" +
		"echo $$ >> '" + pids + "'\n" +
		"exec -a \"satmux-flight " + token + " $*\" sleep 120\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		panic(err)
	}
	executable = func() (string, error) { return stub, nil }
	code := m.Run()
	endStandIns(pids, token)
	os.RemoveAll(dir)
	os.Exit(code)
}

// endStandIns kills the stand-ins listed in the file, each only while its command line still carries this run's
// token.
func endStandIns(path, token string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, f := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(f)
		if err != nil || pid <= 1 {
			continue
		}
		if out, err := exec.Command("ps", "-p", fmt.Sprint(pid), "-o", "command=").Output(); err == nil && strings.Contains(string(out), token) {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}
