package conformance

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/api"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func fixture(t *testing.T) (string, string, string) {
	return sizedFixture(t, 10, 12)
}
func sizedFixture(t *testing.T, quota, upload int64) (string, string, string) {
	ctx := t.Context()
	root := t.TempDir()
	c := config.Defaults()
	c.Limits.Storage = quota
	c.Limits.Upload = upload
	db, err := store.Open(ctx, filepath.Join(root, "db"), quota, 1)
	must(t, err)
	t.Cleanup(func() { db.Close() })
	f := storage.New(db, root, upload)
	must(t, f.Identity())
	must(t, f.Recover(ctx))
	must(t, db.Start(ctx, 0))
	key := func(name string) string {
		_, err := db.CreateUser(ctx, name, nil, f.Prepare)
		must(t, err)
		k, err := db.CreateKey(ctx, name, "")
		must(t, err)
		return k
	}
	reg, err := kinds.New("basic", nil)
	must(t, err)
	handler := api.New(c, db, f, reg)
	t.Cleanup(handler.Close)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.URL, key("alice"), key("bob")
}

func request(base, key, method, path, body, rng string) (int, []byte, error) {
	r, err := http.NewRequest(method, base+"/v1/"+path, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if rng != "" {
		r.Header.Set("Range", rng)
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	return res.StatusCode, data, err
}

func TestFileContract(t *testing.T) {
	base, a, b := fixture(t)
	check := func(key, method, path, body, rng string, want int) []byte {
		t.Helper()
		status, data, err := request(base, key, method, path, body, rng)
		must(t, err)
		if status != want {
			t.Fatalf("%s %s got %d want %d: %s", method, path, status, want, data)
		}
		if want >= 400 {
			var e proto.ErrorResponse
			must(t, json.Unmarshal(data, &e))
			if e.Error.Message == "" || want != 416 && e.Error.Code.HTTPStatus() != want {
				t.Fatal(string(data))
			}
		}
		return data
	}
	check("", "GET", "info", "", "", 401)
	check("wrong", "GET", "info", "", "", 401)
	var info proto.Info
	must(t, json.Unmarshal(check(a, "GET", "info", "", "", 200), &info))
	if info.InstanceID == "" || info.User != "alice" || info.Protocol != "1.0" || info.Limits.MaxBatchSubmit < 1 || info.Features == nil || info.Resources == nil {
		t.Fatal(info)
	}
	var list proto.KindsResponse
	must(t, json.Unmarshal(check(a, "GET", "kinds", "", "", 200), &list))
	if len(list.Items) != 1 || list.Items[0].Kind != "echo" {
		t.Fatal(list)
	}
	var k proto.Kind
	must(t, json.Unmarshal(check(a, "GET", "kinds/echo", "", "", 200), &k))
	if len(k.Examples) == 0 || len(k.Modes) != 3 || k.Version == nil || *k.Version != "1" {
		t.Fatal(k)
	}
	check(a, "GET", "kinds/absent", "", "", 404)
	check(a, "GET", "usage?since=no", "", "", 400)
	check(a, "GET", "usage?since=2026-01-01T00:00:00Z", "", "", 200)
	for _, p := range []string{"", "../x", "%2e%2e", "x/y", "a%2Fb", "%5c", "%00", "%01", "/abs", "a//b", strings.Repeat("a", 256)} {
		check(a, "PUT", "files/"+p, "x", "", 400)
	}
	check(a, "PUT", "files/a", "0123456789123", "", 422)
	check(a, "PUT", "files/a", "01234567891", "", 507)
	check(a, "PUT", "files/z", "old", "", 201)
	var file proto.File
	must(t, json.Unmarshal(check(a, "PUT", "files/z", "abcdef", "", 200), &file))
	if file.Path != "z" || file.SizeBytes != 6 || file.ModifiedAt.IsZero() || file.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("abcdef"))) {
		t.Fatal(file)
	}
	for _, method := range []string{"GET", "DELETE"} {
		check(b, method, "files/z", "", "", 404)
	}
	if string(check(a, "GET", "files/z", "", "bytes=-3", 206)) != "def" {
		t.Fatal("suffix range")
	}
	check(a, "GET", "files/z", "", "bytes=99-", 416)
	check(a, "GET", "files/z", "", "bytes=bad", 416)
	check(a, "PUT", "files/a", "1234", "", 201)
	check(a, "PUT", "files/a", "12345", "", 507)
	if string(check(a, "GET", "files/a", "", "", 200)) != "1234" {
		t.Fatal("failed overwrite changed file")
	}
	var usage proto.Usage
	must(t, json.Unmarshal(check(a, "GET", "usage", "", "", 200), &usage))
	if usage.Storage.UsedBytes != 10 || usage.Storage.DataBytes != 10 || usage.Storage.TasksBytes != 0 {
		t.Fatal(usage)
	}
	var files proto.ListFilesResponse
	must(t, json.Unmarshal(check(a, "GET", "files", "", "", 200), &files))
	if len(files.Items) != 2 || files.Items[0].Path != "a" || files.Items[1].SHA256 != file.SHA256 {
		t.Fatal(files)
	}
	check(a, "DELETE", "files/z", "", "", 200)
	check(a, "GET", "files/z", "", "", 404)
	check(a, "DELETE", "files/z", "", "", 404)
}

func TestConcurrentQuota(t *testing.T) {
	base, key, _ := fixture(t)
	var wg sync.WaitGroup
	results := make(chan int, 12)
	for i := range 12 {
		wg.Go(func() {
			status, _, err := request(base, key, "PUT", fmt.Sprintf("files/f%d", i), "abc", "")
			if err != nil {
				t.Error(err)
			}
			results <- status
		})
	}
	wg.Wait()
	close(results)
	n := 0
	for status := range results {
		switch status {
		case 201:
			n++
		case 507:
		default:
			t.Fatal(status)
		}
	}
	if n != 3 {
		t.Fatal(n)
	}
}

func TestPagination(t *testing.T) {
	base, key, _ := fixture(t)
	for i := 1000; i >= 0; i-- {
		status, _, err := request(base, key, "PUT", fmt.Sprintf("files/f%04d", i), "", "")
		must(t, err)
		if status != 201 {
			t.Fatal(status)
		}
	}
	page := func(after string) proto.ListFilesResponse {
		status, data, err := request(base, key, "GET", "files?after="+after, "", "")
		must(t, err)
		if status != 200 {
			t.Fatal(status)
		}
		var p proto.ListFilesResponse
		must(t, json.Unmarshal(data, &p))
		return p
	}
	first := page("")
	if !first.Truncated || len(first.Items) != 1000 {
		t.Fatal(len(first.Items))
	}
	for i, file := range first.Items {
		if file.Path != fmt.Sprintf("f%04d", i) || file.SHA256 == "" {
			t.Fatal(file)
		}
	}
	next := page(first.Items[999].Path)
	if next.Truncated || len(next.Items) != 1 || next.Items[0].Path != "f1000" {
		t.Fatal(next)
	}
}
