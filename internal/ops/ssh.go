package ops

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

type Runner interface {
	Run(ctx context.Context, host, script string) ([]byte, error)
	Copy(ctx context.Context, host, local, remote string) error
}

type SSH struct{}

const remoteShell = `tr -d '\r' | bash -s`

func command(ctx context.Context, tool string, args ...string) *exec.Cmd {
	opts := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}
	return exec.CommandContext(ctx, tool, append(opts, args...)...)
}

// OpenSSH reserves 255 for connection failures. Other positive exit
// codes come from a command on a reachable host.
func remoteFailure(err error) bool {
	var e *exec.ExitError
	return errors.As(err, &e) && e.ExitCode() > 0 && e.ExitCode() != 255
}

func (SSH) Run(ctx context.Context, host, script string) ([]byte, error) {
	cmd := command(ctx, "ssh", host, remoteShell)
	cmd.Stdin = strings.NewReader("set -eo pipefail\n" + script + "\n")
	// Remote stderr and partial stdout can contain private configuration.
	out, err := cmd.Output()
	if err != nil {
		if remoteFailure(err) {
			return nil, fmt.Errorf("remote command failed: %w", err)
		}
		return nil, fmt.Errorf("SSH failed: %w", err)
	}
	return out, nil
}

func (SSH) Copy(ctx context.Context, host, local, remote string) error {
	file, err := filepath.Abs(local)
	if err != nil {
		return err
	}
	return command(ctx, "scp", "--", file, host+":"+remote).Run()
}

func quote(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\"'\"'") + "'" }
func words(args ...string) string {
	var parts []string
	for _, a := range args {
		parts = append(parts, quote(a))
	}
	return strings.Join(parts, " ")
}
func (n Node) environment() string {
	if n.Env == "" {
		return ""
	}
	return "set -a\nsource " + quote(n.Env) + " >/dev/null\nset +a\n"
}
func (n Node) admin(args ...string) string {
	return n.environment() + words(n.Bin, "admin", "--config", n.Config) + " " + words(args...)
}
func (n Node) privileged() string {
	if n.SudoSSH != "" {
		return n.SudoSSH
	}
	return n.SSH
}
func (n Node) system(tool, line string) (string, string) {
	if n.Scope == "user" {
		return n.SSH, `export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"` + "\n" + tool + " --user " + line
	}
	return n.privileged(), "sudo -n " + tool + " " + line
}
