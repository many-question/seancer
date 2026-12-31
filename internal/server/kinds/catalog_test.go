package kinds

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Use the test binary so the catalog runner is also exercised on Windows.
func TestCatalogCommand(t *testing.T) {
	if os.Getenv("CATALOG_TEST") != "helper" {
		return
	}
	if os.Getenv("PRIVATE_TEST") != "" || os.Getenv("PATH") == "" {
		os.Exit(2)
	}
	f, err := os.OpenFile("calls", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(3)
	}
	f.WriteString("x")
	f.Close()
	b, err := os.ReadFile(os.Getenv("CATALOG_SOURCE"))
	if err != nil {
		os.Exit(4)
	}
	switch string(b) {
	case "slow":
		time.Sleep(10 * time.Second)
	case "fail":
		os.Exit(5)
	case "oversize":
		b = append(bytes.Repeat([]byte(" "), catalogLimit), '{', '}')
	}
	os.Stdout.Write(b)
	os.Exit(0)
}

func TestCatalogCache(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PRIVATE_TEST", "not inherited")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{"kind": "demo", "title": "Demo", "description": "Test", "modes": []string{"call"}, "exec": []string{"unused"},
		"env": map[string]string{"CATALOG_TEST": "helper", "CATALOG_SOURCE": "source"}, "catalog_watch_env": "CATALOG_SOURCE", "catalog_exec": []string{exe, "-test.run=^TestCatalogCommand$"}}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	reg, _ := New("basic", nil)
	if err = reg.Load([]string{dir}, false, ""); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "source")
	check := func(expected string, n int) {
		t.Helper()
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				k, _ := reg.Get("demo")
				if string(k.Catalog) != expected {
					t.Errorf("get %q", k.Catalog)
				}
				for _, v := range reg.List().Items {
					if v.Kind == "demo" && string(v.Catalog) != expected {
						t.Errorf("list %q", v.Catalog)
					}
				}
			})
		}
		wg.Wait()
		b, _ := os.ReadFile(filepath.Join(dir, "calls"))
		if len(b) != n {
			t.Fatalf("calls=%d want %d", len(b), n)
		}
	}
	check("", 0)
	for i, tc := range []struct{ input, want string }{
		{`{"z":2,"a":1}`, `{"a":1,"z":2}`}, {`{"z":2,"a":3}`, `{"a":3,"z":2}`},
		{"fail", ""}, {"[]", ""}, {`{"x":1,"x":1}`, ""}, {"oversize", ""}, {"slow", ""}, {"{}", "{}"},
	} {
		if err = os.WriteFile(file, []byte(tc.input), 0600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1700000000+int64(i), 0)
		if err = os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		check(tc.want, i+1)
		if tc.input == "slow" && time.Since(start) > 5*time.Second {
			t.Fatal("timeout not enforced")
		}
	}
	if err = os.Remove(file); err != nil {
		t.Fatal(err)
	}
	check("", 8)
	k, _ := reg.Get("echo")
	if k.Catalog != nil {
		t.Fatal(k)
	}
}

func TestCatalogManifest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.json")
	for _, extra := range []string{`"catalog_exec":[]`, `"catalog_exec":[" "]`, `"catalog_exec":["x","a\u0000"]`, `"catalog_watch_env":"SOURCE"`, `"catalog_exec":["x"],"catalog_watch_env":"bad=name"`, `"catalog":{}`} {
		raw := fmt.Sprintf(`{"kind":"demo","exec":["x"],%s}`, extra)
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readManifest(path); err == nil {
			t.Fatalf("accepted %s", extra)
		}
	}
}

func TestListParallelCatalogs(t *testing.T) {
	reg, _ := New("basic", nil)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		m := echo()
		m.Kind.Kind = name
		m.AdapterDir = t.TempDir()
		m.CatalogExec = []string{exe, "-test.run=^TestCatalogCommand$"}
		m.Env = map[string]string{"CATALOG_SOURCE": "source", "CATALOG_TEST": "helper"}
		if err := os.WriteFile(filepath.Join(m.AdapterDir, "source"), []byte("slow"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := reg.Register(m); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	items := reg.List().Items
	if len(items) != 3 || time.Since(start) >= 3500*time.Millisecond {
		t.Fatalf("cold list took %v", time.Since(start))
	}
	for _, k := range items[1:] {
		if _, err := os.Stat(filepath.Join(reg.entries[k.Kind].AdapterDir, "calls")); err != nil {
			t.Fatal(err)
		}
	}
}
