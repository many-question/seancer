package pack

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/client/state"
	"github.com/many-question/seancer/internal/proto"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestRefs(t *testing.T) {
	for _, h := range []string{"hz/tsk_1", "hz:tsk_1"} {
		s, id, err := Handle(h)
		if err != nil || s != "hz" || id != "tsk_1" {
			t.Fatal(s, id, err)
		}
	}
	for in, want := range map[string]Ref{
		"hz:data/foo": {Server: "hz", Path: "foo"}, "hz:foo": {Server: "hz", Path: "foo"},
		"hz:sim/tsk_1/a/b": {Server: "hz", TaskID: "tsk_1", Path: "sim/tsk_1/a/b"},
		"@sim/a":           {Name: "sim", Path: "a"}, "foo": {Path: "foo"}, "C:\\x": {Path: "C:\\x"},
	} {
		got, err := Parse(in)
		if err != nil || got != want {
			t.Fatal(in, got, err)
		}
	}
	for _, in := range []string{"hz:../a", "hz:data/a/b", "hz:sim/id/file", "@sim/../x", "@sim"} {
		if _, err := Parse(in); err == nil {
			t.Fatal(in)
		}
	}
	k, v, err := SplitKind("sim@2")
	if err != nil || k != "sim" || *v != "2" {
		t.Fatal(k, v, err)
	}
	if _, _, err = SplitKind("sim@"); err == nil {
		t.Fatal("empty version")
	}
}

func TestArchive(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"a/entry": "input", "a/x.tmp": "ignore", "z1": "ignore", "out/log": "ignore", "b": "b", ".seancerignore": "# hi\r\n\nout/\n*.tmp\nz?\n"} {
		p := filepath.Join(dir, name)
		must(t, os.MkdirAll(filepath.Dir(p), 0700))
		must(t, os.WriteFile(p, []byte(body), 0600))
	}
	f, err := Local(t.Context(), nil, dir)
	must(t, err)
	defer f.Close()
	in, err := os.Open(f.local)
	must(t, err)
	defer in.Close()
	tr := tar.NewReader(in)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		names = append(names, h.Name)
		if h.Uid != 0 || h.Gid != 0 || h.ModTime.Unix() != 0 {
			t.Fatal(h)
		}
	}
	if !slices.Equal(names, []string{"a/", "a/entry", "b"}) {
		t.Fatal(names)
	}
	must(t, os.Chtimes(filepath.Join(dir, "b"), time.Now(), time.Now().Add(time.Hour)))
	g, err := Local(t.Context(), nil, dir)
	must(t, err)
	defer g.Close()
	if f.SHA256 != g.SHA256 {
		t.Fatal(f, g)
	}
}

func TestUpload(t *testing.T) {
	ctx := t.Context()
	db, err := state.Open(ctx, t.TempDir())
	must(t, err)
	defer db.Close()
	name := filepath.Join(t.TempDir(), "foo.txt")
	must(t, os.WriteFile(name, []byte("test"), 0600))
	f, err := Local(ctx, db, name)
	must(t, err)
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("test")))
	if f.SHA256 != sum {
		t.Fatal(f)
	}
	files := []proto.File{{Path: "foo-" + sum[:8] + ".txt", SHA256: sum[:8] + strings.Repeat("0", 56)}}
	puts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			puts++
			raw, _ := io.ReadAll(r.Body)
			file := proto.File{Path: strings.TrimPrefix(r.URL.Path, "/v1/files/"), SHA256: fmt.Sprintf("%x", sha256.Sum256(raw)), SizeBytes: int64(len(raw))}
			files = append(files, file)
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(file)
			return
		}
		json.NewEncoder(w).Encode(proto.ListFilesResponse{Items: files})
	}))
	defer srv.Close()
	c := api.New(srv.URL, "", nil)
	info := proto.Info{User: "user", InstanceID: "instance"}
	for i := 0; i < 2; i++ {
		p, err := Plan(ctx, c)
		must(t, err)
		n, err := p.Add(f)
		must(t, err)
		if n != "foo-"+sum[:16]+".txt" || p.Items[0].Skip != (i == 1) || puts != i {
			t.Fatal(p, puts)
		}
		must(t, p.Upload(ctx, c, db, info))
		if i == 1 {
			other, err := state.Open(ctx, t.TempDir())
			must(t, err)
			defer other.Close()
			must(t, p.Upload(ctx, c, other, info))
			rows, err := other.Uploads(ctx, info.InstanceID, info.User)
			must(t, err)
			if len(rows) != 0 {
				t.Fatal("deduplication claimed another client's upload")
			}
		}
	}
	rows, err := db.Uploads(ctx, "instance", "user")
	must(t, err)
	if len(rows) != 1 || rows[0].SHA256 != sum || puts != 1 {
		t.Fatal(rows, puts)
	}
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "more") }))
	defer src.Close()
	b := Transfer{Allowed: true, Remaining: 4}
	remote := proto.File{Path: "a", SizeBytes: 4, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("more")))}
	source := api.New(src.URL, "", nil)
	if _, err = b.Copy(ctx, source, remote, false); err == nil {
		t.Fatal("future copied")
	}
	copy, err := b.Copy(ctx, source, remote, true)
	must(t, err)
	if _, err = b.Copy(ctx, source, remote, true); err == nil {
		t.Fatal("exceeded budget")
	}
	p, err := Plan(ctx, c)
	must(t, err)
	_, err = p.Add(copy)
	must(t, err)
	must(t, p.Upload(ctx, c, db, info))
	if puts != 2 || files[2].SHA256 != remote.SHA256 {
		t.Fatal(files)
	}
}

func TestFileRewrittenAndArchiveSuffix(t *testing.T) {
	ctx := t.Context()
	db, err := state.Open(ctx, t.TempDir())
	must(t, err)
	defer db.Close()
	name := filepath.Join(t.TempDir(), "input.tar.gz")
	stamp := time.Unix(1700000000, 0)
	for _, body := range []string{"one", "two"} {
		must(t, os.WriteFile(name, []byte(body), 0600))
		must(t, os.Chtimes(name, stamp, stamp))
		f, err := Local(ctx, db, name)
		must(t, err)
		if f.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) {
			t.Fatal(f)
		}
		for _, ext := range []string{".tar.gz", ".tar.xz", ".tar.bz2", ".tar.zst"} {
			f.Name = "input" + ext
			p := UploadPlan{}
			got, err := p.Add(f)
			must(t, err)
			if got != "input-"+f.SHA256[:8]+ext {
				t.Fatal(got)
			}
			p = UploadPlan{existing: []proto.File{{Path: got}}}
			got, err = p.Add(f)
			must(t, err)
			if got != "input-"+f.SHA256[:16]+ext {
				t.Fatal(got)
			}
		}
	}
}
