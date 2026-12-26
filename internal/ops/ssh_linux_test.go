package ops

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual stdin, Bash, Python and coreutils paths without a network
// connection or access to the host's service manager.
func TestRemoteScripts(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("requires python3")
	}
	dir := t.TempDir()
	put := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	opts := `#!/bin/bash
set -eu
[[ $1 == -o && $2 == BatchMode=yes && $3 == -o && $4 == ConnectTimeout=10 ]]
`
	put("ssh", opts+`[[ $# == 6 && $5 == entry-host && $6 == "$EXPECTED_SHELL" ]]
exec /bin/sh -c "$6"
`)
	put("scp", opts+`[[ $# == 7 && $5 == -- && $7 == entry-host:* ]]
cp -- "$6" "${7#*:}"
`)
	put("systemctl", `#!/bin/bash
[[ $1 == --user && $2 == show ]] || exit 1
printf '%s\n' ActiveState=active SubState=running UnitFileState=enabled MainPID=42 NRestarts=2
`)
	t.Setenv("EXPECTED_SHELL", `tr -d '\r' | bash -s`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	m, _ := fixture(t)
	m.Runner = SSH{}
	n := &m.Fleet.Nodes[0]
	n.Env = put("service.env", "CHECK_ENV=ok\necho ignored\n")
	n.Data = dir
	db := dir + "/custom.db"
	n.Config = put("server.toml", fmt.Sprintf("[server]\nname=\"entry\"\nlisten=\"127.0.0.1:0\"\ndata_root=%q\ndb_path=%q\n", dir, db))
	n.Adapter = dir
	put("run.py", "pass")
	put("manifest.json", "local")
	n.PDKRoot = dir
	if err := os.Mkdir(dir+"/example28", 0700); err != nil {
		t.Fatal(err)
	}
	put("example28/model", "private contents")
	n.PDKs = put("pdks.json", fmt.Sprintf(`{"example28":{"root":%q,"variants":{"low":{"corners":{"tt":{},"ff":{}}}}}}`, dir+"/example28"))
	run := func(action string, opts Options) any {
		t.Helper()
		opts.Node = "entry"
		result, err := m.Execute(t.Context(), action, opts)
		if err != nil {
			t.Fatal(err)
		}
		if !result.OK {
			t.Fatalf("%s: %v %v", action, err, result.Results[0].Error)
		}
		return result.Results[0].Data
	}
	n.Bin = os.Getenv("SEANCERD_TEST_BINARY")
	if n.Bin == "" {
		n.Bin = put("seancerd", `#!/bin/bash
[[ $CHECK_ENV == ok ]] || exit 1
if [[ $1 == --version ]]; then echo seancerd; else echo '`+statusLine+`'; fi
`)
		err := exec.Command("python3", "-c", `import sqlite3,sys
db=sqlite3.connect(sys.argv[1])
db.executescript("""
CREATE TABLE users(user_id,username,disabled,quota_bytes,created_at);
CREATE TABLE api_keys(key_id,user_id,revoked_at);
INSERT INTO users VALUES(1,'alice',0,NULL,'2026-01-01');
INSERT INTO api_keys VALUES(1,1,NULL),(2,1,'2026-01-02');
""")`, db).Run()
		if err != nil {
			t.Fatal(err)
		}
	} else {
		run("user create", Options{User: "alice", Quota: "10GiB"})
		run("key create", Options{User: "alice", Desc: "test ' key"})
		keys := run("key list", Options{User: "alice"}).([]object)
		if len(keys) != 1 || keys[0]["description"] != "test ' key" {
			t.Fatal("invalid key list")
		}
		run("key revoke", Options{User: keys[0]["key_id"].(string)})
		run("key create", Options{User: "alice"})
	}
	n.Spectre = n.Bin
	d := run("status", Options{}).(object)
	if d["systemd"].(object)["main_pid"] != float64(42) || d["spectre_executable"] != true || len(d["adapter_sha256"].(string)) != 64 || d["disk"].(object)["available_bytes"] == nil {
		t.Fatal(d)
	}
	users := run("user list", Options{}).([]object)
	if len(users) != 1 || users[0]["username"] != "alice" || users[0]["active_keys"] != float64(1) || users[0]["disabled"] != false {
		t.Fatal(users)
	}
	pdks := run("pdk list", Options{}).([]object)
	if len(pdks) != 1 || pdks[0]["file_count"] != float64(1) || pdks[0]["corner_count"] != float64(2) || pdks[0]["variant_count"] != float64(1) {
		t.Fatal(pdks)
	}
	b, _ := json.Marshal([]any{d, pdks})
	if strings.Contains(string(b), dir) || strings.Contains(string(b), "private contents") || strings.Contains(string(b), "ignored") {
		t.Fatal("private data returned")
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "run.py"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	run("deploy adapter", Options{Path: src})
	for file, want := range map[string]string{"run.py": "new", "manifest.json": "local"} {
		got, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || string(got) != want {
			t.Fatal(file, err)
		}
	}
}
