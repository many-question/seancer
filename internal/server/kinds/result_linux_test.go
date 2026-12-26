package kinds

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFinalize(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("/etc", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := Finalize(dir, "py.run", "id"); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"outputs":{"file":"link/hosts"}}`, `{"outputs":{"file":"../file"}}`, `{"verdict":"bogus"}`, `{"summary":"` + strings.Repeat("a", 65535) + `"}`} {
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Finalize(dir, "py.run", "id"); err == nil {
			t.Fatal("accepted invalid result")
		}
	}
}
