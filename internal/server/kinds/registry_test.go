package kinds

import (
	"strings"
	"testing"
)

func TestManifest(t *testing.T) {
	r, err := New("basic", nil)
	if err != nil {
		t.Fatal(err)
	}
	m := echo()
	for _, k := range []string{"", "data", "../a", "Foo", "_x", strings.Repeat("x", 65), "a/b", "echo"} {
		m.Kind.Kind = k
		if r.Register(m) == nil {
			t.Fatal(k)
		}
	}
	m.Kind.Kind = "x.a-b_c"
	m.RequiresSandbox = true
	if r.Register(m) == nil {
		t.Fatal("basic accepted sandbox kind")
	}
	m.RequiresSandbox = false
	m.GrantTaskToken = true
	if r.Register(m) == nil {
		t.Fatal("basic accepted token kind")
	}
	r, err = New("cgroup_bwrap", nil)
	if err != nil || r.Register(m) == nil {
		t.Fatal("unverified sandbox")
	}
	r, err = New("cgroup_bwrap", func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Register(m); err != nil {
		t.Fatal(err)
	}
}
