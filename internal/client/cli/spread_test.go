package cli

import (
	"encoding/json"
	"fmt"
	"github.com/many-question/seancer/internal/proto"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSpreadCLI(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("SEANCER_CONFIG", "user.toml")
	var accepted atomic.Int32
	makeNode := func(name string) string {
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var out any
			spec := &proto.Resources{CPU: 1, MemoryMB: 64, MaxRuntimeS: 5}
			switch r.URL.Path {
			case "/v1/info":
				out = proto.Info{InstanceID: name, User: "test", Limits: proto.Limits{Batch: spec}}
			case "/v1/kinds":
				out = proto.KindsResponse{Items: []proto.Kind{{Kind: "echo", Version: new("1"), Modes: []proto.Mode{proto.Batch}, DefaultResources: spec}}}
			case "/v1/usage":
				out = proto.Usage{}
			case "/v1/quotes":
				out = proto.Quote{PriceMultiplier: 2, QuoteSnapshot: proto.QuoteSnapshot{ID: "q", MaxTasks: 10, Price: proto.ComputePrice{Unit: "CNY"}}}
			case "/v1/tasks/batch":
				if name == "bb" {
					w.WriteHeader(503)
					out = proto.ErrorResponse{Error: proto.RequestError{Code: proto.Busy, Message: "busy"}}
				} else {
					accepted.Add(1)
					out = proto.BatchTaskResponse{Tasks: map[string]proto.Task{"a": {ID: "tsk_a", State: proto.Queued}}}
				}
			default:
				t.Error(r.URL.Path)
			}
			json.NewEncoder(w).Encode(out)
		}))
		t.Cleanup(h.Close)
		return h.URL
	}
	write(t, "user.toml", fmt.Sprintf("[client]\nstate_dir=%q\n[[servers]]\nname='aa'\nurl=%q\nkey='test'\n[[servers]]\nname='bb'\nurl=%q\nkey='test'\n", t.TempDir(), makeNode("aa"), makeNode("bb")))
	const tasks = "tasks:\n  a:\n    kind: echo\n  b:\n    kind: echo\n"
	write(t, "spread.yaml", "route:\n  spread: true\n"+tasks)
	write(t, "atomic.yaml", tasks)
	for _, args := range []string{"plan --spread echo", "plan --spread -f atomic.yaml --mode service", "run -f spread.yaml --server aa", "plan -f spread.yaml --strategy priority"} {
		invoke(t, false, 2, strings.Fields(args)...)
	}
	for _, args := range []string{"plan -f spread.yaml", "plan --spread -f atomic.yaml"} {
		var data object
		line := invoke(t, false, 0, strings.Fields(args)...)
		if !strings.Contains(line, `"price_multiplier":2`) || json.Unmarshal([]byte(line), &data) != nil || data["task_servers"].(object)["a"] != "aa" || data["task_servers"].(object)["b"] != "bb" || data["uploads_by_server"] == nil {
			t.Fatal(line)
		}
	}
	if text := invoke(t, true, 0, "plan", "--spread", "-f", "atomic.yaml"); !strings.Contains(text, "placements") || !strings.Contains(text, "task_servers") {
		t.Fatal(text)
	}
	plain := invoke(t, false, 0, "plan", "-f", "atomic.yaml")
	if !strings.Contains(plain, `"price_multiplier":2`) || strings.Contains(plain, "placements") || !strings.Contains(plain, "placement") {
		t.Fatal(plain)
	}
	if single := invoke(t, false, 0, "plan", "echo"); !strings.Contains(single, `"price_multiplier":2`) {
		t.Fatal(single)
	}
	if accepted.Load() != 0 {
		t.Fatal("plan submitted")
	}
	var partial object
	raw := invoke(t, false, 5, "run", "-f", "spread.yaml", "--wait", "0")
	if json.Unmarshal([]byte(raw), &partial) != nil || partial["partial"] != true || partial["failed_server"] != "bb" || partial["error_code"] != "busy" || partial["pending"].([]any)[0] != "b" || partial["tasks"].(object)["a"].(object)["handle"] != "aa/tsk_a" || partial["tasks"].(object)["a"].(object)["exit_code"] != float64(4) {
		t.Fatal(raw)
	}
}
