package ui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/router"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

func setup(t *testing.T) *service {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("SEANCER_CONFIG", filepath.Join(dir, "config.toml"))
	st, err := state.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s := &service{Router: &router.Router{State: st}}
	s.Config.Client.StateDir = dir
	return s
}

func TestLifecycle(t *testing.T) {
	s := setup(t)
	for _, addr := range []string{"0.0.0.0:0", "[::]:0", ":0", "example.com:0"} {
		if Serve(t.Context(), s.Router, addr, false, false, strings.NewReader(""), io.Discard) == nil {
			t.Fatal(addr)
		}
	}
	in, stdin := io.Pipe()
	stdout, out := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- Serve(t.Context(), s.Router, "localhost:0", true, true, in, out); out.Close() }()
	var boot struct {
		URL, Origin, Key string
		Panel            bool
	}
	if err := json.NewDecoder(stdout).Decode(&boot); err != nil || len(boot.Key) != 64 || !boot.Panel || boot.URL != boot.Origin+"/?shell=panel#key="+boot.Key {
		t.Fatal("startup", err)
	}
	for _, tc := range []struct {
		path, key, origin string
		want              int
	}{
		{"/", "", "", 200}, {"/shells/local.js", "", "", 200}, {"/api/overview", "", "", 401}, {"/api/overview", "bad", "", 401}, {"/api/overview", boot.Key, "http://other", 403}, {"/api/overview", boot.Key, boot.Origin, 200}, {"/api/run", boot.Key, "", 404}} {
		req, _ := http.NewRequest("GET", boot.Origin+tc.path, nil)
		req.Header.Set("X-Seancer-Key", tc.key)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		res, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		res.Body.Close()
		if res.StatusCode != tc.want || strings.HasPrefix(tc.path, "/api/") && res.Header.Get("Cache-Control") != "no-store" {
			t.Fatal(tc.path, res.Status)
		}
	}
	// Leave a live request blocked upstream while closing the host pipe.
	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/info" {
			send(w, proto.Info{InstanceID: "id", User: "alice"})
			return
		}
		close(started)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	req, _ := http.NewRequest("PUT", boot.Origin+"/api/config/servers", strings.NewReader(`{"servers":[{"name":"aa","url":"`+upstream.URL+`","key":"token"}]}`))
	req.Header.Set("X-Seancer-Key", boot.Key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	req, _ = http.NewRequest("GET", boot.Origin+"/api/events?follow=1", nil)
	req.Header.Set("X-Seancer-Key", boot.Key)
	stream, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("stream not started")
	}
	stdin.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("orphaned service")
	}
}

