package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func TestBeforeSend(t *testing.T) {
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Err: errors.New("refused")}
	}}
	c := New("http://example.invalid", "key", tr)
	for _, r := range []proto.TaskRequest{{}, {Params: []byte("{")}} {
		_, err := c.SubmitTask(t.Context(), r)
		if err == nil || IsUnknownSubmit(err) {
			t.Fatal(err)
		}
	}
}

func TestReplay(t *testing.T) {
	const body = `{ "request_id": "r", "tasks": {"a":{}}, "x-test": 1.00 }`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || string(b) != body {
			t.Error("replay bytes changed")
		}
		w.WriteHeader(200)
		io.WriteString(w, `{"tasks":{"a":`)
	}))
	defer srv.Close()
	_, err := New(srv.URL, "key", nil).SendBatch(t.Context(), []byte(body))
	if !IsUnknownSubmit(err) {
		t.Fatal(err)
	}
}

func TestEndpoints(t *testing.T) {
	ctx := t.Context()
	type exchange struct {
		request, body, response string
		status                  int
	}
	const task = `{"id":"t","version":2}`
	calls := []exchange{
		{"GET info", "", `{"instance_id":"i"}`, 200},
		{"GET kinds", "", `{"items":[{"kind":"k"}]}`, 200},
		{"GET kinds/k", "", `{"kind":"k"}`, 200},
		{"POST quotes", `"count":2`, `{"id":"q"}`, 201},
		{"GET usage?since=2026-01-01T00%3A00%3A00Z", "", `{"storage":{"used_bytes":2}}`, 200},
		{"GET files?after=a%2Bb&dir=k%2Ft", "", `{"items":[{"path":"a"}]}`, 200},
		{"PUT files/a%20%23%25", "payload", `{"path":"a"}`, 201},
		{"PUT files/a%20%23%25", "payload", `{"path":"a"}`, 200},
		{"GET files/k/t/a%20%3F", "", "abc", 206},
		{"GET files/a", "", "abcdef", 200},
		{"DELETE files/k/t/", "", `{"deleted":true}`, 200},
		{"POST tasks", `"request_id":"r"`, task, 201},
		{"POST tasks/batch", `"tasks":{"first":`, `{"tasks":{"first":{"id":"t"}}}`, 201},
		{"GET tasks?before=z&kind=k&label=a%3Ax%26y&limit=5&mode=batch&parent=p&state=queued", "", `{"truncated":true}`, 200},
		{"GET tasks/t?until=started&wait=3", "", task, 200},
		{"POST tasks/t/cancel?if_version=2", "", task, 200},
		{"DELETE tasks/t?if_version=2", "", `{"deleted":true}`, 200},
		{"POST purge", `"delete":[]`, `{"deleted_tasks":3}`, 200},
		{"GET events", "", `{"last_seq":9}`, 200},
		{"GET events?after=0&task=t&wait=2", "", `{"gap":true}`, 200},
		{"POST events", `"type":"x.hi"`, `{"seq":10}`, 201},
	}
	queue := make(chan exchange, len(calls))
	for _, v := range calls {
		queue <- v
	}
	close(queue)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v, ok := <-queue
		if !ok {
			t.Error("extra request")
			w.WriteHeader(500)
			return
		}
		if got := r.Method + " " + strings.TrimPrefix(r.RequestURI, "/base/v1/"); got != v.request || r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("got %s, want %s", got, v.request)
		}
		b, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(b), v.body) || v.body == "" && len(b) > 0 {
			t.Errorf("%s: %s %v", v.request, b, err)
		}
		if v.status == 206 {
			if r.Header.Get("Range") != "bytes=0-2" {
				t.Error("range")
			}
			w.Header().Set("Content-Range", "bytes 0-2/6")
		}
		w.WriteHeader(v.status)
		io.WriteString(w, v.response)
	}))
	defer srv.Close()
	c := New(srv.URL+"/base/", "token", nil)
	check := func(ok bool, err error) {
		t.Helper()
		if err != nil || !ok {
			t.Fatalf("response mismatch: %v", err)
		}
	}
	info, err := c.Info(ctx)
	check(info.InstanceID == "i", err)
	kinds, err := c.Kinds(ctx)
	check(len(kinds.Items) == 1, err)
	kind, err := c.Kind(ctx, proto.KindRequest{Kind: "k"})
	check(kind.Kind == "k", err)
	two := int64(2)
	q, err := c.Quote(ctx, proto.QuoteRequest{Count: &two})
	check(q.ID == "q", err)
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	usage, err := c.Usage(ctx, proto.UsageRequest{Since: &since})
	check(usage.Storage.UsedBytes == 2, err)
	files, err := c.ListFiles(ctx, proto.ListFilesRequest{Dir: "k/t", After: "a+b"})
	check(len(files.Items) == 1, err)
	for _, want := range []bool{true, false} {
		f, created, err := c.PutFile(ctx, proto.PutFileRequest{Name: "a #%", Body: strings.NewReader("payload")})
		check(created == want && f.Path == "a", err)
	}
	for i, r := range []proto.GetFileRequest{{Path: "k/t/a ?", Range: "bytes=0-2"}, {Path: "a"}} {
		d, err := c.GetFile(ctx, r)
		check(d.StatusCode == []int{206, 200}[i], err)
		b, err := io.ReadAll(d.Body)
		d.Body.Close()
		check(string(b) == []string{"abc", "abcdef"}[i], err)
		if i == 0 && (d.ContentRange != "bytes 0-2/6" || d.Header.Get("Content-Range") != d.ContentRange) {
			t.Fatal("range headers")
		}
	}
	del, err := c.DeleteFile(ctx, proto.DeleteFileRequest{Path: "k/t/"})
	check(del.Deleted, err)
	single, err := c.SubmitTask(ctx, proto.TaskRequest{RequestID: "r"})
	check(single.ID == "t", err)
	batch, err := c.SubmitBatch(ctx, proto.BatchTaskRequest{Tasks: map[string]proto.TaskRequest{"first": {}}})
	check(batch.Tasks["first"].ID == "t", err)
	tasks, err := c.ListTasks(ctx, proto.ListTasksRequest{Before: "z", Kind: "k", Labels: map[string]string{"a": "x&y"}, Limit: 5, Mode: proto.Batch, Parent: "p", State: proto.Queued})
	check(tasks.Truncated, err)
	got, err := c.GetTask(ctx, proto.GetTaskRequest{ID: "t", WaitS: 3, Until: "started"})
	check(got.Version == 2, err)
	cancel, err := c.CancelTask(ctx, proto.CancelTaskRequest{ID: "t", IfVersion: &two})
	check(cancel.ID == "t", err)
	del, err = c.DeleteTask(ctx, proto.DeleteTaskRequest{ID: "t", IfVersion: &two})
	check(del.Deleted, err)
	p, err := c.Purge(ctx, proto.PurgeRequest{Delete: []string{}})
	check(p.DeletedTasks == 3, err)
	events, err := c.GetEvents(ctx, proto.EventsRequest{})
	check(events.LastSeq == 9, err)
	var zero int64
	events, err = c.GetEvents(ctx, proto.EventsRequest{After: &zero, WaitS: 2, Task: "t"})
	check(events.Gap, err)
	event, err := c.PostEvent(ctx, proto.PublishEventRequest{Type: "x.hi"})
	check(event.Seq == 10, err)
	if len(queue) != 0 {
		t.Fatal("missing requests")
	}
}

