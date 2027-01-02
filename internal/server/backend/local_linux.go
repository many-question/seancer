package backend

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/kinds"
)

type identity struct {
	Dispatch string `json:"dispatch_id"`
	Task     string `json:"task_id"`
	PID      int    `json:"pid"`
	PGID     int    `json:"pgid"`
	Ticks    uint64 `json:"proc_start_ticks"`
}

func (i identity) ref() string { return fmt.Sprintf("%d:%d:%d", i.PID, i.PGID, i.Ticks) }

// Re-exec the trusted dispatch wrapper and namespace helper, including in tests.
func MaybeRunWrapper() {
	if len(os.Args) == 2 && os.Args[1] == "--internal-task" && os.Getenv("SEANCER_WRAPPER") == "1" {
		var s Spec
		if json.NewDecoder(os.Stdin).Decode(&s) != nil {
			os.Exit(1)
		}
		if execute(s, filepath.Dir(filepath.Dir(s.Dir))) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) == 2 && os.Args[1] == "--internal-sandbox" && os.Getenv("SEANCER_WRAPPER") == "1" {
		if err := sandbox(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) != 2 || os.Args[1] != "--internal-wrapper" || os.Getenv("SEANCER_WRAPPER") != "1" {
		return
	}
	if wrapper() != nil {
		os.Exit(1)
	}
	os.Exit(0)
}
func wrapper() error {
	ready, ack := os.NewFile(3, "ready"), os.NewFile(4, "ack")
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	var s Spec
	if err := json.NewDecoder(os.Stdin).Decode(&s); err != nil {
		return err
	}
	os.Stdin.Close()
	r := s.Resources
	for resource, n := range map[int]uint64{
		syscall.RLIMIT_CPU: uint64(r.CPU*r.MaxRuntimeS) + 5,
		syscall.RLIMIT_AS:  uint64(max(4096, 4*r.MemoryMB)) << 20,
	} {
		if err := syscall.Setrlimit(resource, &syscall.Rlimit{Cur: n, Max: n}); err != nil {
			return err
		}
	}
	id, err := current(os.Getpid(), s.DispatchID, s.TaskID)
	if err != nil {
		return err
	}
	if err = publish(s.RunFile, id); err != nil {
		return err
	}
	if _, err = ack.Write([]byte{1}); err != nil {
		return err
	}
	var b [1]byte
	_, err = io.ReadFull(ready, b[:])
	ready.Close()
	if err != nil || b[0] != 1 {
		return errors.New("dispatch aborted")
	}
	// Only a released shim may be adopted. A legacy wrapper or an aborted
	// handshake has no such marker, even if its PID still exists.
	if err = publish(s.RunFile, registration{id, true}); err != nil {
		return err
	}
	if _, err = ack.Write([]byte{1}); err != nil {
		return err
	}
	ack.Close()
	return supervise(s, id)
}

func stat(pid int) []string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return nil
	}
	// comm can contain spaces and parentheses. Fields start at #3 (state).
	return strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
}
func current(pid int, dispatch, task string) (identity, error) {
	v := stat(pid)
	if len(v) < 20 || v[0] == "Z" || v[0] == "X" {
		return identity{}, errors.New("missing process identity")
	}
	group, err := strconv.Atoi(v[2])
	if err != nil {
		return identity{}, err
	}
	ticks, err := strconv.ParseUint(v[19], 10, 64)
	return identity{dispatch, task, pid, group, ticks}, err
}

type LocalBackend struct {
	settings    sync.RWMutex
	Grace       time.Duration
	root, bwrap string
	pids        int64
	active      sync.Map // dispatch ID -> *process
}

func (l *LocalBackend) SetLimits(grace time.Duration, pids int64) {
	l.settings.Lock()
	defer l.settings.Unlock()
	l.Grace, l.pids = grace, pids
}

type process struct {
	pid     int
	ref     string
	started time.Time
	exited  chan struct{}
	mu      sync.Mutex
	usage   Usage
}

