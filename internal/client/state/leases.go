package state

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
)

const replayWindow = 23 * time.Hour

var (
	ErrLeaseHeld          = errors.New("lease held by another owner")
	ErrLeaseLost          = errors.New("lease expired or replaced")
	ErrIdempotencyExpired = errors.New("idempotency_expired")
	ErrAttemptChanged     = errors.New("stored submission changed for the same request_id")
)

type Lease struct {
	Owner     string
	Epoch     int64
	ExpiresAt time.Time
}

type Submission struct {
	Lease
	Status, ServerName, InstanceID, UserName, RequestID, Endpoint string
	BodyJSON                                                      json.RawMessage
	FirstSentAt, UpdatedAt                                        time.Time
}

type Run struct {
	RunID string
	Submission
	SpecJSON, HandleJSON, ExplainJSON json.RawMessage
	TaskVersion                       int64
	SupersededBy                      string
}

type Retry struct {
	RootHandle string
	Submission
	NewHandle string
	Attempt   int
}

// Only these two static identifiers are used in SQL below.
type leaseTable struct{ table, key string }

var runs = leaseTable{"runs", "run_id"}
var retries = leaseTable{"retry_leases", "root_handle"}

// acquire runs inside BEGIN IMMEDIATE. Existing payloads are never replaced,
// including on takeover. Only a new registration can allocate a request ID.
func (s *Store) acquire(ctx context.Context, tx *sql.Tx, t leaseTable, id, owner string, ttl time.Duration) (bool, error) {
	if owner == "" || id == "" || ttl <= 0 {
		return false, errors.New("invalid lease arguments")
	}
	now := s.now()
	expires := now.Add(ttl).UnixNano()
	var old string
	var epoch, expiry int64
	err := tx.QueryRowContext(ctx, "SELECT lease_owner,lease_epoch,lease_expires_at FROM "+t.table+" WHERE "+t.key+"=?", id).Scan(&old, &epoch, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.ExecContext(ctx, "INSERT INTO "+t.table+" ("+t.key+",lease_owner,lease_epoch,lease_expires_at,updated_at) VALUES(?,?,1,?,?)", id, owner, expires, now.UnixNano())
		return true, err
	}
	if err != nil {
		return false, err
	}
	if expiry > now.UnixNano() {
		if old != owner {
			return false, ErrLeaseHeld
		}
		return false, nil
	}
	return false, changed(tx.ExecContext(ctx, "UPDATE "+t.table+" SET lease_epoch=lease_epoch+1,lease_owner=?,lease_expires_at=?,updated_at=? WHERE "+t.key+"=? AND lease_epoch=? AND lease_expires_at<=?", owner, expires, now.UnixNano(), id, epoch, now.UnixNano()))
}

func changed(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrLeaseLost
	}
	return err
}

func (s *Store) renew(ctx context.Context, t leaseTable, id string, l Lease, ttl time.Duration) error {
	if ttl <= 0 {
		return errors.New("invalid lease duration")
	}
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		return changed(tx.ExecContext(ctx, "UPDATE "+t.table+" SET lease_expires_at=?,updated_at=? WHERE "+t.key+"=? AND lease_owner=? AND lease_epoch=? AND lease_expires_at>?", now.Add(ttl).UnixNano(), now.UnixNano(), id, l.Owner, l.Epoch, now.UnixNano()))
	})
}

func (s *Store) RenewRunLease(ctx context.Context, id string, l Lease, ttl time.Duration) error {
	return s.renew(ctx, runs, id, l, ttl)
}

