package e2e

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/many-question/seancer/internal/proto"
)

type session struct {
	t     *testing.T
	cmd   *exec.Cmd
	in    io.WriteCloser
	out   *json.Decoder
	id    int
	tools map[string]obj
}

func (c client) mcp() *session {
	cmd := c.cmd("mcp")
	in, e := cmd.StdinPipe()
	check(c.t, e)
	out, e := cmd.StdoutPipe()
	check(c.t, e)
	check(c.t, cmd.Start())
	s := &session{c.t, cmd, in, json.NewDecoder(out), 0, map[string]obj{}}
	init := s.rpc("initialize", obj{"protocolVersion": "2025-06-18", "capabilities": obj{}, "clientInfo": obj{"name": "test", "version": "1"}})
	if init["protocolVersion"] != "2025-06-18" || init["capabilities"].(obj)["tools"] == nil || init["serverInfo"].(obj)["name"] != "seancer" {
		c.t.Fatal(init)
	}
	check(c.t, json.NewEncoder(in).Encode(obj{"jsonrpc": "2.0", "method": "notifications/initialized"}))
	s.rpc("ping", obj{})
	for _, v := range s.rpc("tools/list", obj{})["tools"].([]any) {
		tool := v.(obj)
		s.tools[tool["name"].(string)] = tool["inputSchema"].(obj)
	}
	return s
}

func (s *session) close() {
	check(s.t, s.in.Close())
	check(s.t, s.cmd.Wait())
}

func (s *session) rpc(method string, p obj) obj {
	s.t.Helper()
	s.id++
	check(s.t, json.NewEncoder(s.in).Encode(obj{"jsonrpc": "2.0", "method": method, "params": p, "id": s.id}))
	var reply obj
	check(s.t, s.out.Decode(&reply))
	if reply["jsonrpc"] != "2.0" || reply["id"] != float64(s.id) || reply["result"] == nil {
		s.t.Fatal(reply)
	}
	return reply["result"].(obj)
}

func (s *session) call(code int, name string, args obj) obj {
	s.t.Helper()
	res := s.rpc("tools/call", obj{"name": name, "arguments": args})
	text := res["content"].([]any)[0].(obj)
	var data obj
	check(s.t, json.Unmarshal([]byte(text["text"].(string)), &data))
	ok, valid := data["ok"].(bool)
	if text["type"] != "text" || !valid || res["isError"] != !ok || data["exit_code"] != float64(code) || code == 0 && !ok || !ok && (data["error_code"] == nil || data["message"] == nil) {
		s.t.Fatalf("%s want %d: %v", name, code, data)
	}
	return data
}

func TestMCPCatalog(t *testing.T) {
	dir := t.TempDir()
	c := client{t, binary(t, "seancer"), dir, filepath.Join(dir, "client.toml")}
	catalog := func(version string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var data any = proto.Info{InstanceID: "instance" + version, User: "alice"}
			if r.URL.Path == "/v1/kinds" {
				data = proto.KindsResponse{Items: []proto.Kind{{Kind: "echo", Version: &version, Params: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}}}`)}, {Kind: "a.b", Version: &version}, {Kind: "a-b", Version: &version}}}
			}
			json.NewEncoder(w).Encode(data)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	servers := server("aa", catalog("1"), "key") + server("bb", catalog("2"), "key")
	for _, spec := range []string{`["echo"]`, `["a.b@1","a-b@2"]`} {
		c.write(servers + "[mcp]\nexpose_kinds=" + spec)
		cmd := c.cmd("mcp")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err == nil || cmd.ProcessState.ExitCode() != 2 || len(out) != 0 || stderr.Len() == 0 {
			t.Fatal(err, string(out), stderr.String())
		}
	}
	c.write(servers + `[mcp]
expose_kinds=["echo@1","echo@2"]`)
	s := c.mcp()
	defer s.close()
	for _, name := range []string{"run_echo_v1", "run_echo_v2"} {
		if s.tools[name]["properties"].(obj)["params"].(obj)["properties"].(obj)["n"].(obj)["type"] != "integer" {
			t.Fatal(s.tools)
		}
	}
	if s.tools["seancer_purge"] != nil {
		t.Fatal("purge exposed")
	}
	s.call(2, "seancer_purge", obj{"server": "aa", "cancel": true})
}