func (l *LocalBackend) VerifyIdentity(h Handle) bool {
	var id identity
	if h.RunFile == "" {
		id.Task, id.Dispatch = h.TaskID, h.DispatchID
		if _, err := fmt.Sscanf(h.Ref, "%d:%d:%d", &id.PID, &id.PGID, &id.Ticks); err != nil {
			return false
		}
	} else {
		b, err := os.ReadFile(h.RunFile)
		if err != nil || json.Unmarshal(b, &id) != nil {
			return false
		}
	}
	if id.PID <= 1 || id.PGID != id.PID || id.ref() != h.Ref {
		return false
	}
	now, err := current(id.PID, h.DispatchID, h.TaskID)
	return err == nil && now == id
}
func (l *LocalBackend) Start(s Spec) (Run, error) {
	var run Run
	if (s.Sandbox || s.Token != "" || s.Kind == "py.run") && l.root == "" {
		return run, errors.New("sandbox required")
	}
	s.Sandbox = l.root != ""
	if s.Sandbox && (s.DispatchID == "" || filepath.Base(s.DispatchID) != s.DispatchID) {
		return run, errors.New("invalid sandbox dispatch")
	}
	s.Bwrap = l.bwrap
	if s.AdapterDir != "" {
		var inherited []string
		for _, kv := range os.Environ() {
			key, _, _ := strings.Cut(kv, "=")
			if key == "SPECTRE_BIN" || s.Mode != proto.Service && strings.HasSuffix(key, "_LICENSE_FILE") {
				inherited = append(inherited, kv)
			}
		}
		s.Env = append(inherited, s.Env...)
	}
	g := l.taskGroup(s.DispatchID)
	s.Cgroup = string(g)
	s.Grace = l.grace()
	if g != "" {
		if err := os.Mkdir(string(g), 0700); err != nil {
			return run, err
		}
		defer func() {
			if run.Done == nil {
				g.remove()
			}
		}()
		l.settings.RLock()
		pids := l.pids
		l.settings.RUnlock()
		if err := g.limits(s.Resources, pids); err != nil {
			return run, err
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return run, err
	}
	// The worker changes cwd. Resolve configured relative roots before launch.
	if s.Dir, err = filepath.Abs(s.Dir); err != nil {
		return run, err
	}
	if s.RunFile, err = filepath.Abs(s.RunFile); err != nil {
		return run, err
	}
	for key, path := range s.Inputs {
		if s.Inputs[key], err = filepath.Abs(path); err != nil {
			return run, err
		}
	}
	data, err := json.Marshal(s)
	if err != nil {
		return run, err
	}
	ready, release, err := os.Pipe()
	if err != nil {
		return run, err
	}
	defer ready.Close()
	ack, notify, err := os.Pipe()
	if err != nil {
		release.Close()
		return run, err
	}
	defer func() {
		if run.Release == nil {
			ack.Close()
		}
	}()
	defer notify.Close()
	cmd := exec.Command(exe, "--internal-wrapper")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin = bytes.NewReader(data)
	cmd.Dir = s.Dir
	// Race builds otherwise add an artificial second to every shim exit.
	cmd.Env = []string{"SEANCER_WRAPPER=1", "SEANCER_TASK_ID=" + s.TaskID, "GORACE=atexit_sleep_ms=0"}
	cmd.ExtraFiles = []*os.File{ready, notify}
	if err = cmd.Start(); err != nil {
		release.Close()
		return run, err
	}
	notify.Close()
	pid := cmd.Process.Pid
	var b [1]byte
	_, err = io.ReadFull(ack, b[:])
	id, e := current(pid, s.DispatchID, s.TaskID)
	h := Handle{s.TaskID, s.DispatchID, id.ref(), s.RunFile}
	if err != nil || e != nil || !l.VerifyIdentity(h) {
		release.Close()
		cmd.Wait()
		os.Remove(s.RunFile)
		return run, errors.New("wrapper registration failed")
	}
	if g != "" {
		if err = g.write("cgroup.procs", strconv.Itoa(pid)); err != nil {
			release.Close()
			cmd.Wait()
			os.Remove(s.RunFile)
			return run, err
		}
	}
	p := &process{pid: pid, ref: h.Ref, exited: make(chan struct{})}
	l.active.Store(s.DispatchID, p)
	run.TimeoutGrace = s.Grace
	run.Done = l.watch(h, p, s, cmd)
	run.Handle = h
	run.Release = func(start bool) error {
		defer release.Close()
		defer ack.Close()
		if !start {
			return nil
		}
		p.started = time.Now()
		if _, err := release.Write([]byte{1}); err != nil {
			return err
		}
		// The registration must be durable before shutdown may detach us.
		_, err := io.ReadFull(ack, b[:])
		return err
	}
	return run, nil
}

func (l *LocalBackend) SampleUsage(h Handle) Usage {
	v, ok := l.active.Load(h.DispatchID)
	if !ok {
		return Usage{}
	}
	p := v.(*process)
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.exited:
		return p.usage
	default:
	}
	if g := l.taskGroup(h.DispatchID); g != "" {
		u, _ := g.usage()
		p.merge(u)
		return p.usage
	}
	var pages, ticks int64
	for _, m := range members(p.pid, p.ref) {
		pages += m.pages
		ticks += m.ticks
	}
	// Linux amd64 exports /proc CPU time in USER_HZ (100 ticks/s).
	p.usage.CPUSeconds = max(p.usage.CPUSeconds, float64(ticks)/100)
	p.usage.PeakMB = max(p.usage.PeakMB, (pages*int64(os.Getpagesize())+(1<<20)-1)>>20)
	return p.usage
}

