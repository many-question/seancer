package storage

import (
	"context"
	"os"
	"path/filepath"

	"github.com/many-question/seancer/internal/proto"
)

func (s *Files) UserRoot(uid string) string { return filepath.Join(s.root, "users", uid) }

// The caller holds the task lock until launch. Wait for any pending pin
// publication, then drop the namespace lock before hashing or unpacking.
func (c *Cache) Inputs(ctx context.Context, uid string, t proto.Task) (map[string]string, func(), error) {
	var leases []func()
	release := func() {
		for _, f := range leases {
			f()
		}
	}
	inputs := map[string]string{}
	s := c.files
	unlock, err := s.lock(ctx, uid)
	if err != nil {
		return nil, release, err
	}
	unlock()
	for key, ref := range t.Inputs {
		var rel, state string
		err = s.db.ReadDB().QueryRowContext(ctx, "SELECT pin_state,coalesce(pinned_relpath,'') FROM pinned_inputs WHERE task_id=? AND input_key=?", t.ID, key).Scan(&state, &rel)
		if err != nil {
			return nil, release, err
		}
		if state != "pinned" || !valid(rel) {
			return nil, release, InvalidInput
		}
		path := filepath.Join(s.UserRoot(uid), "_internal/pinned", t.ID, rel)
		if archive(ref.File) {
			f, err := os.Open(path)
			if err != nil {
				return nil, release, err
			}
			name, drop, err := c.Acquire(uid, ref.File, f, ref.Entry)
			f.Close()
			if err != nil {
				return nil, release, err
			}
			leases = append(leases, drop)
			path = name
		}
		inputs[key] = path
	}
	return inputs, release, nil
}
