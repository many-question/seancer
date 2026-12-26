package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/mcp"
	"github.com/many-question/seancer/internal/client/router"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

func followServers(t *testing.T, names []string, handle func(string, http.ResponseWriter, *http.Request)) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("SEANCER_CONFIG", filepath.Join(dir, "user.toml"))
	cfg := fmt.Sprintf("[client]\nstate_dir=%q\n", dir)
	for _, name := range names {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" {
				t.Errorf("unexpected %s", r.Method)
			}
			if r.URL.Path == "/v1/info" {
				json.NewEncoder(w).Encode(proto.Info{InstanceID: name, User: "alice"})
				return
			}
			handle(name, w, r)
		}))
		t.Cleanup(srv.Close)
		cfg += fmt.Sprintf("[[servers]]\nname=%q\nurl=%q\nkey='token'\n", name, srv.URL)
	}
	write(t, "user.toml", cfg)
}

func TestLogFollow(t *testing.T) {
	for _, tail := range []int{-1, 0, 1} {
		t.Run(fmt.Sprint(tail), func(t *testing.T) {
			var polls, reads atomic.Int32
			followServers(t, []string{"aa"}, func(_ string, w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/tasks/tsk_a":
					task := proto.Task{ID: "tsk_a", Log: new("main.log"), State: proto.Running}
					if polls.Add(1) == 3 {
						task.State = proto.Failed
						task.Result = &proto.Result{Error: &proto.TaskError{Retryable: true, Code: proto.SystemError}}
					}
					json.NewEncoder(w).Encode(task)
				case "/v1/files/main.log":
					i := reads.Add(1)
					body := "old\nlast\n"
					want := "bytes=0-"
					if tail >= 0 && i == 1 {
						want = "bytes=-65536"
						if tail == 0 {
							want = "bytes=-1"
						}
					} else if tail >= 0 || i > 1 {
						want = "bytes=9-"
					}
					if polls.Load() >= 2 {
						body += "new\n"
					}
					if polls.Load() == 3 {
						body += "end"
						want = "bytes=13-"
					}
					if r.Header.Get("Range") != want {
						t.Error(i, r.Header, want)
					}
					http.ServeContent(w, r, "main.log", time.Time{}, strings.NewReader(body))
				default:
					t.Error(r.URL)
				}
			})
			args := []string{"logs", "aa/tsk_a", "--follow"}
			want := "old\nlast\nnew\nend"
			if tail >= 0 {
				args = append(args, "--tail", fmt.Sprint(tail))
				if tail == 0 {
					want = "new\nend"
				}
				want = strings.TrimPrefix(want, "old\n")
			}
			if got := invoke(t, false, 0, args...); got != want || polls.Load() != 3 {
				t.Fatal(got, polls.Load())
			}
		})
	}
}

func TestLogCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	followServers(t, []string{"aa"}, func(_ string, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tasks/tsk_a" {
			json.NewEncoder(w).Encode(proto.Task{ID: "tsk_a", State: proto.Running, Log: new("main.log")})
			return
		}
		cancel()
	})
	var out bytes.Buffer
	if code := Run(ctx, []string{"logs", "aa/tsk_a", "--follow"}, &out, io.Discard, false, "", ""); code != 0 || out.Len() != 0 {
		t.Fatal(code, out.String())
	}
}

func TestEventFollow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var advanced atomic.Int32
	followServers(t, []string{"aa", "bb"}, func(name string, w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/events" {
			t.Error(r.URL)
		}
		page := proto.EventsResponse{LastSeq: 5}
		switch r.URL.Query().Get("after") {
		case "":
		case "5":
			page.LastSeq = 6
			page.Gap = name == "aa"
			page.Items = []proto.Event{{Seq: 6, Type: "x.ready", Task: "tsk_a"}}
		case "6":
			page.LastSeq = 6
			if advanced.Add(1) == 2 {
				cancel()
			}
		default:
			t.Error(r.URL)
		}
		json.NewEncoder(w).Encode(page)
	})
	var out bytes.Buffer
	if code := Run(ctx, []string{"events", "--follow", "--sub", "watch"}, &out, io.Discard, false, "", ""); code != 0 {
		t.Fatal(code, out.String())
	}
	s := out.String()
	if strings.Count(s, `"gap":true`) != 1 || !strings.Contains(s, "aa/tsk_a") || !strings.Contains(s, "bb/tsk_a") || strings.Count(s, "\n") != 3 {
		t.Fatal(s)
	}
	if got := invoke(t, false, 0, "events", "--sub", "watch"); got != "" {
		t.Fatal(got)
	}
}