func TestAPI(t *testing.T) {
	s := setup(t)
	var deleted, canceled atomic.Bool
	const dir = "echo/tsk_one/"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sensitive" {
			http.Error(w, "sensitive", 401)
			return
		}
		switch r.URL.Path {
		case "/v1/info":
			send(w, object{"instance_id": "new", "user": "alice", "protocol": "v1", "server_version": "1.2.3"})
		case "/v1/usage":
			send(w, proto.Usage{Storage: proto.StorageUsage{UsedBytes: 1024}})
		case "/v1/tasks":
			send(w, proto.ListTasksResponse{Items: []proto.Task{{ID: "tsk_one", State: proto.Running}, {
				ID: "tsk_done", State: proto.Succeeded, EndedAt: new(time.Unix(100, 0).UTC()),
				Resources: proto.Resources{CPU: 2, MemoryMB: 512},
				Usage:     proto.TaskUsage{RunS: 12, CPUS: new(3.5), PeakMemoryMB: new(int64(128)), Cost: 0.25},
			}}})
		case "/v1/events":
			send(w, proto.EventsResponse{})
		case "/v1/tasks/tsk_one/cancel":
			canceled.Store(true)
			send(w, proto.Task{ID: "tsk_one", State: proto.Canceled})
		case "/v1/tasks/tsk_one":
			task := proto.Task{ID: "tsk_one", Kind: "echo", Dir: dir, State: proto.Running}
			if canceled.Load() {
				task.State = proto.Canceled
				task.Result = &proto.Result{Outputs: map[string]string{"ok": dir + "a", "short": dir + "short", "bad": dir + "../secret", "other": "data/private"}}
			}
			send(w, task)
		case "/v1/files/" + dir + "a":
			io.WriteString(w, "payload")
		case "/v1/files/" + dir + "short":
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "partial")
		case "/v1/files/" + dir:
			if r.Method != "DELETE" {
				t.Error(r.Method)
			}
			deleted.Store(true)
			send(w, object{})
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer backend.Close()
	h := s.handler("http://local", "session")
	call := func(method, path string, body any, status int) string {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(method, "/api/"+path, bytes.NewReader(b))
		req.Header.Set("X-Seancer-Key", "session")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != status || strings.Contains(w.Body.String(), "sensitive") {
			t.Fatalf("%s %d %s", path, w.Code, w.Body.String())
		}
		if strings.HasSuffix(path, "outputs/ok") && !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
			t.Fatal(w.Header())
		}
		return w.Body.String()
	}
	const cfg = "config/servers"
	draft := config.ServerUpdate{Name: "aa", URL: backend.URL, Key: "sensitive"}
	probe := func(v any, want string) {
		t.Helper()
		if b := call("POST", cfg+"/test", v, 200); !strings.Contains(b, want) {
			t.Fatal(b)
		}
	}
	probe(draft, `"ok":true`)
	probe(draft, `"server_version":"1.2.3"`)
	if _, err := os.Stat(os.Getenv("SEANCER_CONFIG")); !os.IsNotExist(err) {
		t.Fatal("test wrote config")
	}
	if changed, e := s.State.InstanceChanged(t.Context(), "aa", backend.URL, "old"); changed || e != nil {
		t.Fatal("test bound identity", e)
	}
	draft.Key = "bad"
	probe(draft, "unauthorized")
	probe(draft, `"error_status":401`)
	draft.Key = "sensitive"
	call("PUT", cfg, object{"servers": []config.ServerUpdate{draft, {Name: "bb", URL: "http://127.0.0.1:1", Key: "sensitive"}, {Name: "cc", URL: "http://unused", Disabled: true, KeyCmd: "echo sensitive"}}}, 200)
	if b := call("GET", cfg, nil, 200); !strings.Contains(b, `"has_secret":true`) {
		t.Fatal(b)
	}
	if err := s.State.BindServer(t.Context(), "aa", backend.URL, "old", "alice"); err != nil {
		t.Fatal(err)
	}
	probe(object{"name": "aa"}, "instance_changed")
	if b := call("GET", "overview", nil, 200); !strings.Contains(b, "instance_changed") || !strings.Contains(b, "offline") {
		t.Fatal(b)
	}
	call("POST", "servers/aa/accept", nil, 200)
	b := call("GET", "overview", nil, 200)
	if !strings.Contains(b, "aa/tsk_one") || !strings.Contains(b, "offline") {
		t.Fatal(b)
	}
	var overview struct {
		Servers []struct {
			Usage proto.Usage
			Tasks []proto.Task
		}
	}
	if err := json.Unmarshal([]byte(b), &overview); err != nil || len(overview.Servers) != 2 ||
		overview.Servers[0].Usage.Storage.UsedBytes != 1024 || len(overview.Servers[0].Tasks) != 2 {
		t.Fatal(b, err)
	}
	done := overview.Servers[0].Tasks[1]
	if done.EndedAt == nil || done.EndedAt.Unix() != 100 || done.Resources.CPU != 2 || done.Resources.MemoryMB != 512 ||
		done.Usage.RunS != 12 || done.Usage.CPUS == nil || *done.Usage.CPUS != 3.5 ||
		done.Usage.PeakMemoryMB == nil || *done.Usage.PeakMemoryMB != 128 || done.Usage.Cost != 0.25 {
		t.Fatal(done)
	}
	const task = "tasks/aa/tsk_one/"
	call("POST", task+"cleanup", nil, 409)
	if deleted.Load() {
		t.Fatal("deleted active task")
	}
	call("POST", task+"cancel", nil, 200)
	if got := call("GET", task+"logs?follow=1", nil, 200); strings.TrimSpace(got) != `{"done":true}` {
		t.Fatal(got)
	}
	t.Run("short download aborts response", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/api/"+task+"outputs/short", nil)
		req.Header.Set("X-Seancer-Key", "session")
		w := httptest.NewRecorder()
		defer func() {
			if got := recover(); got != http.ErrAbortHandler || w.Header().Get("Content-Length") != "100" {
				t.Fatalf("expected aborted download, got %v, headers %v", got, w.Header())
			}
		}()
		h.ServeHTTP(w, req)
	})
	for _, key := range []string{"bad", "other", "missing", "..%2Fsecret"} {
		call("GET", task+"outputs/"+key, nil, 404)
	}
	if call("GET", task+"outputs/ok", nil, 200) != "payload" {
		t.Fatal("download")
	}
	call("POST", task+"cleanup", nil, 200)
	if !deleted.Load() {
		t.Fatal("not deleted")
	}
}

func TestStreams(t *testing.T) {
	s := setup(t)
	var polls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/info":
			send(w, proto.Info{InstanceID: "id", User: "alice"})
		case "/v1/tasks/tsk_one":
			send(w, proto.Task{ID: "tsk_one", Kind: "echo", Dir: "echo/tsk_one/", State: proto.Running, Log: new("echo/tsk_one/a.log")})
		case "/v1/files/echo/tsk_one/a.log":
			text := "old\nfirst\n"
			if polls.Add(1) > 1 {
				text += "second\n"
			}
			http.ServeContent(w, r, "a.log", time.Time{}, strings.NewReader(text))
		case "/v1/events":
			p := proto.EventsResponse{LastSeq: 2}
			switch r.URL.Query().Get("after") {
			case "0":
				p.Gap = true
				p.Items = []proto.Event{{Seq: 1, Type: "task.state"}, {Seq: 2, Type: "x.done"}}
			case "2":
				<-r.Context().Done()
				return
			}
			send(w, p)
		}
	}))
	defer backend.Close()
	s.servers = []config.Server{{Name: "aa", URL: backend.URL, Key: "token"}}
	h := s.handler("local", "session")
	finished := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { finished <- struct{}{} }()
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	for path, lines := range map[string][]string{"events?follow=1": {"gap", "task.state", "x.done"}, "tasks/aa/tsk_one/logs?tail=1&follow=1": {"first", "second"}} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/"+path, nil)
		req.Header.Set("X-Seancer-Key", "session")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		sc := bufio.NewScanner(res.Body)
		for _, want := range lines {
			if !sc.Scan() || !strings.Contains(sc.Text(), want) || strings.Contains(sc.Text(), "old") {
				cancel()
				t.Fatal(want, sc.Text(), sc.Err())
			}
		}
		res.Body.Close()
		cancel()
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
			t.Fatal("stream still running")
		}
	}
}