func (l *LocalBackend) Cancel(h Handle, _ Condition) Stop {
	v, ok := l.active.Load(h.DispatchID)
	if !ok {
		return Stop{}
	}
	p := v.(*process)
	select {
	case <-p.exited:
	default:
		// Only a missing registration permits the recovery identity check.
		if _, err := os.Lstat(h.RunFile); errors.Is(err, os.ErrNotExist) {
			h.RunFile = ""
		}
		if h.Ref != p.ref || !l.VerifyIdentity(h) {
			// Wait may have reaped the child just before publishing its usage.
			select {
			case <-p.exited:
			case <-time.After(300 * time.Millisecond):
				return Stop{}
			}
		} else {
			if l.taskGroup(h.DispatchID) == "" {
				if l.stopBasic(p.pid, p.ref) != nil {
					return Stop{}
				}
				<-p.exited
				return Stop{StoppedAfterStart, p.started, p.usage}
			}
			syscall.Kill(-p.pid, syscall.SIGTERM)
			select {
			case <-p.exited:
			case <-time.After(l.grace()):
				syscall.Kill(-p.pid, syscall.SIGKILL)
				<-p.exited
			}
		}
	}
	return Stop{StoppedAfterStart, p.started, p.usage}
}
func (l *LocalBackend) Cleanup(h Handle) error {
	if v, ok := l.active.LoadAndDelete(h.DispatchID); ok {
		p := v.(*process)
		<-p.exited
		if l.root == "" {
			if err := sweepBasic(p.pid, p.ref); err != nil {
				return err
			}
		}
	}
	if g := l.taskGroup(h.DispatchID); g != "" {
		if err := g.remove(); err != nil {
			return err
		}
	}
	return removeRegistration(h.RunFile)
}

func (exit *Exit) finalize(s Spec, out []byte, backendErr error) {
	if backendErr != nil {
		exit.Err = backendErr
	} else if s.Kind == "" || s.Kind == "echo" {
		if exit.Err == nil {
			exit.Err = json.Unmarshal(out, &exit.Result)
		}
	} else {
		if exit.Err == nil {
			exit.Result, exit.Err = kinds.Finalize(s.Dir, s.Kind, s.TaskID)
		}
		if exit.Err != nil {
			exit.Result = proto.Result{Verdict: proto.None, Error: &proto.TaskError{Code: proto.RunFailed, Message: "command failed or invalid result.json"}}
			exit.Err = nil
		}
	}
}
