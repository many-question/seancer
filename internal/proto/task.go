package proto

import (
	"encoding/json"
	"errors"
	"time"
)

type Mode string

const (
	Call    Mode = "call"
	Batch   Mode = "batch"
	Service Mode = "service"
)

type State string

const (
	Queued    State = "queued"
	Running   State = "running"
	Succeeded State = "succeeded"
	Failed    State = "failed"
	Canceled  State = "canceled"
)

type Verdict string

const (
	Pass Verdict = "pass"
	Fail Verdict = "fail"
	None Verdict = "none"
)

// InputRef preserves the object form even if entry was omitted.
type InputRef struct {
	File   string  `json:"file"`
	Entry  *string `json:"entry,omitempty"`
	Object bool    `json:"-"`
}

func (r InputRef) MarshalJSON() ([]byte, error) {
	if !r.Object && r.Entry == nil {
		return json.Marshal(r.File)
	}
	type object InputRef
	return json.Marshal(object(r))
}

func (r *InputRef) UnmarshalJSON(b []byte) error {
	var v InputRef
	if b[0] == '"' {
		if err := json.Unmarshal(b, &v.File); err != nil {
			return err
		}
	} else {
		type object InputRef
		if err := json.Unmarshal(b, (*object)(&v)); err != nil {
			return err
		}
		v.Object = true
	}
	if v.File == "" {
		return errors.New("input requires a nonempty file")
	}
	*r = v
	return nil
}

type Extensions map[string]json.RawMessage
type TaskRequest struct {
	Kind        string              `json:"kind"`
	KindVersion *string             `json:"kind_version,omitempty"`
	Mode        Mode                `json:"mode,omitempty"`
	Inputs      map[string]InputRef `json:"inputs,omitempty"`
	Params      json.RawMessage     `json:"params,omitempty"`
	Resources   Resources           `json:"resources"`
	After       []string            `json:"after,omitempty"`
	Labels      map[string]string   `json:"labels,omitempty"`
	Parent      *string             `json:"parent,omitempty"`
	Quote       string              `json:"quote,omitempty"`
	RequestID   string              `json:"request_id,omitempty"`
	Extensions  Extensions          `json:"-"`
}

type BatchTaskRequest struct {
	RequestID  string                 `json:"request_id,omitempty"`
	Tasks      map[string]TaskRequest `json:"tasks"`
	Extensions Extensions             `json:"-"`
}

type BatchTaskResponse struct {
	Tasks map[string]Task `json:"tasks"`
}

type Task struct {
	ID          string              `json:"id"`
	Version     int64               `json:"version"`
	Kind        string              `json:"kind"`
	KindVersion *string             `json:"kind_version"`
	Mode        Mode                `json:"mode"`
	State       State               `json:"state"`
	Message     *string             `json:"message"`
	Dir         string              `json:"dir"`
	Log         *string             `json:"log"`
	Inputs      map[string]InputRef `json:"inputs"`
	Params      json.RawMessage     `json:"params"`
	Resources   Resources           `json:"resources"`
	After       []string            `json:"after"`
	Labels      map[string]string   `json:"labels"`
	Parent      *string             `json:"parent"`
	CreatedAt   time.Time           `json:"created_at"`
	StartedAt   *time.Time          `json:"started_at"`
	EndedAt     *time.Time          `json:"ended_at"`
	Quote       QuoteSnapshot       `json:"quote"`
	Usage       TaskUsage           `json:"usage"`
	Result      *Result             `json:"result"`
}

func (t Task) MarshalJSON() ([]byte, error) {
	if t.Inputs == nil {
		t.Inputs = map[string]InputRef{}
	}
	if t.After == nil {
		t.After = []string{}
	}
	if t.Labels == nil {
		t.Labels = map[string]string{}
	}
	if t.State == Queued || t.State == Running {
		t.EndedAt = nil
		t.Result = nil
	}
	type wire Task
	return json.Marshal(wire(t))
}

type TaskUsage struct {
	QueuedS      int64    `json:"queued_s"`
	RunS         int64    `json:"run_s"`
	Cost         float64  `json:"cost"`
	CPUS         *float64 `json:"cpu_s,omitempty"`
	PeakMemoryMB *int64   `json:"peak_memory_mb,omitempty"`
}

type Result struct {
	Verdict Verdict           `json:"verdict"`
	Summary json.RawMessage   `json:"summary"`
	Outputs map[string]string `json:"outputs"`
	Error   *TaskError        `json:"error"`
	Receipt json.RawMessage   `json:"receipt,omitempty"`
}

func (r Result) MarshalJSON() ([]byte, error) {
	if r.Outputs == nil {
		r.Outputs = map[string]string{}
	}
	type wire Result
	return json.Marshal(wire(r))
}

type ListTasksRequest struct {
	State          State
	Kind           string
	Mode           Mode
	Labels         map[string]string
	Parent, Before string
	Limit          int
}

type ListTasksResponse struct {
	Items     []Task `json:"items"`
	Truncated bool   `json:"truncated"`
}

type GetTaskRequest struct {
	ID    string
	WaitS int64
	Until string
}

type CancelTaskRequest struct {
	ID        string
	IfVersion *int64
}

type DeleteTaskRequest = CancelTaskRequest

type PurgeRequest struct {
	Cancel     bool               `json:"cancel"`
	Delete     []string           `json:"delete"`
	Labels     *map[string]string `json:"labels,omitempty"`
	Extensions Extensions         `json:"-"`
}

type PurgeResponse struct {
	CanceledTasks int64 `json:"canceled_tasks"`
	DeletedTasks  int64 `json:"deleted_tasks"`
	DeletedBytes  int64 `json:"deleted_bytes"`
}
