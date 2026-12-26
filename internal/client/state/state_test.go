package state

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func open(t *testing.T, dir string, now *time.Time) *Store {
	t.Helper()
	s, err := Open(t.Context(), dir)
	must(t, err)
	t.Cleanup(func() { must(t, s.Close()) })
	s.now = func() time.Time { return *now }
	return s
}

func TestLeaseFencing(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprint("retry=", retry), func(t *testing.T) {
			now := time.Now()
			dir := t.TempDir()
			ctx := t.Context()
			stores := []*Store{open(t, dir, &now), open(t, dir, &now)}
			type result struct {
				Submission
				err error
			}
			results := make(chan result, 20)
			acquire := func(s *Store, owner, target string) (Submission, error) {
				a := Submission{ServerName: "hz", InstanceID: target, UserName: "alice", Endpoint: "tasks", BodyJSON: []byte(`{"kind":"sim","kind_version":"1"}`)}
				if retry {
					r, err := s.AcquireRetry(ctx, Retry{RootHandle: "hz/t", Submission: a, Attempt: 2}, owner, time.Minute)
					return r.Submission, err
				}
				r, err := s.AcquireRun(ctx, Run{RunID: "run", Submission: a, SpecJSON: a.BodyJSON}, owner, time.Minute)
				return r.Submission, err
			}
			race := func(prefix, target string) Submission {
				start := make(chan struct{})
				for i := range cap(results) {
					go func() {
						<-start
						a, err := acquire(stores[i%2], fmt.Sprint(prefix, i), target)
						results <- result{a, err}
					}()
				}
				close(start)
				var winner Submission
				wins := 0
				for range cap(results) {
					r := <-results
					if r.err == nil {
						winner = r.Submission
						wins++
					} else if !errors.Is(r.err, ErrLeaseHeld) {
						t.Error(r.err)
					}
				}
				if wins != 1 {
					t.Fatalf("winners: %d", wins)
				}
				return winner
			}
			a := race("first", "original")
			if a.Epoch != 1 || a.RequestID == "" || !bytes.Contains(a.BodyJSON, []byte(a.RequestID)) || !a.FirstSentAt.Equal(now) {
				t.Fatal(a)
			}
			s := stores[1]
			renew := func(l Lease, d time.Duration) error {
				if retry {
					return s.RenewRetryLease(ctx, "hz/t", l, d)
				}
				return s.RenewRunLease(ctx, "run", l, d)
			}
			save := func(v Submission) error {
				if retry {
					return s.SaveRetry(ctx, Retry{RootHandle: "hz/t", Submission: v, Attempt: 2, NewHandle: "hz/new"})
				}
				return s.SaveRun(ctx, Run{RunID: "run", Submission: v, TaskVersion: 2, HandleJSON: []byte(`"hz/new"`)})
			}
			check := func(l Lease) error {
				if retry {
					_, err := s.CheckRetrySend(ctx, "hz/t", l)
					return err
				}
				_, err := s.CheckRunSend(ctx, "run", l)
				return err
			}
			must(t, renew(a.Lease, 2*time.Minute))
			now = now.Add(time.Minute)
			if _, err := acquire(s, "blocked", "different"); !errors.Is(err, ErrLeaseHeld) {
				t.Fatal(err)
			}
			now = now.Add(time.Minute)
			if !errors.Is(save(a), ErrLeaseLost) || !errors.Is(renew(a.Lease, time.Hour), ErrLeaseLost) {
				t.Fatal("expired owner")
			}
			b := race("next", "different")
			if b.Epoch != 2 || b.InstanceID != "original" || b.RequestID != a.RequestID || !bytes.Equal(a.BodyJSON, b.BodyJSON) || !a.FirstSentAt.Equal(b.FirstSentAt) {
				t.Fatal(b)
			}
			a.Owner = b.Owner
			if !errors.Is(save(a), ErrLeaseLost) || !errors.Is(check(a.Lease), ErrLeaseLost) || !errors.Is(renew(a.Lease, time.Hour), ErrLeaseLost) {
				t.Fatal("stale epoch")
			}
			must(t, check(b.Lease))
			tampered := b
			tampered.FirstSentAt = now
			if !errors.Is(save(tampered), ErrAttemptChanged) {
				t.Fatal("changed replay window")
			}
			tampered = b
			tampered.InstanceID = "other"
			if !errors.Is(save(tampered), ErrAttemptChanged) {
				t.Fatal("changed replay target")
			}
			must(t, renew(b.Lease, 24*time.Hour))
			now = a.FirstSentAt.Add(23 * time.Hour)
			if !errors.Is(check(b.Lease), ErrIdempotencyExpired) {
				t.Fatal("unsafe replay")
			}
			b.Status = "accepted"
			must(t, save(b))
			if retry {
				r, err := s.GetRetry(ctx, "hz/t")
				must(t, err)
				if r.NewHandle != "hz/new" || r.Attempt != 2 {
					t.Fatal(r)
				}
			} else {
				r, err := s.GetRun(ctx, "run")
				must(t, err)
				if r.TaskVersion != 2 || r.Status != "accepted" {
					t.Fatal(r)
				}
			}
		})
	}
}

