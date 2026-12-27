package ops

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	assets "github.com/many-question/seancer/apps/ops-ui"
	"github.com/many-question/seancer/internal/loopback"
)

func (m *Manager) Serve(ctx context.Context, addr string, panel, machine bool, in io.Reader, out io.Writer) error {
	return loopback.Serve(ctx, m.handler, addr, panel, machine, in, out)
}

func (m *Manager) handler(origin, key string, _ ...string) http.Handler {
	mux := http.NewServeMux()
	for pattern, action := range map[string]string{
		"GET /api/fleet": "status", "GET /api/pdks": "pdk list", "GET /api/logs/{node}": "logs",
		"POST /api/users/{user}/credit": "user credit", "POST /api/users/{user}/budget": "user budget",
		"GET /api/users/{user}": "user show", "POST /api/users/{user}/limits": "user limits",
		"GET /api/users": "user list", "POST /api/users": "user create",
		"POST /api/users/{user}/state": "user state", "POST /api/users/{user}/quota": "quota set",
		"GET /api/users/{user}/keys": "key list", "POST /api/users/{user}/keys": "key create",
		"POST /api/keys/{id}/revoke": "key revoke",
		"POST /api/service/start":    "service start", "POST /api/service/stop": "service stop", "POST /api/service/restart": "service restart",
		"POST /api/deploy/bin": "deploy bin", "POST /api/deploy/adapter": "deploy adapter",
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			enc := json.NewEncoder(w)
			bad := func(msg string) { w.WriteHeader(400); enc.Encode(object{"ok": false, "error": msg}) }
			op := action
			var req struct {
				Options
				Enabled *bool `json:"enabled"`
			}
			if r.Method == "POST" {
				dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
				dec.DisallowUnknownFields()
				if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF {
					bad("invalid request")
					return
				}
			} else if action == "logs" {
				req.Node = r.PathValue("node")
				if v := r.URL.Query().Get("lines"); v != "" {
					n, e := strconv.Atoi(v)
					if e != nil || n < 1 {
						bad("invalid lines")
						return
					}
					req.Lines = n
				}
			}
			if req.Node == "" && action != "logs" {
				req.Node = r.URL.Query().Get("node")
			}
			if user := r.PathValue("user"); user != "" {
				req.User = user
			}
			if action == "key revoke" {
				req.User = r.PathValue("id")
			}
			if action == "user state" {
				if req.Enabled == nil {
					bad("enabled required")
					return
				}
				op = "user disable"
				if *req.Enabled {
					op = "user enable"
				}
			}
			res, err := m.Execute(r.Context(), op, req.Options)
			if err != nil {
				bad(err.Error())
				return
			}
			enc.Encode(res)
		})
	}
	return loopback.Protect(assets.Files, mux, origin, key)
}
