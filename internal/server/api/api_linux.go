package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"runtime"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/scheduler"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

type principal struct{}

func user(r *http.Request) store.User { return r.Context().Value(principal{}).(store.User) }

type Server struct {
	http.Handler
	admission *scheduler.Admission
}

func (s *Server) Close() { s.admission.Close() }
func New(c config.Config, db *store.Store, files *storage.Files, registry *kinds.Registry) *Server {
	return NewWithBackend(c, db, files, registry, &backend.LocalBackend{Grace: time.Duration(c.Backend.Grace) * time.Second})
}
func NewWithBackend(c config.Config, db *store.Store, files *storage.Files, registry *kinds.Registry, b backend.Backend) *Server {
	a := scheduler.New(c, db, files, registry, nil)
	return Start(c, db, files, registry, a, b)
}

// Start uses the same admission and cache that completed boot recovery.
func Start(c config.Config, db *store.Store, files *storage.Files, registry *kinds.Registry, a *scheduler.Admission, b backend.Backend) *Server {
	a.Start(b)
	return &Server{routes(c, db, files, registry, a), a}
}

func NewWithExecutor(c config.Config, db *store.Store, files *storage.Files, registry *kinds.Registry, executor scheduler.ImmediateExecutor) http.Handler {
	if executor == nil {
		return New(c, db, files, registry)
	}
	return routes(c, db, files, registry, scheduler.New(c, db, files, registry, executor))
}
func routes(c config.Config, db *store.Store, files *storage.Files, registry *kinds.Registry, admission *scheduler.Admission) http.Handler {
	mux := http.NewServeMux()
	taskRoutes(mux, admission, c.Limits.Wait)
	post := func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, proto.MaxRequestBytes))
		if err != nil {
			reject(w, proto.BadRequest, "cannot read request within 1 MiB", "")
			return
		}
		switch r.URL.Path {
		case "/v1/tasks/batch":
			v, err := admission.Batch(r.Context(), user(r).ID, raw)
			if err != nil {
				fail(w, err)
				return
			}
			send(w, 201, v)
			return
		case "/v1/purge":
			v, err := admission.Purge(r.Context(), user(r).ID, raw)
			if err != nil {
				fail(w, err)
				return
			}
			send(w, 200, v)
			return
		case "/v1/quotes":
			q, err := admission.Quote(r.Context(), user(r).ID, raw)
			if err != nil {
				fail(w, err)
				return
			}
			send(w, 201, q)
			return
		}
		t, err := admission.Submit(r.Context(), user(r).ID, raw)
		if err != nil {
			fail(w, err)
			return
		}
		status := 201
		if t.Mode == proto.Call {
			status = 200
		}
		send(w, status, t)
	}
	mux.HandleFunc("POST /v1/quotes", post)
	mux.HandleFunc("POST /v1/tasks", post)
	mux.HandleFunc("POST /v1/tasks/batch", post)
	mux.HandleFunc("POST /v1/purge", post)
	mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, r *http.Request) {
		u := user(r)
		info := c.Info(db.InstanceID, u.Name, u.Quota)
		limits, err := admission.UserLimits(r.Context(), u.ID)
		if err != nil {
			fail(w, err)
			return
		}
		capacity, available := admission.Ledger.SnapshotUser(u.ID, limits)
		if limits.CPU > 0 || limits.MemoryMB > 0 {
			info.UserCapacity = &available
			info.Limits.MaxUserCPU, info.Limits.MaxUserMemoryMB = limits.CPU, limits.MemoryMB
			for _, v := range []*proto.Resources{info.Limits.Call, info.Limits.Batch, &info.Limits.Service.Resources} {
				if limits.CPU > 0 {
					v.CPU = min(v.CPU, limits.CPU)
				}
				if limits.MemoryMB > 0 {
					v.MemoryMB = min(v.MemoryMB, limits.MemoryMB)
				}
			}
		}
		info.Capacity = &capacity
		if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
			load := proto.HostLoad{CPUCount: int64(runtime.NumCPU())}
			if _, err := fmt.Sscan(string(raw), &load.Load1, &load.Load5); err == nil {
				info.HostLoad = &load
			}
		}
		send(w, 200, info)
	})
	mux.HandleFunc("GET /v1/kinds", func(w http.ResponseWriter, r *http.Request) { send(w, 200, registry.List()) })
	mux.HandleFunc("GET /v1/kinds/{kind}", func(w http.ResponseWriter, r *http.Request) {
		k, ok := registry.Get(r.PathValue("kind"))
		if !ok {
			fail(w, sql.ErrNoRows)
			return
		}
		send(w, 200, k)
	})
	mux.HandleFunc("GET /v1/usage", func(w http.ResponseWriter, r *http.Request) {
		var since *time.Time
		q := r.URL.Query()
		if q.Has("since") {
			t, err := time.Parse(time.RFC3339Nano, q.Get("since"))
			if err != nil || len(q["since"]) != 1 {
				reject(w, proto.BadRequest, "since must be one RFC 3339 timestamp", "")
				return
			}
			since = &t
		}
		out, err := db.Usage(r.Context(), user(r).ID, since)
		if err != nil {
			fail(w, err)
			return
		}
		if grant, ok := r.Context().Value(budgetHeader{}).(store.Grant); ok {
			out.Budget = &grant.Budget
		}
		send(w, 200, out)
	})
	mux.HandleFunc("GET /v1/files", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Has("dir") && q.Get("dir") == "" {
			fail(w, storage.Invalid)
			return
		}
		out, err := files.List(r.Context(), user(r).ID, q.Get("dir"), q.Get("after"))
		if err != nil {
			fail(w, err)
			return
		}
		send(w, 200, out)
	})
	mux.HandleFunc("PUT /v1/files/{name...}", func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > c.Limits.Upload {
			fail(w, storage.TooLarge)
			return
		}
		f, created, err := files.Put(r.Context(), user(r).ID, r.PathValue("name"), r.Body)
		if err != nil {
			fail(w, err)
			return
		}
		status := 200
		if created {
			status = 201
		}
		send(w, status, f)
	})
	mux.HandleFunc("GET /v1/files/{path...}", func(w http.ResponseWriter, r *http.Request) {
		f, err := files.Open(r.Context(), user(r).ID, r.PathValue("path"))
		if err != nil {
			fail(w, err)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(&download{ResponseWriter: w}, r, info.Name(), info.ModTime(), f)
	})
	mux.HandleFunc("DELETE /v1/files/{path...}", func(w http.ResponseWriter, r *http.Request) {
		if err := files.Delete(r.Context(), user(r).ID, r.PathValue("path")); err != nil {
			fail(w, err)
			return
		}
		send(w, 200, proto.DeleteResponse{Deleted: true})
	})
	mux.HandleFunc("/v1/relays/{name}/v1/{path...}", relayHandler(c, db))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fail(w, sql.ErrNoRows) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if db.Managed && r.URL.Path == syncPath {
			syncWorker(w, r, c, db, admission)
			return
		}
		u, err := authenticate(r, c.Gateway, db, files)
		if errors.Is(err, sql.ErrNoRows) || (u.TaskID != "" && r.Method == "POST" && r.URL.Path == "/v1/purge") {
			unauthorized(w)
			return
		}
		if err != nil {
			fail(w, err)
			return
		}
		if db.Managed && len(r.Header.Values(gatewayKey)) > 0 && len(r.Header.Values(gatewayBudget)) > 0 {
			r, err = applyGrant(r, u, db, admission)
			if err != nil {
				reject(w, proto.BadRequest, err.Error(), "")
				return
			}
		}
		// Reject ambiguous paths before ServeMux can issue a cleaning redirect.
		p := r.URL.Path
		if path.Clean(p) != strings.TrimSuffix(p, "/") || strings.Contains(p, "//") || strings.ContainsAny(p, "\\\x00") || (p == "/v1/files" && r.Method != "GET" && r.Method != "HEAD") {
			fail(w, storage.Invalid)
			return
		}
		if _, err = url.ParseQuery(r.URL.RawQuery); err != nil {
			reject(w, proto.BadRequest, "malformed query", "")
			return
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principal{}, u)))
	})
}