func (s *Store) RenewRetryLease(ctx context.Context, id string, l Lease, ttl time.Duration) error {
	return s.renew(ctx, retries, id, l, ttl)
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const common = "lease_owner,lease_epoch,lease_expires_at,status,server_name,instance_id,user_name,request_id,endpoint,body_json,first_sent_at,updated_at"

func (a *Submission) scan(row *sql.Row, extra ...any) error {
	var expires, updated int64
	var first sql.NullInt64
	var body []byte
	args := []any{&a.Owner, &a.Epoch, &expires, &a.Status, &a.ServerName, &a.InstanceID, &a.UserName, &a.RequestID, &a.Endpoint, &body, &first, &updated}
	if err := row.Scan(append(args, extra...)...); err != nil {
		return err
	}
	a.BodyJSON = body
	a.ExpiresAt = time.Unix(0, expires)
	a.UpdatedAt = time.Unix(0, updated)
	if first.Valid {
		a.FirstSentAt = time.Unix(0, first.Int64)
	}
	return nil
}

func readRun(ctx context.Context, q queryer, id string) (Run, error) {
	r := Run{RunID: id}
	var spec, handle, explain []byte
	err := r.scan(q.QueryRowContext(ctx, "SELECT "+common+",spec_json,handle_json,explain_json,task_version,superseded_by FROM runs WHERE run_id=?", id), &spec, &handle, &explain, &r.TaskVersion, &r.SupersededBy)
	r.SpecJSON, r.HandleJSON, r.ExplainJSON = spec, handle, explain
	return r, err
}

func readRetry(ctx context.Context, q queryer, id string) (Retry, error) {
	r := Retry{RootHandle: id}
	err := r.scan(q.QueryRowContext(ctx, "SELECT "+common+",new_handle,attempt FROM retry_leases WHERE root_handle=?", id), &r.NewHandle, &r.Attempt)
	return r, err
}

func (s *Store) GetRun(ctx context.Context, id string) (Run, error) {
	return readRun(ctx, s.pool.ReadDB(), id)
}

func (s *Store) GetRetry(ctx context.Context, id string) (Retry, error) {
	return readRetry(ctx, s.pool.ReadDB(), id)
}

// BodyJSON without a RequestID starts a new attempt. A blank body reserves
// the lease before placement. Callers must use the committed record for sends.
func (a *Submission) prepare(now time.Time) error {
	if a.Status == "" {
		a.Status = "pending"
	}
	if len(a.BodyJSON) == 0 && a.RequestID == "" {
		return nil
	}
	if a.InstanceID == "" || a.UserName == "" || a.Endpoint == "" {
		return errors.New("missing submission target")
	}
	if a.RequestID != "" {
		id, err := proto.SubmissionID(a.BodyJSON)
		if err != nil || id != a.RequestID || a.FirstSentAt.IsZero() {
			return errors.New("inconsistent submission identity")
		}
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(a.BodyJSON, &obj); err != nil || obj == nil {
		return errors.New("expected submission object")
	}
	id, err := idgen.Operation()
	if err != nil {
		return err
	}
	obj["request_id"], _ = json.Marshal(id)
	a.BodyJSON, err = json.Marshal(obj)
	a.RequestID = id
	a.FirstSentAt = now
	return err
}

func (s *Store) save(ctx context.Context, tx *sql.Tx, t leaseTable, id string, a Submission, extra string, args ...any) error {
	now := s.now()
	// Fence before allocating a new ID, then recheck expiry after serialization.
	var old Submission
	err := old.scan(tx.QueryRowContext(ctx, "SELECT "+common+" FROM "+t.table+" WHERE "+t.key+"=? AND lease_owner=? AND lease_expires_at>?", id, a.Owner, now.UnixNano()))
	if errors.Is(err, sql.ErrNoRows) || err == nil && old.Epoch != a.Epoch {
		return ErrLeaseLost
	}
	if err != nil {
		return err
	}
	if old.RequestID != "" && old.RequestID != a.RequestID && !now.Before(old.FirstSentAt.Add(replayWindow)) {
		return ErrIdempotencyExpired
	}
	if old.RequestID != "" && old.RequestID == a.RequestID &&
		(old.InstanceID != a.InstanceID || old.ServerName != a.ServerName || old.UserName != a.UserName ||
			old.Endpoint != a.Endpoint || !old.FirstSentAt.Equal(a.FirstSentAt) || !bytes.Equal(old.BodyJSON, a.BodyJSON)) {
		return ErrAttemptChanged
	}
	if err = a.prepare(now); err != nil {
		return err
	}
	var first any
	if !a.FirstSentAt.IsZero() {
		first = a.FirstSentAt.UnixNano()
	}
	values := []any{a.Status, a.ServerName, a.InstanceID, a.UserName, a.RequestID, a.Endpoint, []byte(a.BodyJSON), first, now.UnixNano()}
	values = append(values, args...)
	values = append(values, id, a.Owner, a.Epoch, s.now().UnixNano())
	return changed(tx.ExecContext(ctx, "UPDATE "+t.table+" SET status=?,server_name=?,instance_id=?,user_name=?,request_id=?,endpoint=?,body_json=?,first_sent_at=?,updated_at=?,"+extra+" WHERE "+t.key+"=? AND lease_owner=? AND lease_epoch=? AND lease_expires_at>?", values...))
}

func (s *Store) saveRun(ctx context.Context, tx *sql.Tx, r Run, inputs []Input) error {
	if err := s.save(ctx, tx, runs, r.RunID, r.Submission, "spec_json=?,handle_json=?,explain_json=?,task_version=?,superseded_by=?", []byte(r.SpecJSON), []byte(r.HandleJSON), []byte(r.ExplainJSON), r.TaskVersion, r.SupersededBy); err != nil {
		return err
	}
	return insertInputs(ctx, tx, r.RunID, inputs)
}

func insertInputs(ctx context.Context, tx *sql.Tx, id string, inputs []Input) error {
	for _, v := range inputs {
		if _, err := tx.ExecContext(ctx, "INSERT INTO run_inputs VALUES(?,?,?,?,?,?)", id, v.RootHandle, v.Name, v.Kind, v.Source, v.SHA256); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) saveRetry(ctx context.Context, tx *sql.Tx, r Retry) error {
	return s.save(ctx, tx, retries, r.RootHandle, r.Submission, "new_handle=?,attempt=?", r.NewHandle, r.Attempt)
}

type Input struct{ RootHandle, Name, Kind, Source, SHA256 string }

func (s *Store) Inputs(ctx context.Context, id, root string) ([]Input, error) {
	rows, err := s.pool.ReadDB().QueryContext(ctx, "SELECT root_handle,name,kind,source,sha256 FROM run_inputs WHERE run_id=? AND root_handle=? ORDER BY name", id, root)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Input
	for rows.Next() {
		var v Input
		if err = rows.Scan(&v.RootHandle, &v.Name, &v.Kind, &v.Source, &v.SHA256); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) AcquireRun(ctx context.Context, r Run, owner string, ttl time.Duration, inputs ...Input) (Run, error) {
	var out Run
	err := s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		fresh, err := s.acquire(ctx, tx, runs, r.RunID, owner, ttl)
		if err != nil {
			return err
		}
		if fresh {
			r.Lease = Lease{Owner: owner, Epoch: 1}
			if err = s.saveRun(ctx, tx, r, inputs); err != nil {
				return err
			}
		}
		out, err = readRun(ctx, tx, r.RunID)
		return err
	})
	return out, err
}

func (s *Store) SaveRun(ctx context.Context, r Run, inputs ...Input) error {
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error { return s.saveRun(ctx, tx, r, inputs) })
}

// CheckRunSend reloads the authoritative attempt immediately before sending.
func (s *Store) CheckRunSend(ctx context.Context, id string, l Lease) (Run, error) {
	r, err := s.GetRun(ctx, id)
	if err != nil {
		return Run{}, err
	}
	if err = r.checkSend(l, s.now()); err != nil {
		return Run{}, err
	}
	return r, nil
}

func (s *Store) AcquireRetry(ctx context.Context, r Retry, owner string, ttl time.Duration) (Retry, error) {
	var out Retry
	err := s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		fresh, err := s.acquire(ctx, tx, retries, r.RootHandle, owner, ttl)
		if err != nil {
			return err
		}
		if fresh {
			r.Lease = Lease{Owner: owner, Epoch: 1}
			if err = s.saveRetry(ctx, tx, r); err != nil {
				return err
			}
		}
		out, err = readRetry(ctx, tx, r.RootHandle)
		return err
	})
	return out, err
}

func (s *Store) SaveRetry(ctx context.Context, r Retry) error {
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error { return s.saveRetry(ctx, tx, r) })
}

// CheckRetrySend reloads the authoritative attempt immediately before sending.
func (s *Store) CheckRetrySend(ctx context.Context, id string, l Lease) (Retry, error) {
	r, err := s.GetRetry(ctx, id)
	if err != nil {
		return Retry{}, err
	}
	if err = r.checkSend(l, s.now()); err != nil {
		return Retry{}, err
	}
	return r, nil
}

func (a Submission) checkSend(l Lease, now time.Time) error {
	if a.Owner != l.Owner || a.Epoch != l.Epoch || !now.Before(a.ExpiresAt) {
		return ErrLeaseLost
	}
	if a.RequestID == "" || !now.Before(a.FirstSentAt.Add(replayWindow)) {
		return ErrIdempotencyExpired
	}
	return nil
}
