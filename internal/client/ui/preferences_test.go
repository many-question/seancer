package ui

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestPreferences(t *testing.T) {
	s := setup(t)
	path := filepath.Join(s.Config.Client.StateDir, "ui-prefs.json")
	h := s.handler("http://local", "session")
	call := func(method, key, origin, body string, status int) object {
		t.Helper()
		req := httptest.NewRequest(method, "/api/preferences", strings.NewReader(body))
		req.Header.Set("X-Seancer-Key", key)
		req.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var result object
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		return result
	}
	if call("GET", "bad", "http://local", "", 401)["error_code"] != "unauthorized_ui" {
		t.Fatal("wrong UI error code")
	}
	call("PUT", "session", "http://other", "{}", 403)
	get := func() object { return call("GET", "session", "http://local", "", 200) }
	defaults := object{"lang": "auto", "live": true, "poll": "10", "scope": "关注", "tail": "200", "theme": "跟随系统"}
	if !reflect.DeepEqual(get(), defaults) {
		t.Fatal(get())
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(get(), defaults) {
		t.Fatal("corrupt preferences")
	}
	if err := os.Link(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	const body = `{"live":false,"poll":"0","scope":"全部","tail":"500","theme":"深色"}`
	saved := call("PUT", "session", "http://local", body, 200)
	after, err := os.Stat(path)
	if err != nil || runtime.GOOS != "windows" && after.Mode().Perm() != 0600 {
		t.Fatal("expected private atomic replacement", err)
	}
	if old, err := os.ReadFile(path + ".old"); err != nil || string(old) != "{" {
		t.Fatal("preferences overwritten in place", err)
	}
	h = s.handler("http://other-port", "new")
	got := call("GET", "new", "http://other-port", "", 200)
	if saved["lang"] != "auto" || !reflect.DeepEqual(saved, got) || got["theme"] != "深色" || got["live"] != false {
		t.Fatal(got)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if legacy := call("GET", "new", "http://other-port", "", 200); !reflect.DeepEqual(legacy, saved) {
		t.Fatal(legacy)
	}
	for _, lang := range []string{"zh", "en"} {
		raw := strings.Replace(body, "{", `{"lang":"`+lang+`",`, 1)
		saved = call("PUT", "new", "http://other-port", raw, 200)
		if saved["lang"] != lang || !reflect.DeepEqual(saved, call("GET", "new", "http://other-port", "", 200)) {
			t.Fatal(saved)
		}
	}
	for _, bad := range []string{
		"null",
		strings.Replace(body, "{", `{"lang":"fr",`, 1),
		strings.Replace(body, "{", `{"lang":null,`, 1),
		strings.Replace(body, "{", `{"unknown":true,`, 1),
		strings.Replace(body, "false", "null", 1),
		strings.Replace(body, `"0"`, `"9"`, 1),
		strings.Replace(body, "全部", "bad", 1),
		strings.Replace(body, "500", "999", 1),
		strings.Replace(body, "深色", "bad", 1),
	} {
		call("PUT", "new", "http://other-port", bad, 400)
	}
	if !reflect.DeepEqual(saved, call("GET", "new", "http://other-port", "", 200)) {
		t.Fatal("invalid update changed preferences")
	}
	if tmp, _ := filepath.Glob(filepath.Join(s.Config.Client.StateDir, ".ui-prefs-*")); len(tmp) > 0 {
		t.Fatal(tmp)
	}
}
