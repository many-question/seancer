package api

import (
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/scheduler"
)

var kindName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func number(q url.Values, key string, def, min, max int64) (int64, bool) {
	if !q.Has(key) {
		return def, true
	}
	s := q.Get(key)
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && s[0] >= '0' && s[0] <= '9' && n >= min && n <= max
}
func validQuery(q url.Values, allowed ...string) bool {
	for k, v := range q {
		if !slices.Contains(allowed, k) || k != "label" && len(v) != 1 || v[0] == "" {
			return false
		}
	}
	return true
}

func listRequest(q url.Values) (proto.ListTasksRequest, bool) {
	r := proto.ListTasksRequest{Kind: q.Get("kind"), Mode: proto.Mode(q.Get("mode")), State: proto.State(q.Get("state")), Parent: q.Get("parent"), Before: q.Get("before"), Labels: map[string]string{}}
	limit, ok := number(q, "limit", 100, 1, 1000)
	if !ok || !validQuery(q, "kind", "mode", "state", "parent", "before", "label", "limit") || r.Kind != "" && (!kindName.MatchString(r.Kind) || r.Kind == "data") {
		return r, false
	}
	r.Limit = int(limit)
	switch r.Mode {
	case "", proto.Call, proto.Batch, proto.Service:
	default:
		return r, false
	}
	switch r.State {
	case "", proto.Queued, proto.Running, proto.Canceled, proto.Failed, proto.Succeeded:
	default:
		return r, false
	}
	for _, s := range q["label"] {
		k, v, ok := strings.Cut(s, ":")
		if !ok || k == "" || v == "" {
			return r, false
		}
		if prev, exists := r.Labels[k]; exists && prev != v {
			return r, false
		}
		r.Labels[k] = v
	}
	return r, true
}
func taskRoutes(mux *http.ServeMux, a *scheduler.Admission, maxWait int64) {
	bad := func(w http.ResponseWriter) {
		reject(w, proto.BadRequest, "invalid query parameters or request body", "")
	}
	respond := func(w http.ResponseWriter, v any, err error) {
		if err != nil {
			fail(w, err)
			return
		}
		send(w, 200, v)
	}
	mux.HandleFunc("GET /v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		req, ok := listRequest(r.URL.Query())
		if !ok {
			bad(w)
			return
		}
		out, err := a.List(r.Context(), user(r).ID, req)
		respond(w, out, err)
	})
	mux.HandleFunc("GET /v1/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		wait, ok := number(q, "wait", 0, 0, maxWait)
		if !ok || !validQuery(q, "wait", "until") || q.Has("until") && q.Get("until") != "started" {
			bad(w)
			return
		}
		t, err := a.Get(r.Context(), user(r).ID, proto.GetTaskRequest{ID: r.PathValue("id"), Until: q.Get("until"), WaitS: wait})
		respond(w, t, err)
	})
	change := func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		version, ok := number(q, "if_version", 0, 1, 1<<63-1)
		b, err := io.ReadAll(io.LimitReader(r.Body, 1))
		if !ok || !validQuery(q, "if_version") || len(b) != 0 || err != nil {
			bad(w)
			return
		}
		del := r.Method == "DELETE"
		t, err := a.Change(r.Context(), user(r).ID, r.PathValue("id"), version, del)
		if err == nil && del {
			send(w, 200, proto.DeleteResponse{Deleted: true})
			return
		}
		respond(w, t, err)
	}
	mux.HandleFunc("DELETE /v1/tasks/{id}", change)
	mux.HandleFunc("POST /v1/tasks/{id}/cancel", change)
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		wait, ok := number(q, "wait", 0, 0, maxWait)
		after, valid := number(q, "after", 0, 0, 1<<63-1)
		if !ok || !valid || !validQuery(q, "after", "wait", "task") {
			bad(w)
			return
		}
		req := proto.EventsRequest{WaitS: wait, Task: q.Get("task")}
		if q.Has("after") {
			req.After = &after
		}
		v, err := a.Events(r.Context(), user(r).ID, req)
		respond(w, v, err)
	})
	mux.HandleFunc("POST /v1/events", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, proto.MaxRequestBytes))
		if err != nil || len(r.URL.Query()) != 0 {
			bad(w)
			return
		}
		v, err := a.Publish(r.Context(), user(r).ID, raw)
		if err != nil {
			fail(w, err)
			return
		}
		send(w, 201, v)
	})
}
