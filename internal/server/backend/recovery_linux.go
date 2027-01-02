package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"syscall"
)

// Reap handles both sides of the registration / database publication window.
// When both records exist they must agree before the process group is signaled.
func (l *LocalBackend) Reap(h Handle) error {
	if g := l.taskGroup(h.DispatchID); g != "" {
		if err := g.remove(); err != nil {
			return err
		}
	}
	var id identity
	data, err := os.ReadFile(h.RunFile)
	switch {
	case errors.Is(err, os.ErrNotExist):
		h.RunFile = ""
		if h.Ref == "" {
			return nil
		}
		if _, err = fmt.Sscanf(h.Ref, "%d:%d:%d", &id.PID, &id.PGID, &id.Ticks); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if err = json.Unmarshal(data, &id); err != nil {
			return err
		}
		if h.Ref == "" {
			h.Ref = id.ref()
		}
	}
	if id.ref() == h.Ref && l.VerifyIdentity(h) {
		if l.taskGroup(h.DispatchID) == "" {
			err = l.stopBasic(id.PID, h.Ref)
		} else {
			err = syscall.Kill(-id.PGID, syscall.SIGKILL)
		}
		if err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
	}
	if l.root == "" && id.ref() == h.Ref && (h.RunFile == "" || id.Dispatch == h.DispatchID && id.Task == h.TaskID) {
		if err = sweepBasic(id.PID, h.Ref); err != nil {
			return err
		}
	}
	if h.RunFile != "" {
		return removeRegistration(h.RunFile)
	}
	return nil
}
