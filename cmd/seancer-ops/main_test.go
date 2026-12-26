package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestVersionFlag(t *testing.T) {
	origVer, origCommit := version, commit
	version, commit = "0.2.0", "abc1234"
	t.Cleanup(func() { version, commit = origVer, origCommit })

	for _, flag := range []string{"--version", "-version"} {
		var out bytes.Buffer
		code := run(t.Context(), []string{flag}, strings.NewReader(""), &out, false)
		if code != 0 {
			t.Fatalf("%s: exit %d, want 0", flag, code)
		}
		if got, want := out.String(), "seancer-ops 0.2.0 (commit abc1234)\n"; got != want {
			t.Fatalf("%s: got %q, want %q", flag, got, want)
		}
	}
}
