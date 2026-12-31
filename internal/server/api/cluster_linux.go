package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/scheduler"
	"github.com/many-question/seancer/internal/server/store"
)

const syncPath = "/v1/_gateway/sync"
const gatewayBudget = "X-Seancer-Gateway-Budget"

type budgetHeader struct{}

func syncWorker(w http.ResponseWriter, r *http.Request, c config.Config, db *store.Store, a *scheduler.Admission) {
	h := r.Header
	if r.Method != "POST" || r.URL.EscapedPath() != syncPath || len(h.Values(gatewayKey)) != 1 || c.Gateway.Key == "" ||
		subtle.ConstantTimeCompare([]byte(h.Get(gatewayKey)), []byte(c.Gateway.Key)) != 1 ||
		len(h.Values("Authorization"))+len(h.Values(gatewayUser))+len(h.Values(relayHop)) != 0 {
		unauthorized(w)
		return
	}
	var req store.SyncRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20))
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.Version != 1 || req.EntryID == "" || req.EntryID == db.InstanceID || req.IssuedAt.IsZero() || req.Users == nil {
		reject(w, proto.BadRequest, "invalid wallet sync or price unit", "")
		return
	}
	if req.Unit != db.Unit {
		db.InstallGate(req, true)
		reject(w, proto.BadRequest, "cluster price unit mismatch", "")
		return
	}
	sample, err := db.Sample(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	if req.WorkerID == db.InstanceID {
		changed := db.InstallGate(req, true)
		for _, u := range sample.Users {
			if changed[u.Username] {
				a.CreditChanged(u.UID)
			}
		}
	}
	send(w, 200, sample)
}

// Called only after the gateway key and username have both been authenticated.
func applyGrant(r *http.Request, u store.User, db *store.Store, a *scheduler.Admission) (*http.Request, error) {
	h := r.Header
	raw, err := base64.RawURLEncoding.DecodeString(h.Get(gatewayBudget))
	var g store.Grant
	if err != nil || len(h.Values(gatewayBudget)) != 1 || json.Unmarshal(raw, &g) != nil || g.Username != u.Name || g.IssuedAt.IsZero() {
		return nil, errors.New("invalid gateway budget")
	}
	if g.Budget.Unit != db.Unit {
		db.InstallGate(store.SyncRequest{IssuedAt: g.IssuedAt, Unit: g.Budget.Unit}, true)
		return r, nil
	}
	if g.WorkerID != db.InstanceID {
		return r, nil
	}
	g.Budget.Shared = true
	if g.Budget.WalletID == "" {
		g.Budget.WalletID = db.EntryID()
	}
	update := store.SyncRequest{WorkerID: g.WorkerID, IssuedAt: g.IssuedAt, Users: []store.Credit{g.Credit}}
	if db.InstallGate(update, false)[u.Name] {
		a.CreditChanged(u.ID)
	}
	return r.WithContext(context.WithValue(r.Context(), budgetHeader{}, g)), nil
}

func proxyBudget(r *http.Request, db *store.Store) (*http.Request, error) {
	req, err := db.Credits(r.Context(), r.PathValue("name"), user(r).ID)
	if err != nil {
		return nil, err
	}
	if len(req.Users) != 1 {
		return nil, sql.ErrNoRows
	}
	raw, err := json.Marshal(store.Grant{Credit: req.Users[0], WorkerID: req.WorkerID, IssuedAt: req.IssuedAt})
	if err != nil {
		return nil, err
	}
	return r.WithContext(context.WithValue(r.Context(), budgetHeader{}, base64.RawURLEncoding.EncodeToString(raw))), nil
}

// Start one serial poller per source. Snapshot reads and imports finish on
// opposite sides of the network exchange; no DB or scheduler lock spans it.
func (s *Server) StartClusterSync(parent context.Context, c config.Config, db *store.Store) func() {
	if !c.Server.ClusterWallet || c.Gateway.Enabled {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	client := syncClient()
	for _, r := range c.Relays {
		if r.Disabled {
			continue
		}
		wg.Go(func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				if err := syncRelay(ctx, client, r, db, s.admission); err != nil && ctx.Err() == nil {
					log.Printf("wallet sync %s: %v", r.Name, err)
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	return func() { cancel(); wg.Wait() }
}

func syncRelay(ctx context.Context, client *http.Client, relay config.Relay, db *store.Store, a *scheduler.Admission) error {
	for range 2 {
		req, err := db.Credits(ctx, relay.Name, "")
		if err != nil {
			return err
		}
		m, err := exchange(ctx, client, relay, req)
		if err != nil {
			return err
		}
		if err = db.ImportSample(ctx, relay.Name, m); err != nil {
			return err
		}
		a.CreditChanged("")
		if m.InstanceID == req.WorkerID {
			return nil
		}
		// A new instance must see its own imported counters before installing a gate.
	}
	return errors.New("worker identity changed during handshake")
}

func syncClient() *http.Client {
	return &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func exchange(ctx context.Context, client *http.Client, relay config.Relay, req store.SyncRequest) (store.Sample, error) {
	var out store.Sample
	raw, err := json.Marshal(req)
	if err != nil {
		return out, err
	}
	r, err := http.NewRequestWithContext(ctx, "POST", relay.URL+syncPath, bytes.NewReader(raw))
	if err != nil {
		return out, err
	}
	r.Header.Set(gatewayKey, string(relay.GatewayKey))
	r.Header.Set("Content-Type", "application/json")
	res, err := client.Do(r)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return out, fmt.Errorf("worker HTTP %d", res.StatusCode)
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, 32<<20))
	if dec.Decode(&out) != nil || dec.Decode(new(any)) != io.EOF {
		return out, errors.New("invalid meter response")
	}
	return out, nil
}
