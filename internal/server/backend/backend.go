package backend

import (
	"time"

	"github.com/many-question/seancer/internal/proto"
)

type Condition int

const (
	Unconditional Condition = iota
	OnlyIfUnstarted
)

type Outcome int

const (
	Uncertain Outcome = iota
	WithdrawnUnstarted
	StoppedAfterStart
)

type Usage struct {
	CPUSeconds float64
	PeakMB     int64
	OOM        bool
}
type Stop struct {
	Outcome   Outcome
	StartedAt time.Time
	Usage     Usage
}
type Spec struct {
	Deadline                            time.Time
	Grace                               time.Duration
	Cgroup                              string
	TaskID, DispatchID, Dir, RunFile    string
	Kind, Token, URL, AdapterDir, Bwrap string
	Exec, Env                           []string
	Sandbox                             bool
	Mode                                proto.Mode
	Resources                           proto.Resources
	Inputs, Entries                     map[string]string
}
type Handle struct {
	TaskID, DispatchID, Ref, RunFile string
}
type Exit struct {
	FinishedAt time.Time
	TimedOut   bool
	Result     proto.Result
	Usage      Usage
	Err        error
}

// Start returns a blocked process. Release(false) aborts it before execution.
type Run struct {
	// Local shims enforce the deadline themselves. The monitor is a backstop.
	TimeoutGrace time.Duration
	Handle       Handle
	Release      func(bool) error
	Done         <-chan Exit
}
type Backend interface {
	Start(Spec) (Run, error)
	Cancel(Handle, Condition) Stop
	VerifyIdentity(Handle) bool
	SampleUsage(Handle) Usage
	Cleanup(Handle) error
}
