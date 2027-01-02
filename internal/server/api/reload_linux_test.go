package api

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

func TestConcurrentReload(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	c := config.Defaults()
	c.Budget = config.Budget{Cap: 100, RefillAmount: 10, RefillPeriodS: 60}
	c.Limits.MaxUserCPU = c.Backend.CPU
	db, err := store.Open(ctx, filepath.Join(root, "db"), c.Limits.Storage, 0)
	must(t, err)
	defer db.Close()
	must(t, db.Configure(c))
	files := storage.New(db, root, c.Limits.Upload)
	must(t, files.Identity())
	_, err = db.CreateUser(ctx, "test", nil, files.Prepare)
	must(t, err)
	key, err := db.CreateKey(ctx, "test", "")
	must(t, err)
	reg, err := kinds.New("basic", nil)
	must(t, err)
	s := New(c, db, files, reg)
	defer s.Close()
	var wg sync.WaitGroup
	for _, path := range []string{"info", "kinds", "kinds/echo", "usage", "quotes"} {
		wg.Go(func() {
			for range 24 {
				method, body, want := "GET", "", 200
				if path == "quotes" {
					method, body, want = "POST", `{"kind":"echo","resources":{"cpu":1,"memory_mb":128,"max_runtime_s":30}}`, 201
				}
				r := httptest.NewRequest(method, "/v1/"+path, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer "+key)
				w := httptest.NewRecorder()
				s.ServeHTTP(w, r)
				if w.Code != want {
					t.Errorf("%s: %d %s", path, w.Code, w.Body)
					return
				}
				if path == "info" {
					var v proto.Info
					if json.Unmarshal(w.Body.Bytes(), &v) != nil || v.Capacity == nil || v.Capacity.TotalCPU != v.Limits.MaxUserCPU {
						t.Errorf("inconsistent snapshot: %s", w.Body)
						return
					}
				}
			}
		})
	}
	defer wg.Wait()
	for i := range 16 {
		next := c
		next.Backend.CPU = int64(i + 1)
		next.Limits.MaxUserCPU = next.Backend.CPU
		next.Limits.Storage += int64(i)
		next.Price.Storage = float64(i)
		next.Budget.Cap += float64(i)
		reg, err := kinds.New("basic", nil)
		must(t, err)
		must(t, s.Reload(ctx, next, reg))
	}
}