func TestSubmission(t *testing.T) {
	for _, v := range []struct {
		status  int
		code    string
		unknown bool
	}{
		{200, "", false}, {201, "", false}, {400, "bad_request", false}, {409, "quote_invalid", false}, {422, "unsupported", false}, {503, "busy", false}, {507, "storage_full", false},
		{418, "future", false}, {500, "future", true}, {400, "not_found", true}, {500, "internal", true}, {502, "internal", true}, {504, "", true}, {599, "", true}, {503, "", true}, {400, "internal", true}, {0, "", true},
	} {
		t.Run(fmt.Sprint(v.status, v.code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if v.status == 0 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
					return
				}
				w.WriteHeader(v.status)
				if v.status < 300 {
					io.WriteString(w, `{"id":"ok"}`)
					return
				}
				if v.code != "" {
					fmt.Fprintf(w, `{"error":{"code":%q,"message":"sensitive"}}`, v.code)
				}
			}))
			defer srv.Close()
			c := New(srv.URL, "sensitive", nil)
			_, err := c.SubmitTask(t.Context(), proto.TaskRequest{})
			if IsUnknownSubmit(err) != v.unknown || strings.Contains(fmt.Sprint(err), "sensitive") {
				t.Fatal("incorrect classification or leaked token")
			}
			var e *APIError
			if v.status >= 200 && v.status < 300 {
				if err != nil {
					t.Fatal(err)
				}
			} else if !v.unknown || v.status == 500 {
				if !errors.As(err, &e) || e.StatusCode != v.status || string(e.ErrorResponse.Error.Code) != v.code {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestConflict(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(409)
		io.WriteString(w, `{"error":{"code":"conflict","message":"changed","reason":"version_mismatch"},"task":{"id":"t","version":3}}`)
	}))
	defer srv.Close()
	_, err := New(srv.URL, "token", nil).CancelTask(t.Context(), proto.CancelTaskRequest{ID: "t"})
	var e *APIError
	if !errors.As(err, &e) || e.Task == nil || e.Task.Version != 3 || e.ErrorResponse.Error.Reason != proto.VersionMismatch {
		t.Fatal(err)
	}
}

func TestHandshakeClassification(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  TLSError
	}{
		{&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("lookup gateway-mtls: refused")}, ""},
		{http.ErrSchemeMismatch, HandshakeFailed},
		{&net.OpError{Op: "remote error", Err: errors.New("tls: certificate required")}, HandshakeFailed},
	} {
		e := &url.Error{Op: "Get", URL: "https://gateway-mtls:8443/v1/info", Err: tc.cause}
		if got := handshakeError(e); got != tc.want {
			t.Fatal(e, got)
		}
	}
}