func send(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write JSON: %v", err)
	}
}
func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	reject(w, proto.Unauthorized, "valid bearer token required", "")
}
func reject(w http.ResponseWriter, code proto.ErrorCode, msg string, reason proto.ConflictReason) {
	send(w, code.HTTPStatus(), proto.ErrorResponse{Error: proto.RequestError{Code: code, Message: msg, Reason: reason}})
}
func fail(w http.ResponseWriter, err error) {
	var mismatch *scheduler.Mismatch
	var rejection *scheduler.Rejection
	switch {
	case errors.As(err, &rejection):
		send(w, rejection.Code.HTTPStatus(), proto.ErrorResponse{Error: rejection.RequestError})
	case errors.As(err, &mismatch):
		send(w, 409, proto.ErrorResponse{Error: proto.RequestError{Code: proto.Conflict, Reason: proto.VersionMismatch, Message: err.Error()}, Task: &mismatch.Task})
	case errors.Is(err, storage.Unstable):
		reject(w, proto.Conflict, err.Error(), "")
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, fs.ErrNotExist):
		reject(w, proto.NotFound, "resource not found", "")
	case errors.Is(err, storage.Invalid):
		reject(w, proto.BadRequest, err.Error(), "")
	case errors.Is(err, storage.Active):
		reject(w, proto.Conflict, storage.Active.Error(), proto.NotTerminal)
	case errors.Is(err, storage.Full):
		reject(w, proto.StorageFull, storage.Full.Error(), "")
	case errors.Is(err, storage.TooLarge):
		reject(w, proto.Unsupported, storage.TooLarge.Error(), "")
	default:
		log.Printf("request: %v", err)
		reject(w, proto.Internal, "internal server error", "")
	}
}

// Keep ServeContent's range headers but replace its plain text error body.
type download struct {
	http.ResponseWriter
	failed bool
}

func (d *download) WriteHeader(status int) {
	if status == 416 {
		d.failed = true
		send(d.ResponseWriter, status, proto.ErrorResponse{Error: proto.RequestError{Code: proto.BadRequest, Message: "invalid or unsatisfiable byte range"}})
		return
	}
	d.ResponseWriter.WriteHeader(status)
}
func (d *download) Write(b []byte) (int, error) {
	if d.failed {
		return len(b), nil
	}
	return d.ResponseWriter.Write(b)
}
