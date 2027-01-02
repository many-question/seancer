package scheduler

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

type captureStart struct {
	backend.Backend
	specs chan backend.Spec
}

func (c captureStart) Start(s backend.Spec) (backend.Run, error) {
	c.specs <- s
	return backend.Run{}, errors.New("test stops after input preparation")
}

func TestServiceDeadlineIncludesUnpack(t *testing.T) {
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	ctx, dir := t.Context(), t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "db"), 32<<20, 0)
	must(err)
	defer db.Close()
	files := storage.New(db, dir, 32<<20)
	must(files.Identity())
	uid, err := db.CreateUser(ctx, "test", nil, files.Prepare)
	must(err)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	const size = 4 << 20
	must(tw.WriteHeader(&tar.Header{Name: "input", Size: size, Mode: 0600}))
	_, err = tw.Write(make([]byte, size))
	must(err)
	must(tw.Close())
	_, _, err = files.Put(ctx, uid, "bundle.tar", &buf)
	must(err)
	reg, err := kinds.New("basic", nil)
	must(err)
	a := New(config.Defaults(), db, files, reg, nil)
	b := captureStart{specs: make(chan backend.Spec, 1)}
	a.Start(b)
	defer func() { a.Close(); must(a.Cache().EvictLRU(0)) }()
	job, err := a.Submit(ctx, uid, []byte(`{"kind":"echo","mode":"service","resources":{"cpu":1,"memory_mb":128,"max_runtime_s":30},"inputs":{"src":"bundle.tar"}}`))
	must(err)
	select {
	case spec := <-b.specs:
		if !spec.Deadline.Equal(job.StartedAt.Add(30 * time.Second)) {
			t.Fatal(job.StartedAt, spec.Deadline)
		}
		f, err := os.Stat(filepath.Join(spec.Inputs["src"], "input"))
		must(err)
		if f.Size() != size {
			t.Fatal("incomplete unpack")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing backend start")
	}
}
