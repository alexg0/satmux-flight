package backend

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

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
			if _, err := s.Up(context.Background(), "KEYKEYKEY"); err == nil {
				t.Fatal("up succeeded without recording the relay version")
			}
			pid := filepath.Join(home, ".satmux-flight", "pid")
			_, statErr := os.Stat(pid)
			if stubborn {
				if statErr != nil {
					t.Fatalf("the process record was discarded while the relay still ran: %v", statErr)
				}
				if !relayAnswers(s.Port) {
					t.Fatal("test setup: the relay should still be running")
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
