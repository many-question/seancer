package e2e

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/many-question/seancer/internal/proto"
)

const monitor = `import errno, json, os, sys, urllib.request, urllib.error
token = os.environ['SEANCER_TOKEN']
assert token.startswith('stk_') and len(token) == 68
assert not any(k.endswith('_LICENSE_FILE') for k in os.environ)
def request(path, body=None):
    req = urllib.request.Request(os.environ['SEANCER_URL'] + '/v1/' + path, data=body,
        headers={'Authorization': 'Bearer ' + token, 'Content-Type': 'application/json'})
    return json.load(urllib.request.urlopen(req, timeout=5))
home = os.environ['SEANCER_HOME']
try:
    open(home + '/data/forbidden', 'w')
except OSError as e:
    assert e.errno == errno.EROFS
else:
    raise AssertionError('writable home')
try:
    request('purge', b'{}')
except urllib.error.HTTPError as e:
    assert e.code == 401 and json.load(e)['error']['code'] == 'unauthorized'
else:
    raise AssertionError('purge accepted')
target = sys.argv[1]
task = request('tasks/' + target)
assert task['state'] == 'running'
assert 'echo started' in open(home + '/' + task['log']).read()
end = request('tasks/' + target + '/cancel?if_version=' + str(task['version']), b'')
assert end['state'] == 'canceled'
request('events', json.dumps({'type':'x.monitor.triggered','task':target,'data':{'monitor':os.environ['SEANCER_TASK_ID']}}).encode())
json.dump({'verdict':'pass','summary':{'canceled':target}}, open('result.json','w'))
`

func TestServiceMonitor(t *testing.T) {
	root := os.Getenv("SEANCER_TEST_CGROUP_ROOT")
	if root == "" {
		t.Skip("requires delegated cgroup v2")
	}
	t.Setenv("TEST_LICENSE_FILE", "must-be-stripped")
	d := start(t, binary(t, "seancerd"), 4)
	d.stop()
	dst, err := url.Parse(d.url)
	check(t, err)
	proxy := httputil.NewSingleHostReverseProxy(dst)
	var auth atomic.Value
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		proxy.ServeHTTP(w, r)
	}))
	defer internal.Close()
	conf, err := os.ReadFile(d.conf)
	check(t, err)
	config := strings.Replace(string(conf), "[server]", fmt.Sprintf("[server]\ninternal_url=%q", internal.URL), 1)
	config = strings.Replace(config, "[backend]", fmt.Sprintf("[backend]\nisolation='cgroup_bwrap'\ncgroup_root=%q", root), 1)
	check(t, os.WriteFile(d.conf, []byte(config+"\n[kinds]\nenable_builtin_py_run=true\n"), 0600))
	d.serve()
	dir := t.TempDir()
	c := client{t, binary(t, "seancer"), dir, filepath.Join(dir, "client.toml")}
	c.write(server("aa", d.url, d.key))
	s := c.mcp()
	defer s.close()
	events := func() []any { return s.call(0, "seancer_events", obj{"sub": "monitor", "wait_s": 0})["events"].([]any) }
	events()
	target := c.run(4, "run", "echo", "--set", "sleep_s=40", "--wait", "0")["handle"].(string)
	id := strings.TrimPrefix(target, "aa/")
	eventually(t, func() bool {
		task, err := d.GetTask(t.Context(), proto.GetTaskRequest{ID: id})
		return err == nil && task.State == proto.Running && task.Log != nil
	})
	task := obj{"kind": "py.run", "mode": "service", "params": obj{"code": monitor, "args": []string{id}}}
	handle := s.call(4, "seancer_run", obj{"task": task, "wait_s": 0})["handle"].(string)
	end, err := d.GetTask(t.Context(), proto.GetTaskRequest{ID: strings.TrimPrefix(handle, "aa/"), WaitS: 15})
	check(t, err)
	if end.State != proto.Succeeded || end.Result.Verdict != proto.Pass {
		logs, _ := filepath.Glob(filepath.Join(filepath.Dir(d.conf), "users/*/home/py.run/*/py.run.log"))
		for _, p := range logs {
			b, _ := os.ReadFile(p)
			t.Log(string(b))
		}
		t.Fatalf("monitor %s %+v", end.State, end.Result)
	}
	checkRevoked := func() {
		t.Helper()
		req, err := http.NewRequest("GET", d.url+"/v1/info", nil)
		check(t, err)
		req.Header.Set("Authorization", auth.Load().(string))
		res, err := http.DefaultClient.Do(req)
		check(t, err)
		res.Body.Close()
		if res.StatusCode != 401 {
			t.Fatal("token still valid", res.StatusCode)
		}
	}
	checkRevoked()
	for _, state := range []proto.State{proto.Failed, proto.Canceled} {
		code := `import os,time,urllib.request
urllib.request.urlopen(urllib.request.Request(os.environ["SEANCER_URL"]+"/v1/info",headers={"Authorization":"Bearer "+os.environ["SEANCER_TOKEN"]}))
`
		if state == proto.Failed {
			code += "raise RuntimeError()"
		} else {
			code += "time.sleep(30)"
		}
		auth.Store("")
		task["params"] = obj{"code": code}
		h := s.call(4, "seancer_run", obj{"task": task, "wait_s": 0})["handle"].(string)
		tid := strings.TrimPrefix(h, "aa/")
		eventually(t, func() bool { return auth.Load().(string) != "" })
		if state == proto.Canceled {
			_, err = d.CancelTask(t.Context(), proto.CancelTaskRequest{ID: tid})
			check(t, err)
		}
		got, err := d.GetTask(t.Context(), proto.GetTaskRequest{ID: tid, WaitS: 10})
		check(t, err)
		if got.State != state {
			t.Fatal(got.State)
		}
		checkRevoked()
	}
	if c.run(0, "status", target)["state"] != "canceled" {
		t.Fatal("target not canceled")
	}
	for _, v := range events() {
		ev := v.(obj)
		if ev["type"] == "x.monitor.triggered" && ev["data"].(obj)["monitor"] == end.ID {
			return
		}
	}
	t.Fatal("missing monitor event")
}
