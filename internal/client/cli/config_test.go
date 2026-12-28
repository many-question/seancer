package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/many-question/seancer/internal/client/config"
)

func TestConfigCommands(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	file := filepath.Join(dir, "new", "config.toml")
	t.Setenv("SEANCER_CONFIG", file)
	run := func(code int, args ...string) object {
		t.Helper()
		raw := invoke(t, false, code, append([]string{"config", "--json"}, args...)...)
		var data object
		if strings.Contains(raw, "private") || json.Unmarshal([]byte(raw), &data) != nil || data["ok"] != (code == 0) {
			t.Fatal(raw)
		}
		if code == 0 && data["user_config_path"] != file {
			t.Fatal(data)
		}
		return data
	}
	run(2, "add", "aa", "--url", "http://one")
	run(2, "add", "aa", "--url", "http://one", "--key", "private", "--key-env", "TEST")
	run(2, "add", "aa", "--url", "http://one", "--key", "private", "--key=private")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old; r.Close() }()
	w.WriteString("  private-token  \r\nignored\n")
	w.Close()
	server := run(0, "add", "aa", "--url", "http://one", "--key-stdin", "--disabled")["server"].(object)
	if server["disabled"] != true || server["auth_type"] != "key" || server["has_secret"] != true {
		t.Fatal(server)
	}
	run(2, "add", "aa", "--url", "http://two", "--key", "private")
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	write(t, file, string(b)+"\n[client]\ndefault_wait='2m'\n[routing]\nstrategy='priority'\n[[rules]]\nmatch={kind='echo'}\n")
	write(t, ".seancer.toml", "[pack]\nabsolute_paths='copy'")
	run(0, "add", "bb", "--url", "http://two", "--key-cmd", "echo private-command")
	run(0, "add", "aa", "--url", "https://one", "--replace")
	if run(0, "disable", "aa")["server"].(object)["disabled"] != true || run(0, "enable", "aa")["server"].(object)["disabled"] != false {
		t.Fatal("toggle")
	}
	cfg, err := config.Load()
	if err != nil || len(cfg.Servers) != 2 || cfg.Servers[0].Key != "private-token" || cfg.Servers[0].URL != "https://one" || cfg.Servers[1].KeyCmd != "echo private-command" || cfg.Routing.Strategy != "priority" || len(cfg.Rules) != 1 {
		t.Fatal("lost settings", err)
	}
	run(0, "add", "aa", "--url", "http://one", "--replace", "--key-env", "TEST")
	if run(0, "remove", "bb")["removed"] != "bb" {
		t.Fatal("remove")
	}
	for _, op := range []string{"remove", "enable", "disable"} {
		run(2, op, "bb")
	}
	b, err = os.ReadFile(file)
	if err != nil || strings.Contains(string(b), "private") || !strings.Contains(string(b), "default_wait") {
		t.Fatal("incorrect user file", err)
	}
	if b, e := os.ReadFile(".seancer.toml"); e != nil || string(b) != "[pack]\nabsolute_paths='copy'" {
		t.Fatal("modified project")
	}
	run(0, "remove", "aa")
}

func TestTLSFlags(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("SEANCER_CONFIG", filepath.Join(dir, "config.toml"))
	invoke(t, false, 0, "config", "add", "aa", "--url", "https://entry.example.org", "--key", "secret-token", "--ca-file", "private/root", "--client-cert", "private/cert", "--client-key", "private/key", "--server-name", "entry.example.org", "--proxy", "direct")
	invoke(t, false, 0, "config", "add", "bb", "--url", "http://localhost", "--key", "other")
	invoke(t, false, 0, "config", "disable", "bb")
	invoke(t, false, 0, "config", "remove", "bb")
	b := invoke(t, false, 0, "config", "show", "--effective")
	if strings.Contains(b, "private/") || strings.Contains(b, "secret-token") || !strings.Contains(b, `"tls_mode":"mtls"`) {
		t.Fatal(b)
	}
	cfg, err := config.Load()
	if err != nil || cfg.Servers[0].ClientKey != "private/key" || cfg.Servers[0].Proxy != "direct" {
		t.Fatal(err)
	}
	b = invoke(t, false, 5, "servers")
	if !strings.Contains(b, "tls_ca_invalid") || strings.Contains(b, "private/") {
		t.Fatal(b)
	}
	invoke(t, false, 2, "config", "add", "aa", "--url", "https://other", "--replace")
	invoke(t, false, 0, "config", "add", "aa", "--url", "https://entry.example.org", "--replace", "--clear-tls", "--key", "new")
	if !strings.Contains(invoke(t, true, 0, "config", "add", "--help"), "--server-name") {
		t.Fatal("missing TLS help")
	}
}
