package storage

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type member struct {
	name, data string
	kind       byte
}

func pack(t *testing.T, ext string, items ...member) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "archive-*"+ext)
	must(t, err)
	t.Cleanup(func() { f.Close() })
	if ext == ".zip" {
		z := zip.NewWriter(f)
		for _, m := range items {
			h := zip.FileHeader{Name: m.name}
			if m.kind == tar.TypeSymlink {
				h.SetMode(os.ModeSymlink | 0777)
			}
			w, err := z.CreateHeader(&h)
			must(t, err)
			_, err = io.WriteString(w, m.data)
			must(t, err)
		}
		must(t, z.Close())
	} else {
		var w io.Writer = f
		if ext != ".tar" {
			g := gzip.NewWriter(f)
			defer func() { must(t, g.Close()) }()
			w = g
		}
		tw := tar.NewWriter(w)
		for _, m := range items {
			h := tar.Header{Name: m.name, Typeflag: m.kind}
			if m.kind == tar.TypeReg {
				h.Size = int64(len(m.data))
			} else {
				h.Linkname = m.data
			}
			must(t, tw.WriteHeader(&h))
			if m.kind == tar.TypeReg {
				_, err = io.WriteString(tw, m.data)
				must(t, err)
			}
		}
		must(t, tw.Close())
	}
	return f
}
func TestArchiveSafety(t *testing.T) {
	s := openTest(t, t.TempDir())
	must(t, s.Prepare("u"))
	c := s.NewCache(UnpackLimits{Bytes: 8, Files: 2, Single: 6})
	file := member{"a", "12345", tar.TypeReg}
	for _, ext := range []string{".tar", ".tgz", ".tar.gz", ".zip"} {
		cases := [][]member{
			{{"../x", "", tar.TypeReg}}, {{"/x", "", tar.TypeReg}}, {{"C:/x", "", tar.TypeReg}}, {{"x\\y", "", tar.TypeReg}},
			{{"a", "../b", tar.TypeSymlink}}, {{"a", "b", tar.TypeSymlink}, {"b", "/tmp/x", tar.TypeSymlink}},
			{{"a", "b", tar.TypeSymlink}, {"b", "a", tar.TypeSymlink}},
			{{strings.Repeat("a/", 64) + "b", "", tar.TypeReg}},
			{file, {"b", "1234", tar.TypeReg}}, {{"big", "1234567", tar.TypeReg}},
			{file, {"b", "", tar.TypeReg}, {"c", "", tar.TypeReg}},
		}
		if ext != ".zip" {
			cases = append(cases, []member{{"a", "../x", tar.TypeLink}}, []member{{"dev", "", tar.TypeChar}})
		}
		for _, items := range cases {
			f := pack(t, ext, items...)
			if _, _, err := c.Acquire("u", f.Name(), f, nil); !errors.Is(err, InvalidInput) {
				t.Fatalf("%s %v: %v", ext, items, err)
			}
		}
		f := pack(t, ext, file, member{"link", "a", tar.TypeSymlink})
		entry := "link"
		path, release, err := c.Acquire("u", f.Name(), f, &entry)
		must(t, err)
		b, err := os.ReadFile(filepath.Join(path, entry))
		must(t, err)
		if string(b) != file.data {
			t.Fatal(path)
		}
		release()
	}
	must(t, c.EvictLRU(0))
}
func TestCacheLeases(t *testing.T) {
	s := openTest(t, t.TempDir())
	must(t, s.Prepare("u"))
	must(t, s.Prepare("v"))
	c := s.NewCache(UnpackLimits{Bytes: 128, Files: 8, Single: 64})
	f := pack(t, ".tar", member{"d/a", "hello", tar.TypeReg}, member{"b", "d/a", tar.TypeLink})
	var wg sync.WaitGroup
	paths := make(chan string, 12)
	for range 12 {
		wg.Go(func() {
			p, release, err := c.Acquire("u", f.Name(), f, nil)
			if err != nil {
				t.Error(err)
				return
			}
			paths <- p
			release()
		})
	}
	wg.Wait()
	close(paths)
	p, release, err := c.Acquire("u", f.Name(), f, nil)
	must(t, err)
	for q := range paths {
		if p != q {
			t.Fatal(p, q)
		}
	}
	for _, bad := range []string{"missing", "../out", "/tmp"} {
		if _, _, err = c.Acquire("u", f.Name(), f, &bad); !errors.Is(err, InvalidInput) {
			t.Fatal(bad, err)
		}
	}
	other, drop, err := c.Acquire("v", f.Name(), f, nil)
	must(t, err)
	if p == other {
		t.Fatal("cross-user hit")
	}
	drop()
	must(t, c.EvictLRU(0))
	if _, err = os.Stat(other); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	fi, err := os.Stat(p + "/d/a")
	must(t, err)
	if fi.Mode().Perm() != 0444 {
		t.Fatal(fi)
	}
	release()
	must(t, c.EvictLRU(0))
	if _, err = os.Stat(p); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
