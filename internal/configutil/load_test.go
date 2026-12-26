package configutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExamples(t *testing.T) {
	const client = `[client]
default_wait = "10s"
auto_fetch = "1MiB"
state_dir = "~/.local/state/seancer"
[[servers]]
name = "hz-a"
url = "https://eda-hz-a.corp.example:8443"
key_env = "SEANCER_KEY_HZ_A"`
	var c struct {
		Client struct {
			DefaultWait string `toml:"default_wait"`
			AutoFetch   string `toml:"auto_fetch"`
			StateDir    string `toml:"state_dir"`
		}
		Servers []struct {
			Name, URL string
			KeyEnv    string `toml:"key_env"`
		}
	}
	path := filepath.Join(t.TempDir(), "client.toml")
	if err := os.WriteFile(path, []byte(client), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Load(path, &c, true); err != nil || c.Client.DefaultWait != "10s" || len(c.Servers) != 1 || c.Servers[0].KeyEnv != "SEANCER_KEY_HZ_A" {
		t.Fatal(c, err)
	}
	const server = `[quotes]
ttl_s = 600
max_tasks_per_quote = 200
implicit_max_tasks = 20`
	var s struct {
		Quotes struct {
			TTL      int `toml:"ttl_s"`
			Max      int `toml:"max_tasks_per_quote"`
			Implicit int `toml:"implicit_max_tasks"`
		}
	}
	if err := Decode(strings.NewReader(server), &s, true); err != nil || s.Quotes.TTL != 600 || s.Quotes.Implicit != 20 {
		t.Fatal(s, err)
	}
	for _, strict := range []bool{false, true} {
		if err := Decode(strings.NewReader(server+"\nunknown=1"), &s, strict); (err != nil) != strict {
			t.Fatal(strict, err)
		}
		if err := Decode(strings.NewReader("[quotes]\nttl_s='bad'"), &s, strict); err == nil {
			t.Fatal("wrong type accepted")
		}
	}
	if err := Load(path+".missing", &c, true); err == nil {
		t.Fatal("missing file")
	}
}
