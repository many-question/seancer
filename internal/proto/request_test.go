package proto

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const spec = `"kind":"echo","resources":{"cpu":1,"memory_mb":128,"max_runtime_s":60}`

func fields(t *testing.T, v any) map[string]json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err = json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTaskAndQuote(t *testing.T) {
	raw := `{` + spec + `,"inputs":{"a":"a.bin","b":{"file":"b.zip","entry":"c"},"d":{"file":"d.tar"}},"params":{"anything":[1]},"x-test":{"v":true}}`
	var req TaskRequest
	if err := DecodeRequest([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	if string(req.Extensions["x-test"]) != `{"v":true}` || req.Inputs["a"].File != "a.bin" || *req.Inputs["b"].Entry != "c" {
		t.Fatal(req)
	}
	m := fields(t, req)
	if string(m["inputs"]) != `{"a":"a.bin","b":{"file":"b.zip","entry":"c"},"d":{"file":"d.tar"}}` || string(m["x-test"]) != `{"v":true}` {
		t.Fatal(m)
	}
	var q QuoteRequest
	if err := DecodeRequest([]byte(`{`+spec+`,"count":2,"x-rate":1}`), &q); err != nil {
		t.Fatal(err)
	}
	m = fields(t, q)
	if string(m["count"]) != "2" || string(m["kind"]) != `"echo"` || string(m["x-rate"]) != "1" {
		t.Fatal(m)
	}
	if fields(t, Quote{})["start_now"] == nil || fields(t, QuoteSnapshot{})["start_now"] != nil {
		t.Fatal("quote fields")
	}
	var info Info
	if err := DecodeResponse([]byte(`{"future":true,"limits":{"max_batch_submit":100,"x":1}}`), &info); err != nil || info.Limits.MaxBatchSubmit != 100 {
		t.Fatal(info, err)
	}
}

func TestRequestRejections(t *testing.T) {
	for _, extra := range []string{`"foo":1`, `"Kind":"x"`, `"kind":"x"`, `"params":{"a":0,"\u0061":1}`, `"mode":"call","after":[]`, `"mode":"service","after":null`, `"inputs":{"a":null}`, `"params":1.00000000000000001`, `"x-test":"` + strings.Repeat("a", MaxRequestBytes) + `"`} {
		if err := DecodeRequest([]byte(`{`+spec+`,`+extra+`}`), new(TaskRequest)); err == nil {
			t.Errorf("accepted %.60s", extra)
		}
	}
}

func TestBatch(t *testing.T) {
	for _, extra := range []string{`"x-tag":[]`, `"request_id":null`, `"mode":"call"`, `"foo":false`, `"after":12`} {
		var batch BatchTaskRequest
		raw := `{"request_id":"r","tasks":{"a":{` + spec + `,` + extra + `}}}`
		err := DecodeRequest([]byte(raw), &batch)
		if strings.HasPrefix(extra, `"x-`) {
			if err != nil || string(batch.Tasks["a"].Extensions["x-tag"]) != "[]" {
				t.Fatal(batch, err)
			}
		} else {
			var child *BatchChildError
			if !errors.As(err, &child) || child.Task != "a" {
				t.Error(raw, err)
			}
		}
	}
}

func TestPurge(t *testing.T) {
	var p PurgeRequest
	for _, s := range []string{`{}`, `{"delete":[]}`, `{"cancel":false}`, `{"cancel":null,"delete":[]}`, `{"cancel":true,"delete":null}`, `{"cancel":false,"delete":["data"],"labels":{}}`, `{"cancel":true,"delete":["bad"]}`} {
		if err := DecodeRequest([]byte(s), &p); err == nil {
			t.Error(s)
		}
	}
	for s, want := range map[string]string{`{"cancel":false,"delete":["data"],"labels":null}`: "", `{"cancel":false,"delete":["data"]}`: "", `{"cancel":true,"delete":[],"labels":{}}`: "{}"} {
		if err := DecodeRequest([]byte(s), &p); err != nil || string(fields(t, p)["labels"]) != want {
			t.Error(p, err)
		}
	}
}

func TestEventSize(t *testing.T) {
	for _, size := range []int{MaxEventDataBytes, MaxEventDataBytes + 1} {
		raw := `{"type":"x.test","data":"` + strings.Repeat("a", size-2) + `"}`
		if err := DecodeRequest([]byte(raw), new(PublishEventRequest)); (err == nil) != (size == MaxEventDataBytes) {
			t.Error(size, err)
		}
	}
}

func TestTaskWireShape(t *testing.T) {
	for _, s := range []State{Queued, Running} {
		m := fields(t, Task{Version: 1, State: s, Result: &Result{}})
		for k, want := range map[string]string{"version": "1", "kind_version": "null", "started_at": "null", "ended_at": "null", "result": "null", "inputs": "{}", "params": "null", "labels": "{}", "after": "[]", "log": "null", "parent": "null", "message": "null"} {
			if string(m[k]) != want {
				t.Errorf("%s: %s", k, m[k])
			}
		}
	}
	m := fields(t, Result{Verdict: None})
	if string(m["outputs"]) != "{}" || string(m["error"]) != "null" {
		t.Fatal(m)
	}
}

func TestErrors(t *testing.T) {
	for c, want := range map[ErrorCode]int{BadRequest: 400, Unauthorized: 401, NotFound: 404, Conflict: 409, QuoteInvalid: 409, Unsupported: 422, Busy: 503, StorageFull: 507, Internal: 500} {
		if c.HTTPStatus() != want {
			t.Error(c)
		}
	}
	for _, reason := range []ConflictReason{IdempotencyDeleted, IdempotencyPayloadMismatch, VersionMismatch, NotTerminal, UpstreamTerminal} {
		r := ErrorResponse{Error: RequestError{Code: Conflict, Reason: reason}}
		if reason == VersionMismatch {
			r.Task = &Task{Version: 2}
		}
		if (fields(t, r)["task"] != nil) != (reason == VersionMismatch) || fields(t, r.Error)["task"] != nil {
			t.Error(reason)
		}
	}
	if string(fields(t, RequestError{Task: "pex"})["task"]) != `"pex"` {
		t.Error("missing batch task")
	}
	for _, code := range []TaskErrorCode{InvalidInput, RunFailed, LimitExceeded, UpstreamFailed, SystemError} {
		if string(fields(t, TaskError{Code: code})["retryable"]) != "false" {
			t.Error(code)
		}
	}
}

func TestExactNestedFields(t *testing.T) {
	for _, raw := range []string{
		strings.Replace(spec, `"cpu":1`, `"cpu":1,"CPU":2`, 1),
		strings.Replace(spec, `"cpu":1`, `"CPU":2,"cpu":1`, 1),
		strings.Replace(spec, `"memory_mb"`, `"Memory_MB"`, 1),
		strings.Replace(spec, `"cpu"`, `"extra":2,"cpu"`, 1),
		spec + `,"inputs":{"key":{"File":"a"}}`,
		spec + `,"inputs":{"key":{"file":"a","Entry":"b"}}`,
		spec + `,"inputs":{"key":{"file":"a","extra":0}}`,
	} {
		for _, dst := range []any{&TaskRequest{}, &QuoteRequest{}} {
			if DecodeRequest([]byte("{"+raw+"}"), dst) == nil {
				t.Fatal(raw)
			}
		}
		if DecodeRequest([]byte(`{"tasks":{"child":{`+raw+`}}}`), &BatchTaskRequest{}) == nil {
			t.Fatal(raw)
		}
	}
	const extra = `"labels":{"CPU":"v"},"params":{"CPU":1},"x-opt":true`
	a := []byte("{" + spec + "," + extra + "}")
	b := []byte("{ " + extra + `, "resources": {"memory_mb":128,"max_runtime_s":60,"cpu":1},"kind":"echo"}`)
	var x, y TaskRequest
	if err := DecodeRequest(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := DecodeRequest(b, &y); err != nil {
		t.Fatal(err)
	}
	hx, err := PayloadSHA256(a)
	if err != nil {
		t.Fatal(err)
	}
	hy, err := PayloadSHA256(b)
	if err != nil {
		t.Fatal(err)
	}
	if hx != hy || !reflect.DeepEqual(x, y) || x.Labels["CPU"] != "v" || string(x.Params) != `{"CPU":1}` || x.Extensions["x-opt"] == nil {
		t.Fatal(x, y)
	}
}
