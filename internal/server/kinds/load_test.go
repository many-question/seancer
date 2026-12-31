package kinds

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/many-question/seancer/internal/proto"
)

func TestPyRun(t *testing.T) {
	basic, _ := New("basic", nil)
	if basic.Load(nil, true, "http://localhost") == nil {
		t.Fatal("registered on basic")
	}
	r, _ := New("cgroup_bwrap", func() error { return nil })
	if r.Load(nil, true, "") == nil {
		t.Fatal("missing URL accepted")
	}
	if err := r.Load(nil, true, "http://localhost"); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{}`, `{"code":"x","script":"s"}`, `{"script":"missing"}`, `{"code":null}`, `{"code":"x","args":[null]}`, `{"code":"","python":""}`, `{"code":"","args":{}}`} {
		_, e := r.Validate(proto.TaskRequest{Kind: "py.run", Mode: proto.Call, Params: json.RawMessage(raw)}, nil, false)
		if e == nil || e.Code != proto.BadRequest {
			t.Fatal(raw, e)
		}
	}
	for _, mode := range []proto.Mode{proto.Call, proto.Batch, proto.Service} {
		v, e := r.Validate(proto.TaskRequest{Kind: "py.run", Mode: mode, Inputs: map[string]proto.InputRef{"s": {}}, Params: json.RawMessage(`{"script":"s","args":["ok"]}`)}, nil, false)
		if e != nil || v == nil || *v != "1" {
			t.Fatal(e)
		}
	}
}

func TestExternalManifest(t *testing.T) {
	dir := t.TempDir()
	for _, extra := range []string{"", "grant_task_token=true", "requires_sandbox=true", "licenses=['x']", "required_resources=[{type='tool'}]", "unknown=true"} {
		data := "kind='example'\ntitle='Example'\ndescription='test'\nexec=['true']\nmodes=['service']\n" + extra
		if err := os.WriteFile(filepath.Join(dir, "manifest.toml"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		r, _ := New("basic", nil)
		if err := r.Load([]string{dir}, false, "http://localhost"); (err == nil) != (extra == "") {
			t.Fatal(extra, err)
		}
	}
}

func TestManifestEnv(t *testing.T) {
	dir := t.TempDir()
	const base = "kind='example'\ntitle='Example'\ndescription='test'\nexec=['true']\nmodes=['call']\nenv="
	load := func(env string) (*Registry, error) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "manifest.toml"), []byte(base+env), 0600); err != nil {
			t.Fatal(err)
		}
		r, _ := New("basic", nil)
		return r, r.Load([]string{dir}, false, "")
	}
	for _, env := range []string{`{""="x"}`, `{"A=B"="x"}`, `{"A\u0000"="x"}`, `{A="x\u0000"}`, `{SEANCER_TOKEN="x"}`, `{A=1}`} {
		if _, err := load(env); err == nil {
			t.Fatal("accepted", env)
		}
	}
	r, err := load(`{Z="private", A="", SPECTRE_ARGS="+preset=cx"}`)
	m, _ := r.Lookup("example")
	if err != nil || !slices.Equal(m.EnvList(), []string{"A=", "SPECTRE_ARGS=+preset=cx", "Z=private"}) {
		t.Fatal(m.Env, err)
	}
	k, _ := r.Get("example")
	for _, v := range []any{k, r.List()} {
		b, err := json.Marshal(v)
		if err != nil || bytes.Contains(b, []byte(`"env"`)) || bytes.Contains(b, []byte("private")) {
			t.Fatal(string(b), err)
		}
	}
}

func TestLiveTaskRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.json")
	for _, bad := range []string{"", "param", "kind", "empty", "escape", "absolute", "fallback", "env", "token", "py.run"} {
		spec := &LiveTaskRead{Param: "target", AllowedKinds: []string{"sim.spectre"}, Subpath: "raw", Env: "SEANCER_LIVE_RAW"}
		m := map[string]any{"kind": "reader", "title": "Reader", "description": "Reader", "exec": []string{"reader"}, "modes": []string{"call"}, "live_task_read": spec}
		switch bad {
		case "param":
			spec.Param = ""
		case "kind":
			spec.AllowedKinds = []string{"../bad"}
		case "empty":
			spec.AllowedKinds = nil
		case "escape":
			spec.Subpath = "raw/../other"
		case "fallback":
			spec.FallbackSubpath = "../bad"
		case "absolute":
			spec.Subpath = "/raw"
		case "env":
			spec.Env = "PATH"
		case "token":
			m["grant_task_token"] = true
		case "py.run":
			m["kind"] = bad
		}
		raw, _ := json.Marshal(m)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := readManifest(path)
		if (err != nil) != (bad != "") {
			t.Fatal(bad, err)
		}
		wire, _ := json.Marshal(got.Kind)
		if bytes.Contains(wire, []byte("SEANCER_LIVE")) {
			t.Fatal(string(wire))
		}
	}
}
