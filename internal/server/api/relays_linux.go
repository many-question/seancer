package api

import (
	"crypto/subtle"
	"database/sql"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

const gatewayKey = "X-Seancer-Gateway-Key"
const gatewayUser = "X-Seancer-Gateway-User"
const relayHop = "X-Seancer-Relay-Hop"

func authenticate(r *http.Request, g config.Gateway, db *store.Store, files *storage.Files) (store.User, error) {
	if keys := r.Header.Values(gatewayKey); g.Enabled && len(keys) > 0 {
		if len(keys) != 1 || len(r.Header.Values(gatewayUser)) != 1 || g.Key == "" || subtle.ConstantTimeCompare([]byte(keys[0]), []byte(g.Key)) != 1 {
			return store.User{}, sql.ErrNoRows
		}
		return db.GatewayUser(r.Context(), r.Header.Get(gatewayUser), g.AutoCreateUser == nil || *g.AutoCreateUser, files.Prepare)
	}
	h := strings.Fields(r.Header.Get("Authorization"))
	if len(h) != 2 || !strings.EqualFold(h[0], "Bearer") || len(r.Header.Values("Authorization")) != 1 {
		return store.User{}, sql.ErrNoRows
	}
	return db.Authenticate(r.Context(), h[1])
}

func relayHandler(c config.Config, db *store.Store) http.HandlerFunc {
	proxies := map[string]*httputil.ReverseProxy{}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	transport.ResponseHeaderTimeout = 0
	for _, relay := range c.Relays {
		if relay.Disabled {
			continue
		}
		target, _ := url.Parse(relay.URL)
		proxies[relay.Name] = &httputil.ReverseProxy{
			FlushInterval: -1,
			Transport:     transport,
			Rewrite: func(p *httputil.ProxyRequest) {
				// Keep escaped file segments and raw query intact when replacing the prefix.
				raw := strings.SplitN(p.In.URL.EscapedPath(), "/", 6)[5]
				p.Out.URL.RawPath = "/v1/" + raw
				p.Out.URL.Path = "/v1/" + p.In.PathValue("path")
				p.SetURL(target)
				p.Out.URL.RawQuery = p.In.URL.RawQuery
				h := p.Out.Header
				h.Del("Authorization")
				for key := range h {
					if strings.HasPrefix(strings.ToLower(key), "x-seancer-gateway-") {
						h.Del(key)
					}
				}
				h.Set(gatewayKey, string(relay.GatewayKey))
				h.Set(gatewayUser, user(p.In).Name)
				h.Set(relayHop, "1")
				if v, ok := p.In.Context().Value(budgetHeader{}).(string); ok {
					h.Set(gatewayBudget, v)
				}
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				send(w, 502, proto.ErrorResponse{Error: proto.RequestError{Code: proto.Internal, Message: "relay upstream unavailable"}})
			},
		}
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values(relayHop)) > 0 {
			reject(w, proto.BadRequest, "relay hop limit exceeded", "")
			return
		}
		if user(r).TaskID != "" || c.Gateway.Enabled && len(r.Header.Values(gatewayKey)) > 0 {
			unauthorized(w)
			return
		}
		p := proxies[r.PathValue("name")]
		if p == nil {
			fail(w, sql.ErrNoRows)
			return
		}
		suffix := r.PathValue("path")
		seg, _, _ := strings.Cut(suffix, "/")
		if strings.EqualFold(seg, "_gateway") {
			unauthorized(w)
			return
		}
		if c.Server.ClusterWallet {
			switch suffix {
			case "tasks", "tasks/batch", "quotes", "usage":
				var err error
				r, err = proxyBudget(r, db)
				if err != nil {
					fail(w, err)
					return
				}
			}
		}
		p.ServeHTTP(w, r)
	}
}
