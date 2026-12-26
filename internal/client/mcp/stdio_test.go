package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/many-question/seancer/internal/proto"
)

func TestFrames(t *testing.T) {
	r, _ := New(false, nil, nil)
	input := strings.Join([]string{
		"{",
		`{"id":1,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":2,"method":"bad"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":[]}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":9007199254740993,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":"long","method":"tools/call","params":{"name":"seancer_plan","arguments":{"task":{"kind":"` + strings.Repeat("a", 100000) + `"}}}}`,
	}, "\n")
	var out bytes.Buffer
	err := r.Serve(t.Context(), strings.NewReader(input), &out, "test", func(_ context.Context, name string, a object) (object, func() error) {
		if name != "plan" || len(a["task"].(object)["kind"].(string)) != 100000 {
			t.Fatal(name)
		}
		return object{"ok": true, "exit_code": 0}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 6 || !strings.Contains(lines[4], "9007199254740993") || !strings.Contains(lines[5], `"isError":false`) {
		t.Fatal(lines)
	}
	for i, want := range []int{-32700, -32600, -32601, -32602} {
		var frame struct{ Error struct{ Code int } }
		if json.Unmarshal([]byte(lines[i]), &frame) != nil || frame.Error.Code != want {
			t.Fatal(lines[i])
		}
	}
}

func TestKinds(t *testing.T) {
	one := proto.Kind{Kind: "echo", Version: new("1"), Params: json.RawMessage(`{"type":"object","properties":{"value":{"type":"integer"}}}`)}
	two := proto.Kind{Kind: "echo", Version: new("2")}
	unknown := proto.Kind{Kind: "echo"}
	for _, catalog := range [][]proto.Kind{{one, two}, {one, unknown}, {unknown, unknown}} {
		if _, err := New(false, []string{"echo"}, catalog); err == nil {
			t.Fatal(catalog)
		}
	}
	for _, specs := range [][]string{{"echo"}, {"echo@1"}, {"echo@1", "echo@2"}} {
		catalog := []proto.Kind{one, one}
		name := "run_echo"
		if len(specs) > 1 {
			catalog = append(catalog, two)
			name += "_v1"
		}
		r, err := New(false, specs, catalog)
		if err != nil || len(specs) > 1 && r["run_echo_v2"].kind != "echo@2" {
			t.Fatal(err)
		}
		schema := r[name].Schema["properties"].(object)["params"].(json.RawMessage)
		if !bytes.Equal(schema, one.Params) {
			t.Fatal(string(schema))
		}
		r.invoke(t.Context(), name, object{}, func(_ context.Context, cmd string, a object) object {
			if cmd != "run" || a["task"].(object)["kind"] != "echo@1" {
				t.Fatal(cmd, a)
			}
			return nil
		})
	}
	if _, err := New(false, []string{"a.b", "a-b"}, []proto.Kind{{Kind: "a.b"}, {Kind: "a-b"}}); err == nil {
		t.Fatal("collision")
	}
}

func TestInvalidArguments(t *testing.T) {
	r, _ := New(false, nil, nil)
	for name, args := range map[string]object{
		"seancer_purge":  {"server": "aa"},
		"seancer_events": {"sub": "s", "wait_s": json.Number("-1")},
		"seancer_wait":   {"handles": []any{"aa/id"}, "timeout_s": json.Number("-1")},
		"seancer_run":    {"task": object{}, "wait_s": json.Number("-1")},
		"seancer_status": {"handles": []any{false}},
		"seancer_logs":   {"handle": "aa/id", "follow": true},
	} {
		if data := r.invoke(t.Context(), name, args, nil); data["ok"] != false || data["exit_code"] != 2 || data["error_code"] == nil || data["message"] == nil {
			t.Fatal(data)
		}
	}
}
