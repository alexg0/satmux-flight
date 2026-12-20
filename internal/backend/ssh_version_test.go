package backend

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// stopFixtureRelay ends the stand-in relay this test started. The relay wrote its own pid to a file the test owns
// (not the product's record, which is what the test may find missing), and the pid is signalled only while its
// command line is still the stand-in's on this test's port, so a recycled pid is never touched. It needs no lsof.
func stopFixtureRelay(t *testing.T, ownPID string, port int) {
	t.Helper()
	b, err := os.ReadFile(ownPID)
	if err != nil {
		return // the relay never started
	}
	pid := strings.TrimSpace(string(b))
	args, _ := exec.Command("ps", "-p", pid, "-o", "args=").Output()
	if strings.Contains(string(args), "--listen :"+strconv.Itoa(port)) && strings.Contains(string(args), "relay") {
		_ = exec.Command("kill", "-9", pid).Run()
	}
}

func relayAnswers(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err == nil {
		c.Close()
	}
	return err == nil
}

// Intent (review: keep the process record until the owned process has exited): when the relay's version cannot
// be recorded, the start fails; a relay that stops is cleaned up, but one that ignores the stop request keeps
// its pid record, and a later Down still finds and ends it.
func TestSSHUpKeepsTheProcessRecordUntilTheRelayHasExited(t *testing.T) {
	for name, stubborn := range map[string]bool{"relay stops": false, "relay ignores the request": true} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("FAKE_REMOTE_HOME", home)
			t.Setenv("FAKE_BREAK_VERSION", "1")
			if stubborn {
				t.Setenv("FAKE_IGNORE_TERM", "1")
			}
			fakessh, _ := filepath.Abs("testdata/fakessh.sh")
			fakerelay, _ := filepath.Abs("testdata/fakerelay.sh")
			s := &SSH{Host: "me@vps.example.com", Dir: ".satmux-flight", Binary: fakerelay, Port: freePort(t), SSHBin: fakessh}
			ownPID := filepath.Join(t.TempDir(), "relay-own-pid")
			t.Setenv("FAKE_RELAY_OWN_PID", ownPID)
			t.Cleanup(func() { stopFixtureRelay(t, ownPID, s.Port) })
			if _, err := s.Up(context.Background(), "KEYKEYKEY"); err == nil {
				t.Fatal("up succeeded without recording the relay version")
			}
			pid := filepath.Join(home, ".satmux-flight", "pid")
			_, statErr := os.Stat(pid)
			if stubborn {
				if statErr != nil {
					t.Errorf("the process record was discarded while the relay still ran: %v", statErr)
				}
				if !relayAnswers(s.Port) {
					t.Fatal("test setup: the relay should still be running")
				}
				if statErr != nil {
					return // the cleanup above ends the fixture; Down cannot find it without the record
				}
				t.Setenv("FAKE_BREAK_VERSION", "")
				if _, err := s.Down(context.Background(), 0); err != nil {
					t.Fatalf("a later stop could not end the relay: %v", err)
				}
				time.Sleep(300 * time.Millisecond)
				if relayAnswers(s.Port) {
					t.Error("the relay is still running after Down")
				}
			} else if !os.IsNotExist(statErr) {
				t.Errorf("the record of a stopped relay was kept: %v", statErr)
			}
		})
	}
}
