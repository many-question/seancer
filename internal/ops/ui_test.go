package ops

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpsUI(t *testing.T) {
	m, r := fixture(t)
	h := m.handler("http://127.0.0.1:1234", "session")
	call := func(method, path, key, origin, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
		req.Header.Set("X-Seancer-Key", key)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal(path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	call("GET", "fleet", "", "", "", 401)
	call("POST", "service/restart", "wrong", "http://localhost:1234", `{"all":true}`, 401)
	for _, bad := range []string{"https://localhost:1234", "http://localhost:5678", "http://example.org:1234", "http://tauri.localhost"} {
		call("POST", "service/stop", "session", bad, `{"all":true}`, 403)
	}
	call("POST", "service/stop", "session", "", `{"unexpected":true}`, 400)
	call("POST", "service/restart", "session", "", `{}`, 400)
	call("POST", "users/alice/state", "session", "", `{}`, 400)
	call("POST", "deploy/bin", "session", "", `{"node":"entry","path":"missing"}`, 400)
	if len(r.calls) != 0 {
		t.Fatal("invalid request reached SSH")
	}
	for _, endpoint := range []string{"fleet", "users?node=entry", "users/alice/keys", "logs/entry?lines=20", "pdks"} {
		body := call("GET", endpoint, "session", "http://[::1]:1234", "", 200)
		if !strings.Contains(body, `"ok":true`) || strings.Contains(body, "/site/") || strings.Contains(body, "entry-host") {
			t.Fatal(endpoint, body)
		}
	}
	for endpoint, payload := range map[string]string{"users": `{"user":"alice","quota":"1GiB"}`, "users/alice/state": `{"enabled":false}`, "users/alice/credit": `{"op":"add","amount":"12"}`, "users/alice/budget": `{"cap":"default"}`, "users/alice/quota": `{"quota":"default"}`, "users/alice/keys": `{"desc":"test"}`, "keys/abcdef12/revoke": `{}`, "service/start": `{"node":"entry"}`, "service/restart": `{"all":true}`, "service/stop": `{"node":"worker-a"}`} {
		body := call("POST", endpoint, "session", "http://localhost:1234", payload, 200)
		if !strings.Contains(body, `"ok":true`) || strings.Contains(body, `"token"`) != (endpoint == "users/alice/keys") {
			t.Fatal(endpoint, body)
		}
	}
	dir := t.TempDir()
	for kind, content := range map[string]string{"bin": "\x7fELFtest", "adapter": "pass"} {
		path := filepath.Join(dir, "run.py")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if kind == "adapter" {
			path = dir
		}
		b, _ := json.Marshal(Options{Path: path, All: true, Restart: true})
		body := call("POST", "deploy/"+kind, "session", "http://localhost:1234", string(b), 200)
		var res Result
		if json.Unmarshal([]byte(body), &res) != nil || !res.OK || len(res.Results) != 2 || res.Results[0].Node != "worker-a" || strings.Count(body, `"sha256"`) != 2 {
			t.Fatal(body)
		}
	}

}

func TestOpsLifecycle(t *testing.T) {
	m, _ := fixture(t)
	if err := m.Serve(t.Context(), "0.0.0.0:0", false, false, strings.NewReader(""), io.Discard); err == nil {
		t.Fatal("public listener accepted")
	}
	in, stdin := io.Pipe()
	stdout, out := io.Pipe()
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() { done <- m.Serve(ctx, "", true, true, in, out); out.Close() }()
	var boot struct {
		Origin, URL, Key string
		Panel            bool
	}
	if err := json.NewDecoder(stdout).Decode(&boot); err != nil || !boot.Panel || len(boot.Key) != 64 || boot.URL != boot.Origin+"/?shell=panel#key="+boot.Key {
		t.Fatal("invalid startup", err)
	}
	for _, p := range []string{"/", "/app.css", "/app.js", "/api/fleet"} {
		req, _ := http.NewRequestWithContext(ctx, "GET", boot.Origin+p, nil)
		req.Header.Set("X-Seancer-Key", boot.Key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatal(p, res.Status)
		}
	}
	stdin.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("did not exit on EOF")
	}
}
