package idgen

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
)

func TestMonotonic(t *testing.T) {
	g := New()
	now := time.UnixMilli(1000)
	g.now = func() time.Time { return now }
	var prev string
	for i := range 10000 {
		if i == 5000 {
			now = now.Add(-time.Millisecond)
		}
		id, err := g.Next("")
		if err != nil || id <= prev {
			t.Fatal(i, id, prev, err)
		}
		v, err := ulid.ParseStrict(id)
		if err != nil || v.Time() != 1000 {
			t.Fatal(v, err)
		}
		prev = id
	}
}

func TestConcurrent(t *testing.T) {
	g := New()
	var wg sync.WaitGroup
	var ids sync.Map
	for range 16 {
		wg.Go(func() {
			for range 500 {
				id, err := g.Next("tsk_")
				if _, seen := ids.LoadOrStore(id, true); seen || err != nil {
					t.Error(id, err)
				}
			}
		})
	}
	wg.Wait()
}

func TestPrefixes(t *testing.T) {
	for prefix, gen := range map[string]func() (string, error){"tsk_": Task, "quo_": Quote, "run_": Run, "evt_": Event, "op_": Operation, "dsp_": Dispatch} {
		id, err := gen()
		if err != nil || !strings.HasPrefix(id, prefix) || len(id) != len(prefix)+26 {
			t.Error(id, err)
		}
	}
}
