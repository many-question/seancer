package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func setup(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("SEANCER_CONFIG", filepath.Join(dir, "user.toml"))
	return dir
}

func write(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLayers(t *testing.T) {
	dir := setup(t)
	c, err := Load()
	if err != nil || c.Client.DefaultWait != Duration(10*time.Second) || c.Client.AutoFetch != proto.MiB || c.Routing.Locality.MaxTransfer != 2*proto.GiB || c.Routing.Affinity.Key != "label:campaign" || c.Routing.Affinity.TTL != Duration(7*24*time.Hour) || c.Retry.MaxAttempts != 2 {
		t.Fatal(c, err)
	}
	write(t, "user.toml", `
[client]
default_wait="2m"
state_dir="~/state"
auto_fetch="1.5MiB"
[[servers]]
name="hz"
url="https://example.org:443///"
key_env="TEST_KEY"
[[servers]]
name="sh"
url="http://localhost"
key_cmd="echo commandSecret"
[[servers]]
name="bj"
url="https://localhost"
key="directSecret"
[routing]
order=["hz","sh"]
strategy="priority"
[routing.affinity]
key="label:campaign"
[[rules]]
match={kind="sim.*"}
defaults={params={a=1,b=2},resources={cpu=2,memory="1.5GiB"},labels={group="old"}}
servers={allow=["hz","sh"]}
retry={max_attempts=4}
`)
	write(t, ".seancer.toml", "[client]")
	child := filepath.Join(dir, "p")
	if err = os.MkdirAll(filepath.Join(child, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(child, ".seancer.toml"), `
[routing]
order=["sh"]
start_grace="1m"
[pack]
absolute_paths="copy"
external_paths=["~/tools"]
[[rules]]
match={kind="sim.*",mode="batch",labels={"camp*"="a*"}}
defaults={params={b=3},resources={cpu=8,max_runtime="2h"},labels={group="new"}}
servers={deny=["hz"]}
routing={locality={allow_transfer=true},quote_timeout="5s"}
retry={confirm_retries=0,switch_server=false}
`)
	t.Chdir(filepath.Join(child, "nested"))
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	if len(c.Rules) != 2 || len(c.Routing.Order) != 1 || c.Routing.Order[0] != "sh" || c.Client.StateDir != filepath.Join(home, "state") || c.Client.AutoFetch != 1572864 || c.Servers[0].URL != "https://example.org:443" || c.Pack.ExternalPaths[0] != filepath.Join(home, "tools") {
		t.Fatalf("%+v", c)
	}
	t.Setenv("TEST_KEY", "envSecret")
	for i, want := range []string{"envSecret", "commandSecret", "directSecret"} {
		got, err := c.Servers[i].Token(t.Context())
		if err != nil || got != want {
			t.Fatalf("credential %d: %v", i, err)
		}
	}
	task := Match{"sim.test", proto.Batch, map[string]string{"campaign": "a/b", "group": "explicit"}}
	e, err := c.Resolve(task, map[string]any{"a": 9}, proto.Resources{CPU: 12}, Overrides{Strategy: "cheapest_available", Server: "sh"})
	if err != nil || e.Routing.Strategy != "cheapest_available" || e.Routing.QuoteTimeout != Duration(5*time.Second) || !e.Routing.Locality.AllowTransfer || e.Retry != (Retry{0, 4, false}) || e.Resources != (proto.Resources{CPU: 12, MemoryMB: 1536, MaxRuntimeS: 7200}) || e.Params["a"] != 9 || e.Params["b"] != int64(3) || e.Labels["group"] != "explicit" || len(e.Policy.Allow) != 2 || len(e.Policy.Deny) != 1 {
		t.Fatalf("%+v %v", e, err)
	}
	if !e.Allows("sh") || e.Allows("hz") {
		t.Fatal("server policy")
	}
	task.Mode = proto.Call
	other, err := c.Resolve(task, nil, proto.Resources{}, Overrides{})
	if err != nil || other.Resources.CPU != 2 || other.Routing.Locality.AllowTransfer || other.Routing.Strategy != "priority" {
		t.Fatal(other, err)
	}
	b, err := json.Marshal(e)
	if err != nil || strings.Contains(string(b)+fmt.Sprintf("%+v %#v", c, c), "Secret") {
		t.Fatal("credentials leaked or export failed")
	}
}

func TestValidation(t *testing.T) {
	setup(t)
	for _, data := range []string{"[client]", "[[servers]]", "client.default_wait='1s'", "servers=[]", "[routing]\ntypo=1", "[[rules]]\nretry={wrong=true}", "[routing]\nstrategy='bad'", "[routing]\nquote_timeout='1y'", "[pack]\nabsolute_paths='oops'"} {
		write(t, ".seancer.toml", data)
		if _, err := Load(); err == nil {
			t.Errorf("accepted %s", data)
		}
	}
	write(t, ".seancer.toml", "[routing]\nallow_override=false")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Resolve(Match{}, nil, proto.Resources{}, Overrides{Server: "hz"}); err == nil {
		t.Fatal("override allowed")
	}
	for _, data := range []string{"[client]\nunknown=1", "[[servers]]\nname='a:b'\nurl='http://ok'", "[[servers]]\nname='hz'\nurl='ftp://bad'", strings.Repeat("[[servers]]\nname='hz'\nurl='http://ok'\n", 2)} {
		write(t, "user.toml", data)
		if _, err = Load(); err == nil {
			t.Errorf("accepted %s", data)
		}
	}
}

func TestMCP(t *testing.T) {
	setup(t)
	c, err := Load()
	if err != nil || c.MCP.AllowPurge || len(c.MCP.ExposeKinds) != 0 || c.MCP.MaxWait != Duration(30*time.Second) {
		t.Fatal(c.MCP, err)
	}
	write(t, "user.toml", "[mcp]\nmax_wait='0s'")
	if _, err = Load(); err == nil {
		t.Fatal("accepted zero max_wait")
	}
	write(t, "user.toml", "[mcp]\nallow_purge=true\nmax_wait='2m'\nexpose_kinds=['echo']")
	c, err = Load()
	if err != nil || !c.MCP.AllowPurge || c.MCP.MaxWait != Duration(2*time.Minute) || len(c.MCP.ExposeKinds) != 1 {
		t.Fatal(c.MCP, err)
	}
	write(t, ".seancer.toml", "[mcp]\nmax_wait='4s'\nallow_purge=false")
	c, err = Load()
	if err != nil || c.MCP.AllowPurge || c.MCP.MaxWait != Duration(4*time.Second) || len(c.MCP.ExposeKinds) != 1 {
		t.Fatal(c.MCP, err)
	}
}

func TestSaveUserServers(t *testing.T) {
	setup(t)
	file, _ := UserConfigPath()
	write(t, file, `[client]
default_wait="2m"
[routing]
strategy="priority"
[retry]
max_attempts=4
[pack]
absolute_paths="copy"
[mcp]
max_wait="25s"
[[rules]]
match={kind="sim.*"}
defaults={params={a=1}}
[[servers]]
name="aa"
url="https://one"
key="hidden"
[[servers]]
name="bb"
url="https://two"
key_cmd="echo hidden"
`)
	write(t, ".seancer.toml", "[routing]\nstart_grace='9s'")
	before, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	rows := []ServerUpdate{{Name: "aa", URL: "https://one", KeepSecret: true, Disabled: true}, {Name: "bb", URL: "https://two", KeepSecret: true}}
	if err = SaveUserServers(file, rows); err != nil {
		t.Fatal(err)
	}
	after, err := Load()
	before.Servers[0].Disabled = true
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal(after, err)
	}
	if b, _ := os.ReadFile(".seancer.toml"); string(b) != "[routing]\nstart_grace='9s'" {
		t.Fatal("project modified")
	}
	if fi, _ := os.Stat(file); runtime.GOOS != "windows" && fi.Mode().Perm() != 0600 {
		t.Fatal(fi.Mode())
	}
	saved, _ := os.ReadFile(file)
	for _, bad := range []ServerUpdate{{Name: "a"}, {Name: "a/b"}, {Name: "a:b"}, {Name: "a b"}, {URL: "ftp://bad"}, {URL: "http://user@bad"}, {URL: "http://bad?x"}, {URL: "http://bad#x"}, {Key: "x", KeyCmd: "y"}, {Name: "aa"}} {
		if bad.Name == "" {
			bad.Name = "cc"
		}
		if bad.URL == "" {
			bad.URL = "http://ok"
		}
		if SaveUserServers(file, append(rows, bad)) == nil {
			t.Fatal("accepted invalid server")
		}
		if b, _ := os.ReadFile(file); !bytes.Equal(saved, b) {
			t.Fatal("failed save changed file")
		}
	}
	rows[0].KeyEnv = "TOKEN"
	rows[1].Key = "replacement"
	if err = SaveUserServers(file, rows); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(file); bytes.Contains(b, []byte("hidden")) {
		t.Fatal("old secrets retained")
	}
	if err = SaveUserServers(file, nil); err != nil {
		t.Fatal(err)
	}
	if c, e := Load(); e != nil || len(c.Servers) != 0 {
		t.Fatal(e)
	}
}