func TestBindingAndInputs(t *testing.T) {
	now := time.Now()
	ctx := t.Context()
	s := open(t, t.TempDir(), &now)
	must(t, s.BindServer(ctx, "hz", "http://hz", "old", "a"))
	err := s.BindServer(ctx, "hz", "http://hz", "new", "a")
	if !errors.Is(err, ErrInstanceChanged) || !strings.Contains(err.Error(), "old -> new") {
		t.Fatal(err)
	}
	must(t, s.BindServer(ctx, "hz", "http://hz", "old", "b"))
	inputs := []Input{{"hz/t", "a", "data", "x", strings.Repeat("a", 64)}, {"hz/t", "b", "task_output", "hz:task/out", ""}, {"hz/t", "c", "after_future", "@up/x", ""}}
	_, err = s.AcquireRun(ctx, Run{RunID: "id"}, "a", time.Minute, Input{Kind: "data", Source: "x"})
	if err == nil {
		t.Fatal("missing digest")
	}
	_, err = s.AcquireRun(ctx, Run{RunID: "id"}, "b", time.Minute, inputs...)
	must(t, err)
	got, err := s.Inputs(ctx, "id", "hz/t")
	must(t, err)
	if len(got) != 3 || got[0] != inputs[0] || got[1] != inputs[1] || got[2] != inputs[2] {
		t.Fatal(got)
	}
}

func TestIsolation(t *testing.T) {
	now := time.Now()
	ctx := t.Context()
	s := open(t, t.TempDir(), &now)
	for _, i := range []string{"x", "y"} {
		for _, u := range []string{"a", "b"} {
			for _, d := range []string{"1", "2"} {
				must(t, s.TouchUpload(ctx, i, u, "file", d, 100))
			}
			sub := Subscription{i, u, "sub", []byte(`{"b":2,"task":"x"}`)}
			n, err := s.InitCursor(ctx, sub, 5)
			must(t, err)
			if n != 5 {
				t.Fatal(n)
			}
		}
	}
	now = now.Add(time.Hour)
	must(t, s.TouchUpload(ctx, "x", "a", "file", "2", 100))
	must(t, s.DeleteUpload(ctx, "x", "a", "file", "1"))
	list, err := s.Uploads(ctx, "x", "a")
	must(t, err)
	if len(list) != 1 || list[0].SHA256 != "2" || list[0].LastUsedAt.Sub(list[0].UploadedAt) != time.Hour {
		t.Fatal(list)
	}
	sub := Subscription{"x", "a", "sub", []byte(`{ "task":"x", "b":2 }`)}
	n, err := s.InitCursor(ctx, sub, 99)
	must(t, err)
	if n != 5 {
		t.Fatal(n)
	}
	page := proto.EventsResponse{LastSeq: 20, Items: []proto.Event{{Seq: 8}, {Seq: 12}}}
	n, err = s.AdvanceCursor(ctx, sub, page, 1)
	must(t, err)
	if n != 8 {
		t.Fatal(n)
	}
	n, err = s.AdvanceCursor(ctx, sub, page, 2)
	must(t, err)
	if n != 20 {
		t.Fatal(n)
	}
	n, err = s.AdvanceCursor(ctx, sub, proto.EventsResponse{Gap: true, LastSeq: 30}, 0)
	must(t, err)
	if n != 30 {
		t.Fatal(n)
	}
	n, err = s.AdvanceCursor(ctx, sub, page, 1)
	must(t, err)
	if n != 30 {
		t.Fatal(n)
	}
	bad := sub
	bad.FilterJSON = nil
	if _, err = s.InitCursor(ctx, bad, 42); !errors.Is(err, ErrFilterChanged) {
		t.Fatal(err)
	}
	if _, err = s.Cursor(ctx, bad); !errors.Is(err, ErrFilterChanged) {
		t.Fatal(err)
	}
	for _, key := range [][2]string{{"y", "a"}, {"x", "b"}} {
		list, err = s.Uploads(ctx, key[0], key[1])
		must(t, err)
		if len(list) != 2 {
			t.Fatal(list)
		}
		sub.InstanceID, sub.UserName = key[0], key[1]
		n, err = s.Cursor(ctx, sub)
		must(t, err)
		if n != 5 {
			t.Fatal(n)
		}
	}
}

func TestCaches(t *testing.T) {
	now := time.Now()
	ctx := t.Context()
	s := open(t, t.TempDir(), &now)
	until := now.Add(time.Hour)
	must(t, s.PutAffinity(ctx, "k", Affinity{"hz", "i", until}))
	a, err := s.GetAffinity(ctx, "k")
	must(t, err)
	if a.InstanceID != "i" {
		t.Fatal(a)
	}
	must(t, s.PutDigest(ctx, "f", 1, 2, "sha"))
	if _, err = s.Digest(ctx, "f", 1, 3); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if d, err := s.Digest(ctx, "f", 1, 2); err != nil || d != "sha" {
		t.Fatal(d, err)
	}
	for _, b := range []bool{true, false} {
		must(t, s.RecordResult(ctx, "i", "sim", time.Minute, b))
	}
	st, err := s.Stats(ctx, "i", "sim")
	must(t, err)
	if st.Runtime != 2*time.Minute || st.SystemErrorRate() != 0.5 {
		t.Fatal(st)
	}
	q := CachedQuote{proto.Quote{QuoteSnapshot: proto.QuoteSnapshot{ID: "q", MaxTasks: 2, ExpiresAt: until}}, 2}
	must(t, s.PutQuote(ctx, "i", "a", q))
	must(t, s.ConsumeQuote(ctx, "i", "a", "q", 1))
	must(t, s.PutQuote(ctx, "i", "a", q))
	got, err := s.Quotes(ctx, "i", "a")
	must(t, err)
	if len(got) != 1 || got[0].Remaining != 1 {
		t.Fatal(got)
	}
	if err = s.ConsumeQuote(ctx, "i", "a", "q", 2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	now = until
	if _, err = s.GetAffinity(ctx, "k"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	got, err = s.Quotes(ctx, "i", "a")
	must(t, err)
	if len(got) != 0 {
		t.Fatal(got)
	}
	must(t, s.CleanQuotes(ctx))
}
