package ui

import (
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/pack"
	"github.com/many-question/seancer/internal/proto"
)

func validFile(t proto.Task, p string) bool {
	return validDir(t) && fs.ValidPath(p) && strings.HasPrefix(p, t.Dir) && !strings.ContainsAny(p, "\\:\x00")
}

func validDir(t proto.Task) bool {
	return t.Dir == t.Kind+"/"+t.ID+"/" && t.Kind != "data" && fs.ValidPath(t.Kind) && t.Kind != "." && !strings.ContainsAny(t.Kind, "/\\:\x00")
}

func active(t proto.Task) bool { return t.State == proto.Queued || t.State == proto.Running }

func (s *service) task(w http.ResponseWriter, r *http.Request) {
	s = s.view()
	name, id := r.PathValue("name"), r.PathValue("id")
	v, ok := s.Lookup(r.Context(), s.snapshot(), name)
	if !ok {
		fail(w, 404, "unknown_server")
		return
	}
	if !fs.ValidPath(id) || id == "." || strings.ContainsAny(id, "/\\:\x00") {
		fail(w, 400, "invalid_task")
		return
	}
	ctx := r.Context()
	c, _, err := s.connect(ctx, v, "")
	if err != nil {
		fail(w, 502, code(err))
		return
	}
	if strings.HasSuffix(r.Pattern, "/cancel") {
		t, e := c.CancelTask(ctx, proto.CancelTaskRequest{ID: id})
		if e != nil {
			fail(w, 502, code(e))
			return
		}
		send(w, t)
		return
	}
	t, err := c.GetTask(ctx, proto.GetTaskRequest{ID: id})
	if err != nil || t.ID != id {
		fail(w, 404, "task_unavailable")
		return
	}
	switch {
	case strings.HasSuffix(r.Pattern, "/cleanup"):
		if (t.State != proto.Succeeded && t.State != proto.Failed && t.State != proto.Canceled) || !validDir(t) {
			fail(w, 409, "unsafe_cleanup")
			return
		}
		list, e := c.AllTasks(ctx, proto.ListTasksRequest{})
		if e != nil {
			fail(w, 502, "tasks_unavailable")
			return
		}
		for _, other := range list {
			if active(other) {
				for _, in := range other.Inputs {
					if strings.HasPrefix(in.File, t.Dir) {
						fail(w, 409, "in_use")
						return
					}
				}
			}
		}
		if _, err = c.DeleteFile(ctx, proto.DeleteFileRequest{Path: t.Dir}); err != nil {
			fail(w, 502, "cleanup_failed")
			return
		}
		send(w, object{"ok": true})
	case r.PathValue("key") != "":
		key := r.PathValue("key")
		if t.Result == nil || !fs.ValidPath(key) || key == "." || strings.ContainsAny(key, "/\\") || !validFile(t, t.Result.Outputs[key]) {
			fail(w, 404, "unknown_output")
			return
		}
		p := t.Result.Outputs[key]
		d, e := c.GetFile(ctx, proto.GetFileRequest{Path: p})
		if e != nil {
			fail(w, 502, "download_failed")
			return
		}
		defer d.Body.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(p)}))
		if d.ContentLength >= 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(d.ContentLength, 10))
		}
		if _, err := io.Copy(w, d.Body); err != nil {
			panic(http.ErrAbortHandler)
		}
	case strings.HasSuffix(r.Pattern, "/logs"):
		logs(w, r, c, t)
	default:
		h := name + "/" + id
		out := object{"handle": h, "task": t}
		if p, e := s.Explain(ctx, h); e == nil {
			out["explain"] = p
			if tr, e := s.State.Tracked(ctx, h); e == nil {
				out["retry"] = object{"run_id": tr.RunID, "previous": tr.Previous, "superseded_by": tr.SupersededBy}
			}
		}
		if t.Result != nil && len(t.Result.Outputs) > 0 && validDir(t) {
			files, _ := pack.List(ctx, c, strings.TrimSuffix(t.Dir, "/"))
			meta := map[string]proto.File{}
			for _, f := range files {
				for k, p := range t.Result.Outputs {
					if f.Path == p && validFile(t, p) {
						meta[k] = f
					}
				}
			}
			out["outputs"] = meta
		}
		send(w, out)
	}
}

func logs(w http.ResponseWriter, r *http.Request, c *api.Client, t proto.Task) {
	tail := 200
	if q := r.URL.Query().Get("tail"); q != "" {
		n, e := strconv.Atoi(q)
		if e != nil || n < 0 || n > 10000 {
			fail(w, 400, "invalid_tail")
			return
		}
		tail = n
	}
	ctx := r.Context()
	follow := r.URL.Query().Get("follow") == "1"
	w.Header().Set("Content-Type", "application/x-ndjson")
	var offset int64
	for {
		var b strings.Builder
		var err error
		if t.Log != nil {
			if !validFile(t, *t.Log) {
				fail(w, 400, "invalid_log")
				return
			}
			if tail >= 0 {
				var data []byte
				data, offset, err = c.ReadLog(ctx, *t.Log, tail)
				b.Write(data)
				tail = -1
			} else {
				var n int64
				n, err = c.AppendLog(ctx, *t.Log, offset, &b)
				offset += n
			}
			if err != nil {
				send(w, object{"error_code": "log_unavailable"})
				return
			}
		}
		if b.Len() > 0 || !follow {
			send(w, object{"text": b.String()})
		}
		if follow && !active(t) {
			send(w, object{"done": true})
			return
		}
		if !follow || http.NewResponseController(w).Flush() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
		t, err = c.GetTask(ctx, proto.GetTaskRequest{ID: t.ID})
		if err != nil {
			return
		}
	}
}