func TestTaskSubscriptionServer(t *testing.T) {
	followServers(t, []string{"aa", "bb"}, func(_ string, w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(proto.EventsResponse{})
	})
	invoke(t, false, 0, "events", "--sub", "same", "--task", "aa/tsk_one")
	invoke(t, false, 2, "events", "--sub", "same", "--task", "bb/tsk_one")
}

type brokenOutput struct{}

func (brokenOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

type deadlineTransport struct {
	t        *testing.T
	deadline time.Time
}

func (d *deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	end, ok := r.Context().Deadline()
	if !ok || !d.deadline.IsZero() && end != d.deadline {
		d.t.Errorf("different deadlines: %v %v", d.deadline, end)
	}
	d.deadline = end
	return http.DefaultTransport.RoundTrip(r)
}

func TestEventFrame(t *testing.T) {
	followServers(t, []string{"aa"}, func(_ string, w http.ResponseWriter, r *http.Request) {
		page := proto.EventsResponse{LastSeq: 5}
		if after := r.URL.Query().Get("after"); after != "" {
			if after != "5" {
				t.Error("skipped event", after)
			}
			page.LastSeq = 6
			page.Items = []proto.Event{{Seq: 6, Type: "x.ready"}}
		}
		json.NewEncoder(w).Encode(page)
	})
	checkEventFrame(t, `{"sub":"test","wait_s":2}`, "", "x.ready", 6)
}

func TestFilteredEventFrameTimeout(t *testing.T) {
	followServers(t, []string{"aa"}, func(_ string, w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("after") {
		case "":
			json.NewEncoder(w).Encode(proto.EventsResponse{LastSeq: 5})
		case "5":
			json.NewEncoder(w).Encode(proto.EventsResponse{LastSeq: 10})
		case "10":
			<-r.Context().Done()
		default:
			t.Error(r.URL)
		}
	})
	checkEventFrame(t, `{"sub":"test","task":"aa/tsk_one","wait_s":1}`, "tsk_one", `"isError":false`, 10)
}

func checkEventFrame(t *testing.T, args, task, want string, last int64) {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(t.Context(), cfg.Client.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	transport := &deadlineTransport{t: t}
	c := &command{Router: &router.Router{State: st, Config: cfg, Transport: transport}}
	reg, err := mcp.New(true, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	frame := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"seancer_events","arguments":` + args + `}}`
	serve := func(w io.Writer) error { return reg.Serve(t.Context(), strings.NewReader(frame), w, "v1", c.callTool) }
	if err = serve(brokenOutput{}); err != io.ErrClosedPipe {
		t.Fatal(err)
	}
	sub := state.Subscription{InstanceID: "aa", UserName: "alice", Name: "test", FilterJSON: []byte(`{"task":"` + task + `"}`)}
	if n, err := st.Cursor(t.Context(), sub); err != nil || n != 5 {
		t.Fatal(n, err)
	}
	transport.deadline = time.Time{}
	var out bytes.Buffer
	if err = serve(&out); err != nil || !strings.Contains(out.String(), want) {
		t.Fatal(err, out.String())
	}
	if n, err := st.Cursor(t.Context(), sub); err != nil || n != last {
		t.Fatal(n, err)
	}
}

func TestPurgeEmptyLabels(t *testing.T) {
	c := &command{Router: &router.Router{}}
	got, _ := c.callTool(t.Context(), "purge", object{"server": "aa", "delete": []string{"data"}, "labels": object{}})
	if got["exit_code"] != 2 || !strings.Contains(fmt.Sprint(got["message"]), "labels") {
		t.Fatal(got)
	}
}
