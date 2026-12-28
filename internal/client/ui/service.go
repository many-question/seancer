// Package ui serves the authenticated loopback dashboard.
package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	assets "github.com/many-question/seancer/apps/ui"
	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/config"
	"github.com/many-question/seancer/internal/client/router"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/loopback"
)

type object = map[string]any
type service struct {
	*router.Router
	pool        *router.TransportPool
	mu          sync.RWMutex
	servers     []config.Server
	version     string
	commit      string
	releasesAPI string
	updateMu    sync.Mutex
	updateCache *updateResult
	updateAt    time.Time
}

func Serve(ctx context.Context, rt *router.Router, addr string, panel, machine bool, in io.Reader, out io.Writer, allowed ...string) error {
	return ServeWithBuild(ctx, rt, addr, panel, machine, "dev", "", in, out, allowed...)
}

func ServeWithBuild(ctx context.Context, rt *router.Router, addr string, panel, machine bool, version, commit string, in io.Reader, out io.Writer, allowed ...string) error {
	s := &service{Router: rt, servers: rt.Config.Servers, version: version, commit: commit}
	defer func() {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if s.pool != nil {
			s.pool.CloseIdleConnections()
		}
	}()
	return loopback.Serve(ctx, s.handler, addr, panel, machine, in, out, allowed...)
}

func (s *service) handler(origin, key string, allowed ...string) http.Handler {
	s.pool = new(router.TransportPool)
	m := http.NewServeMux()
	m.HandleFunc("GET /api/overview", s.overview)
	m.HandleFunc("GET /api/update", s.update)
	m.HandleFunc("GET /api/preferences", s.preferences)
	m.HandleFunc("PUT /api/preferences", s.preferences)
	m.HandleFunc("GET /api/events", s.events)
	m.HandleFunc("GET /api/servers/{name}", s.node)
	m.HandleFunc("POST /api/servers/{name}/accept", s.node)
	const task = "/api/tasks/{name}/{id}"
	for _, pattern := range []string{"GET " + task, "GET " + task + "/logs", "GET " + task + "/outputs/{key}", "POST " + task + "/cancel", "POST " + task + "/cleanup"} {
		m.HandleFunc(pattern, s.task)
	}
	m.HandleFunc("GET /api/config/servers", s.settings)
	m.HandleFunc("PUT /api/config/servers", s.settings)
	m.HandleFunc("POST /api/config/servers/test", s.test)
	return loopback.Protect(assets.Files, m, origin, key, allowed...)
}

func send(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
func fail(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	send(w, object{"error_code": code})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		fail(w, 400, "bad_request")
		return false
	}
	return true
}

func (s *service) snapshot() []config.Server {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.servers
}

// Pin the configured aliases and transports together for an entire request.
func (s *service) view() *service {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rt := *s.Router
	rt.Pool = s.pool
	rt.Config.Servers = s.servers
	return &service{Router: &rt, servers: s.servers}
}

func configError(w http.ResponseWriter, err error) {
	if errors.Is(err, config.ErrTargetChanged) {
		fail(w, 400, "target_changed")
	} else {
		fail(w, 400, "invalid_config")
	}
}

func (s *service) settings(w http.ResponseWriter, r *http.Request) {
	file, _ := config.UserConfigPath()
	project, _ := config.ProjectConfigPath()
	if r.Method == "PUT" {
		var body struct{ Servers []config.ServerUpdate }
		if !decode(w, r, &body) {
			return
		}
		if body.Servers == nil {
			fail(w, 400, "missing_servers")
			return
		}
		s.mu.Lock()
		err := config.SaveUserServers(file, body.Servers)
		if err == nil {
			var cfg config.Config
			cfg, err = config.Load()
			if err == nil {
				s.pool.CloseIdleConnections()
				s.pool = new(router.TransportPool)
				s.servers = cfg.Servers
			}
		}
		s.mu.Unlock()
		if err != nil {
			configError(w, err)
			return
		}
	}
	rows := []object{}
	for _, v := range s.snapshot() {
		rows = append(rows, v.Redacted())
	}
	send(w, object{"credentials": config.Credentials(file), "servers": rows, "user_config_path": file, "project_config_path": project})
}

func (s *service) connect(ctx context.Context, v config.Server, action string) (*api.Client, api.ServerInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rt := *s.Router
	if action == "test" {
		rt.Pool = new(router.TransportPool)
		defer rt.Pool.CloseIdleConnections()
	}
	c, err := rt.ClientFor(ctx, v)
	if err != nil {
		return nil, api.ServerInfo{}, err
	}
	i, err := c.ServerInfo(ctx)
	if err != nil {
		return nil, api.ServerInfo{}, err
	}
	if i.InstanceID == "" || i.User == "" {
		return nil, api.ServerInfo{}, errors.New("missing identity")
	}
	switch action {
	case "test":
		var changed bool
		changed, err = s.State.InstanceChanged(ctx, v.Name, v.URL, i.InstanceID)
		if changed {
			err = state.ErrInstanceChanged
		}
	default:
		err = s.Bind(ctx, v, i.Info, action == "accept")
	}
	return c, i, err
}

func code(err error) string {
	var e *api.APIError
	var re *router.Error
	switch {
	case err == nil:
		return ""
	case errors.Is(err, state.ErrInstanceChanged):
		return "instance_changed"
	case api.TLSCode(err) != "":
		return api.TLSCode(err)
	case errors.As(err, &re) && re.Code == "invalid_credentials":
		return "invalid_credentials"
	case errors.As(err, &e) && e.StatusCode == 401 || strings.HasPrefix(err.Error(), "HTTP 401:"):
		return "unauthorized"
	default:
		return "offline"
	}
}

func (s *service) test(w http.ResponseWriter, r *http.Request) {
	var u config.ServerUpdate
	if !decode(w, r, &u) {
		return
	}
	old := s.snapshot()
	if u.URL == "" {
		for _, v := range old {
			if u.Name == v.Name {
				u.URL = v.URL
				u.KeepSecret = true
			}
		}
	}
	v, err := u.Resolve(old)
	if err != nil {
		configError(w, err)
		return
	}
	_, i, err := s.connect(r.Context(), v, "test")
	k := code(err)
	msg := map[string]string{"unauthorized": "401 未授权", "offline": "网络或服务异常", "invalid_credentials": "凭证不可用", "instance_changed": "实例指纹变更"}
	if api.TLSCode(err) != "" {
		msg[k] = k
	}
	var status int
	var ae *api.APIError
	if errors.As(err, &ae) {
		status = ae.StatusCode
	} else if err != nil {
		// An upstream proxy may return a plain HTTP error without an API envelope.
		fmt.Sscanf(err.Error(), "HTTP %d:", &status)
	}
	out := object{
		"tls_verified": i.PeerNotAfter != nil, "server_not_after": i.PeerNotAfter,
		"ok": err == nil, "user": i.User, "instance_id": i.InstanceID, "instance_changed": k == "instance_changed",
		"server_version": i.ServerVersion, "protocol_version": i.Protocol, "error_code": k, "error_message": msg[k],
	}
	if status != 0 {
		out["error_status"] = status
	}
	send(w, out)
}
