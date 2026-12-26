package conformance

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/many-question/seancer/internal/proto"
)

// Exercise the entire public surface through HTTP with two independent keys.
func TestT01(t *testing.T) {
	url, a, b := sizedFixture(t, 4096, 8192)
	alice := &harness{t: t, url: url, key: a}
	bob := &harness{t: t, url: url, key: b}
	for _, path := range []string{"info", "kinds", "kinds/echo", "usage", "files", "tasks"} {
		alice.check("GET", path, 200, nil)
	}
	data := strings.Repeat("abcdefghijk", 37)
	for _, tc := range []struct {
		size, status int
		code         proto.ErrorCode
	}{{8193, 422, proto.Unsupported}, {4097, 507, proto.StorageFull}, {len(data), 201, ""}} {
		payload := data
		if tc.status != 201 {
			payload = strings.Repeat("z", tc.size)
		}
		status, raw, err := request(url, a, "PUT", "files/a", payload, "")
		must(t, err)
		if status != tc.status {
			t.Fatal(status, string(raw))
		}
		if tc.code != "" {
			var e proto.ErrorResponse
			must(t, json.Unmarshal(raw, &e))
			if e.Error.Code != tc.code {
				t.Fatal(e)
			}
		}
	}
	status, raw, err := request(url, a, "GET", "files/a", "", "bytes=-128")
	must(t, err)
	if status != 206 || string(raw) != data[len(data)-128:] {
		t.Fatal(status, string(raw))
	}
	alice.check("GET", "files/a", 200, nil)
	for _, extra := range []string{`"foo":1`, `"kind":"echo"`, `"mode":"service","after":[]`, `"inputs":{"a":{"path":"a"}}`, `"inputs":{"a":{"file":"a","path":"a"}}`} {
		alice.post("tasks", body(extra), 400)
	}
	var q proto.Quote
	must(t, json.Unmarshal(alice.post("quotes", body(`"count":2`), 201), &q))
	task := alice.task(fmt.Sprintf(`"x-foo":true,"quote":%q,"params":{"sleep_s":5}`, q.ID))
	path := "tasks/" + task.ID
	alice.check("GET", path, 200, nil)
	for _, p := range []string{"files/a", path, "files/" + task.Dir + "args.json"} {
		bob.check("GET", p, 404, nil)
		bob.check("DELETE", p, 404, nil)
	}
	bob.check("POST", path+"/cancel", 404, nil)
	var e proto.ErrorResponse
	must(t, json.Unmarshal(bob.post("tasks", body(fmt.Sprintf(`"quote":%q`, q.ID)), 409), &e))
	if e.Error.Code != proto.QuoteInvalid {
		t.Fatal(e)
	}
	for _, extra := range []string{`"after":[%q]`, `"parent":%q`} {
		bob.post("tasks", body(fmt.Sprintf(extra, task.ID)), 400)
	}
	alice.check("POST", path+"/cancel", 200, nil)
	alice.check("DELETE", path, 200, nil)
	alice.check("DELETE", "files/a", 200, nil)
	alice.post("events", `{"type":"x.test","data":{}}`, 201)
	alice.check("GET", "events?after=0", 200, nil)
	tasks := alice.batch(`{"request_id":"overview","tasks":{"one":` + body("") + `}}`)
	if alice.wait(tasks["one"].ID).State != proto.Succeeded {
		t.Fatal(tasks)
	}
	alice.purge(`{"cancel":false,"delete":["tasks"]}`)
}
