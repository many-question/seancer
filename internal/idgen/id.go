// Package idgen generates process-local monotonically ordered ULIDs.
package idgen

import (
	"crypto/rand"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
)

type Generator struct {
	mu      sync.Mutex
	now     func() time.Time
	last    uint64
	entropy *ulid.MonotonicEntropy
}

func New() *Generator {
	return &Generator{now: time.Now, entropy: ulid.Monotonic(rand.Reader, 1)}
}

// Next clamps clock regressions so entropy continues increasing within the last millisecond.
func (g *Generator) Next(prefix string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.last = max(g.last, ulid.Timestamp(g.now()))
	id, err := ulid.New(g.last, g.entropy)
	if err != nil {
		return "", err
	}
	return prefix + id.String(), nil
}

var defaultGenerator = New()

func Task() (string, error)      { return defaultGenerator.Next("tsk_") }
func Quote() (string, error)     { return defaultGenerator.Next("quo_") }
func Run() (string, error)       { return defaultGenerator.Next("run_") }
func Event() (string, error)     { return defaultGenerator.Next("evt_") }
func Operation() (string, error) { return defaultGenerator.Next("op_") }
func Dispatch() (string, error)  { return defaultGenerator.Next("dsp_") }
