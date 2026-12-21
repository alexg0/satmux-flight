package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// flyStateFile is where the fly backend keeps everything this computer remembers about its nodes.
func flyStateFile(home string) string { return filepath.Join(stateDir(home), "fly", "state.json") }

// flyState reads that file as plain JSON, so a test names the keys a person sees in it. A missing file reads as
// empty.
func flyState(home string) map[string]any {
	m := map[string]any{}
	if b, err := os.ReadFile(flyStateFile(home)); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

// seedFly merges fields into the fly state file: a nil value removes a key, a map adds its entries to the ones
// there and a list adds the names it lacks.
func seedFly(t *testing.T, home string, fields map[string]any) {
	t.Helper()
	m := flyState(home)
	for k, v := range fields {
		switch nv := v.(type) {
		case nil:
			delete(m, k)
		case map[string]string:
			cur, _ := m[k].(map[string]any)
			if cur == nil {
				cur = map[string]any{}
			}
			for name, val := range nv {
				cur[name] = val
			}
			m[k] = cur
		case []string:
			cur, _ := m[k].([]any)
			for _, name := range nv {
				if !slices.Contains(cur, any(name)) {
					cur = append(cur, name)
				}
			}
			m[k] = cur
		default:
			m[k] = v
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(flyStateFile(home)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flyStateFile(home), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// flyString reads one top-level string of the fly state, "" when it is absent.
func flyString(home, key string) string {
	s, _ := flyState(home)[key].(string)
	return s
}
