package backend

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

type registration struct {
	identity
	Released bool `json:"released"`
}
type receipt struct {
	Dispatch   string          `json:"dispatch_id"`
	Task       string          `json:"task_id"`
	FinishedAt time.Time       `json:"finished_at"`
	ExitCode   *int            `json:"exit_code"`
	TimedOut   bool            `json:"timed_out"`
	Error      string          `json:"error"`
	Echo       json.RawMessage `json:"echo_result,omitempty"`
	Usage      Usage           `json:"usage"`
}

func exitPath(run string) string { return strings.TrimSuffix(run, ".json") + ".exit.json" }

func publish(path string, data any) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	err = json.NewEncoder(f).Encode(data)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func removeRegistration(path string) error {
	if path == "" {
		return nil
	}
	for _, p := range []string{path + ".ns", exitPath(path), path, exitPath(path) + ".tmp", path + ".tmp"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// The session leader owns the worker and its receipt. Only echo uses stdout
// for a result, and that pipe stays entirely inside the detached session.
func supervise(s Spec, id identity) error {
	runtime.LockOSThread() // Pdeathsig is tied to the creating thread.
	defer runtime.UnlockOSThread()
	// TERM is delivered to the whole process group. Keep the supervisor
	// alive while the worker handles TERM and flushes its outputs.
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	defer signal.Stop(term)
	rec := receipt{Dispatch: s.DispatchID, Task: s.TaskID, ExitCode: new(-1)}
	if s.Deadline.IsZero() && s.Resources.MaxRuntimeS > 0 {
		s.Deadline = time.Now().Add(time.Duration(s.Resources.MaxRuntimeS) * time.Second)
	}
	run := func(cmd *exec.Cmd) error {
		if !s.Deadline.IsZero() && time.Until(s.Deadline) <= 0 {
			rec.TimedOut = true
			return errors.New("deadline reached before worker start")
		}
		var out bytes.Buffer
		echo := s.Kind == "" || s.Kind == "echo"
		if echo {
			cmd.Stdout = &out
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		var err error
		if s.Deadline.IsZero() {
			err = <-done
		} else {
			timer := time.NewTimer(time.Until(s.Deadline))
			defer timer.Stop()
			select {
			case err = <-done:
			case <-timer.C:
				rec.TimedOut = true
				tree := members(id.PID, id.ref())
				select {
				case <-term: // The online monitor already signaled the group.
				default:
					syscall.Kill(-id.PGID, syscall.SIGTERM)
					for _, m := range tree {
						if m.group != id.PGID && m.alive() {
							syscall.Kill(m.pid, syscall.SIGTERM)
						}
					}
				}
				select {
				case err = <-done:
				case <-time.After(s.Grace):
					for _, m := range append(tree, members(id.PID, id.ref())...) {
						if m.pid != id.PID && m.alive() {
							syscall.Kill(m.pid, syscall.SIGKILL)
						}
					}
					cmd.Process.Kill()
					err = <-done
				}
			}
		}
		rec.FinishedAt = time.Now().UTC()
		state := cmd.ProcessState
		*rec.ExitCode = state.ExitCode()
		rec.Usage.CPUSeconds = (state.UserTime() + state.SystemTime()).Seconds()
		rec.Usage.PeakMB = (state.SysUsage().(*syscall.Rusage).Maxrss + 1023) / 1024
		if echo && err == nil {
			if !json.Valid(out.Bytes()) {
				return errors.New("invalid echo result")
			}
			rec.Echo = out.Bytes()
		}
		return err
	}
	var err error
	if s.Sandbox {
		err = isolated(s, false, run)
	} else {
		data, _ := json.Marshal(s)
		cmd := exec.Command("/proc/self/exe", "--internal-task")
		cmd.Env = []string{"SEANCER_WRAPPER=1", "GORACE=atexit_sleep_ms=0"}
		cmd.Stdin = bytes.NewReader(data)
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		err = run(cmd)
	}
	if s.Cgroup != "" {
		if u, e := group(s.Cgroup).usage(); e == nil {
			rec.Usage = u
		}
	} else if e := sweepBasic(id.PID, id.ref()); e != nil {
		return e
	}
	if rec.FinishedAt.IsZero() {
		rec.FinishedAt = time.Now().UTC()
	}
	if err != nil {
		rec.Error = err.Error()
	}
	return publish(exitPath(s.RunFile), rec)
}

type AttachSpec struct {
	Kind, Dir string
	StartedAt time.Time
	Usage     Usage
}

func readReceipt(h Handle) (receipt, error) {
	var rec receipt
	raw, err := os.ReadFile(exitPath(h.RunFile))
	if err != nil {
		return rec, err
	}
	if json.Unmarshal(raw, &rec) != nil || rec.Dispatch != h.DispatchID || rec.Task != h.TaskID || rec.ExitCode == nil || rec.FinishedAt.IsZero() {
		return receipt{}, errors.New("invalid completion receipt")
	}
	return rec, nil
}

func (l *LocalBackend) LiveShim(h Handle) bool {
	var reg registration
	raw, err := os.ReadFile(h.RunFile)
	return err == nil && json.Unmarshal(raw, &reg) == nil && reg.Released && l.VerifyIdentity(h)
}

// Completed also handles the short interval between publishing and exiting.
func (l *LocalBackend) Completed(h Handle, s AttachSpec) (Exit, bool) {
	rec, err := readReceipt(h)
	if err != nil {
		return Exit{}, false
	}
	for until := time.Now().Add(2 * time.Second); l.VerifyIdentity(h); {
		if time.Now().After(until) {
			return Exit{}, false
		}
		time.Sleep(10 * time.Millisecond)
	}
	p := &process{usage: s.Usage}
	return l.result(h, p, Spec{TaskID: h.TaskID, Kind: s.Kind, Dir: s.Dir}, rec, nil), true
}

func (l *LocalBackend) Attach(h Handle, s AttachSpec) Run {
	var pid int
	fmt.Sscanf(h.Ref, "%d:", &pid)
	p := &process{pid: pid, ref: h.Ref, started: s.StartedAt, usage: s.Usage, exited: make(chan struct{})}
	l.active.Store(h.DispatchID, p)
	return Run{TimeoutGrace: l.grace(), Handle: h, Done: l.watch(h, p, Spec{TaskID: h.TaskID, Kind: s.Kind, Dir: s.Dir}, nil)}
}

func (l *LocalBackend) watch(h Handle, p *process, s Spec, cmd *exec.Cmd) <-chan Exit {
	done := make(chan Exit, 1)
	go func() {
		if cmd != nil {
			cmd.Wait()
		} else {
			// PID 1 owns this child. A published receipt alone does not imply
			// the shim has left the cgroup yet.
			// Registration was checked at adoption. Losing the file while
			// running must not be mistaken for process exit.
			identity := h
			identity.RunFile = ""
			for l.VerifyIdentity(identity) {
				time.Sleep(75 * time.Millisecond)
			}
		}
		rec, err := readReceipt(h)
		p.mu.Lock()
		exit := l.result(h, p, s, rec, err)
		close(p.exited)
		p.mu.Unlock()
		done <- exit
	}()
	return done
}

func (l *LocalBackend) result(h Handle, p *process, s Spec, rec receipt, err error) Exit {
	exit := Exit{FinishedAt: rec.FinishedAt, TimedOut: rec.TimedOut}
	if rec.Error != "" || rec.ExitCode == nil || *rec.ExitCode != 0 {
		exit.Err = errors.New("worker exited unsuccessfully")
	}
	if g := l.taskGroup(h.DispatchID); g != "" {
		killErr := g.kill()
		usage, e := g.usage()
		p.merge(usage)
		// systemd may reclaim the empty cgroup while the daemon is offline.
		if _, statErr := os.Stat(string(g)); err == nil && errors.Is(statErr, os.ErrNotExist) && (killErr == nil || errors.Is(killErr, os.ErrNotExist)) {
			p.merge(rec.Usage)
		} else {
			err = errors.Join(err, killErr, e)
		}
	} else {
		p.merge(rec.Usage)
	}
	exit.finalize(s, rec.Echo, err)
	exit.Usage = p.usage
	return exit
}