func TestLoopbackOrigins(t *testing.T) {
	s := setup(t)
	h := s.handler("http://127.0.0.1:1234", "session", "http://tauri.localhost")
	check := func(method, key string, want int, origins ...string) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/preferences", strings.NewReader(`{"live":true,"poll":"10","scope":"关注","tail":"200","theme":"跟随系统"}`))
		for _, origin := range origins {
			req.Header.Add("Origin", origin)
		}
		if key != "" {
			req.Header.Set("X-Seancer-Key", key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want || want == 403 && !strings.Contains(w.Body.String(), `"error_code":"origin"`) {
			t.Fatalf("%s %v: got %d %s, want %d", method, origins, w.Code, w.Body, want)
		}
		if w.Header().Get("Access-Control-Allow-Origin") != "" || w.Header().Get("Vary") != "" {
			t.Fatal(origins, w.Header())
		}
	}
	for _, origin := range []string{"http://127.0.0.1:1234", "http://localhost:1234", "http://[::1]:1234"} {
		for _, method := range []string{"GET", "PUT"} {
			check(method, "session", 200, origin)
			check(method, "", 401, origin)
			check(method, "wrong", 401, origin)
		}
		check("OPTIONS", "", 401, origin)
		check("OPTIONS", "session", 405, origin)
	}
	for _, origin := range []string{"http://localhost:1235", "https://localhost:1234", "http://localhost.evil.com:1234", "http://example.com"} {
		check("PUT", "session", 403, origin)
	}
	check("PUT", "session", 403, "http://localhost:1234", "http://[::1]:1234")
}

func TestDesktopOrigins(t *testing.T) {
	s := setup(t)
	const desktop = "http://tauri.localhost"
	for _, bad := range []string{"*", "https://example.org", "http://tauri.localhost.example.org"} {
		if Serve(t.Context(), s.Router, "", false, false, strings.NewReader(""), io.Discard, desktop, bad) == nil {
			t.Fatal("accepted", bad)
		}
	}
	h := s.handler("http://127.0.0.1:1234", "session", desktop, "tauri://localhost")
	for _, tc := range []struct {
		method, origin, key string
		status              int
	}{
		{"OPTIONS", desktop, "", 204}, {"GET", desktop, "", 401}, {"GET", desktop, "wrong", 401},
		{"GET", "tauri://localhost", "session", 200}, {"GET", "https://tauri.localhost", "session", 403},
		{"OPTIONS", "https://example.org", "", 403},
	} {
		req := httptest.NewRequest(tc.method, "/api/overview", nil)
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("X-Seancer-Key", tc.key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		hdr := w.Header()
		if w.Code != tc.status {
			t.Fatal(tc, w.Code)
		}
		if w.Code == 403 {
			if hdr.Get("Access-Control-Allow-Origin") != "" {
				t.Fatal(hdr)
			}
			continue
		}
		if hdr.Get("Access-Control-Allow-Origin") != tc.origin || hdr.Get("Vary") != "Origin" {
			t.Fatal(hdr)
		}
		if w.Code == 204 && (hdr.Get("Access-Control-Allow-Headers") != "X-Seancer-Key, Content-Type" || hdr.Get("Access-Control-Allow-Methods") != "GET, POST, PUT, OPTIONS") {
			t.Fatal(hdr)
		}
	}
}

func TestRelayOverview(t *testing.T) {
	s := setup(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/info":
			send(w, proto.Info{User: "a", InstanceID: "first", Features: []string{"relays"}, Relays: []proto.RelayInfo{{Name: "worker"}}})
		case "/v1/relays/worker/v1/info":
			send(w, proto.Info{User: "a", InstanceID: "second"})
		default:
			send(w, object{})
		}
	}))
	defer upstream.Close()
	s.servers = []config.Server{{Name: "gw", URL: upstream.URL, Key: "key"}}
	h := s.handler("local", "session")
	for _, path := range []string{"overview", "servers/worker", "config/servers"} {
		req := httptest.NewRequest("GET", "/api/"+path, nil)
		req.Header.Set("X-Seancer-Key", "session")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 || strings.Contains(w.Body.String(), `"relay_via":"gw"`) != (path != "config/servers") || path == "config/servers" && strings.Contains(w.Body.String(), "worker") {
			t.Fatal(path, w.Body.String())
		}
	}
}
