package cli

import (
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
// background process. The stand-in exits at once when any argument is the reaper's (global flags can come first);
// otherwise it shows the command line it was given, which is all the tests read of it, and sleeps. It is a
// bash script because only bash can set the name a process shows (`exec -a`). It records its pid, and the run
// ends whatever is still alive, so a failed test leaves no stray process behind.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "satmux-flight-self")
	if err != nil {
		panic(err)
	}
	stub := filepath.Join(dir, "satmux-flight")
	pids := filepath.Join(dir, "pids")
	script := "#!/usr/bin/env bash\n" +
		"for a in \"$@\"; do [ \"$a\" = _reap ] && exit 0; done\n" +
		"echo $$ >> '" + pids + "'\n" +
		"exec -a \"satmux-flight $*\" sleep 120\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		panic(err)
	}
	executable = func() (string, error) { return stub, nil }
	code := m.Run()
	endStandIns(pids)
	os.RemoveAll(dir)
	os.Exit(code)
}

// endStandIns kills the stand-ins listed in the file, each only while its command line is still the one the
// stand-in set, so a pid reused by an unrelated program is never signaled.
func endStandIns(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, f := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(f)
		if err != nil || pid <= 1 {
			continue
		}
		if out, err := exec.Command("ps", "-p", fmt.Sprint(pid), "-o", "command=").Output(); err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "satmux-flight ") {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}
