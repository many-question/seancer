package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSandboxAdmission(t *testing.T) {
	for name, settings := range map[string]string{
		"basic":       "internal_url='http://127.0.0.1:8080'\n[kinds]\nenable_builtin_py_run=true",
		"missing-url": "[backend]\nisolation='cgroup_bwrap'\n[kinds]\nenable_builtin_py_run=true",
		"unwritable":  "[backend]\nisolation='cgroup_bwrap'\ncgroup_root='/sys/fs/cgroup/cgroup.procs'",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			conf := filepath.Join(root, "server.toml")
			if err := os.WriteFile(conf, []byte(fmt.Sprintf("[server]\nlisten='127.0.0.1:0'\ndata_root=%q\n%s\n", root, settings)), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, os.Args[0], "serve", "--config", conf).CombinedOutput()
			if err == nil || ctx.Err() != nil || !strings.Contains(string(out), "cgroup") && !strings.Contains(string(out), "sandbox mount") {
				t.Fatalf("%v %s", err, out)
			}
		})
	}
}
