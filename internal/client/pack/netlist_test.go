package pack

import (
	"archive/tar"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/many-question/seancer/internal/client/config"
)

func unpack(t *testing.T, f File) map[string]string {
	t.Helper()
	in, err := os.Open(f.local)
	must(t, err)
	defer in.Close()
	r := tar.NewReader(in)
	files := map[string]string{}
	last := ""
	for {
		h, e := r.Next()
		if e == io.EOF {
			return files
		}
		must(t, e)
		if h.Name <= last || h.ModTime.Unix() != 0 || h.Mode != 0644 {
			t.Fatal(h)
		}
		last = h.Name
		b, e := io.ReadAll(r)
		must(t, e)
		files[h.Name] = string(b)
	}
}

func TestNetlist(t *testing.T) {
	name := "../../../tests/fixtures/netlist/tb/main.SCS"
	f, e := Local(t.Context(), nil, name)
	must(t, e)
	defer f.Close()
	g, e := Local(t.Context(), nil, name)
	must(t, e)
	defer g.Close()
	files := unpack(t, f)
	if len(files) != 7 || f.Name != "main.tar" || f.Entry != "tb/main.SCS" || f.SHA256 != g.SHA256 {
		t.Fatal(f, files)
	}
	for k, body := range files {
		refs, err := scan(k, body)
		must(t, err)
		if len(refs) != map[string]int{"tb/main.SCS": 4, "models/first.sp": 3, "models/lib.spi": 1, "models/next.cir": 1, "models/block.cdl": 1}[k] {
			t.Fatal(k, refs)
		}
	}
}

func TestAbsolute(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "top.scs")
	policy := config.Pack{ExternalPaths: []string{"/pdk", `C:\kits`}}
	prepare := func(body string) (File, error) {
		must(t, os.WriteFile(name, []byte(body), 0600))
		return Prepare(t.Context(), nil, name, policy)
	}
	for _, s := range []string{"/pdk2/lib", "/pdk/../other", "C:/kits2/a", "$VAR", "$" + "{VAR}/a", "~/x", "missing", "\"top.scs\" + corner", "%KIT%/a", "{macro}"} {
		if f, e := prepare("include " + s); e == nil {
			f.Close()
			t.Fatal(s)
		}
	}
	kept := "include /pdk/foo\ninclude C:/KITS/lib\n"
	f, e := prepare(kept)
	must(t, e)
	if f.temporary || !slices.Equal(f.Kept, []string{"/pdk/foo", "C:/KITS/lib"}) {
		t.Fatal(f)
	}
	dep := filepath.Join(dir, "model file.sp")
	must(t, os.WriteFile(dep, []byte(".inc x.inc\n"), 0600))
	must(t, os.WriteFile(filepath.Join(dir, "x.inc"), []byte("model"), 0600))
	body := kept + "include \"" + dep + "\" section=ss // comment\n"
	if _, e := prepare(body); e == nil || !strings.Contains(e.Error(), "model file.sp") {
		t.Fatal(e)
	}
	policy.AbsolutePaths = "copy"
	f, e = prepare(body)
	must(t, e)
	defer f.Close()
	got := unpack(t, f)
	original, e := os.ReadFile(name)
	must(t, e)
	if string(original) != body || got["top.scs"] != strings.Replace(body, dep, "_abs/model file.sp", 1) || got["_abs/x.inc"] != "model" || len(f.Rewritten) != 1 || len(f.Kept) != 2 {
		t.Fatal(f, got)
	}
	must(t, os.WriteFile(filepath.Join(dir, ".seancerignore"), []byte("*.inc"), 0600))
	if _, e := prepare(body); e == nil || !strings.Contains(e.Error(), ".seancerignore") {
		t.Fatal(e)
	}
}

func TestMixedSections(t *testing.T) {
	body := "simulator lang = spice\r\n.include\r\n+ \"one.sp\" $ comment\n.inc two.inc $ $var\nsimulator lang=spectre\ninclude \\\n \"three.scs\" // comment\n.include ignored"
	refs, err := scan("top.scs", body)
	must(t, err)
	if len(refs) != 3 {
		t.Fatal(refs)
	}
	for i, want := range []string{"one.sp", "two.inc", "three.scs"} {
		if body[refs[i].start:refs[i].end] != want {
			t.Fatal(refs)
		}
	}
}

func TestAbsoluteOutsideProject(t *testing.T) {
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	must(t, os.MkdirAll(filepath.Join(project, "tb"), 0700))
	entry := filepath.Join(project, "tb", "top.scs")
	dep := filepath.Join(dir, "kit.sp")
	must(t, os.WriteFile(dep, []byte("* kit"), 0600))
	must(t, os.WriteFile(filepath.Join(project, "model.inc"), []byte("model"), 0600))
	must(t, os.WriteFile(entry, []byte("include ../model.inc\ninclude \""+dep+"\""), 0600))
	policy := config.Pack{AbsolutePaths: "copy"}
	f, err := Prepare(t.Context(), nil, entry, policy)
	must(t, err)
	defer f.Close()
	got := unpack(t, f)
	if f.Entry != "tb/top.scs" || got[f.Entry] != "include ../model.inc\ninclude \"../_abs/kit.sp\"" || got["_abs/kit.sp"] != "* kit" {
		t.Fatal(f, got)
	}
	must(t, os.WriteFile(filepath.Join(project, ".seancerignore"), []byte("model.inc"), 0600))
	if _, err = Prepare(t.Context(), nil, entry, policy); err == nil || !strings.Contains(err.Error(), ".seancerignore") {
		t.Fatal(err)
	}
}
