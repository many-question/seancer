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
	if err := syscall.Setpgid(0, 0); err != nil {
		return err
	}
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
	f, err := os.CreateTemp(filepath.Dir(s.RunFile), ".run-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(id)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), s.RunFile); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(s.RunFile))
	if err != nil {
		return err
	}
	err = dir.Sync()
	dir.Close()
	if err != nil {
		return err
	}
	if _, err = ack.Write([]byte{1}); err != nil {
		return err
	}
	ack.Close()
	var b [1]byte
	_, err = io.ReadFull(ready, b[:])
	ready.Close()
	if err != nil || b[0] != 1 {
		return errors.New("dispatch aborted")
	}
	if s.Sandbox {
		return isolate(s, false)
	}
	return execute(s, filepath.Dir(filepath.Dir(s.Dir)))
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
	if len(v) < 20 {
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
	Grace       time.Duration
	root, bwrap string
	pids        int64
	active      sync.Map // dispatch ID -> *process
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
	if g != "" {
		if err := os.Mkdir(string(g), 0700); err != nil {
			return run, err
		}
		defer func() {
			if run.Done == nil {
				g.remove()
			}
		}()
		if err := g.limits(s.Resources, l.pids); err != nil {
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
	defer ack.Close()
	defer notify.Close()
	cmd := exec.Command(exe, "--internal-wrapper")
	var out bytes.Buffer
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	cmd.Dir = s.Dir
	cmd.Env = []string{"SEANCER_WRAPPER=1", "SEANCER_TASK_ID=" + s.TaskID}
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
	done := make(chan Exit, 1)
	go func() {
		exit := Exit{Err: cmd.Wait()}
		var backendErr error
		if s.Sandbox && s.Bwrap == "" {
			os.Remove(s.RunFile + ".ns")
		}
		p.mu.Lock()
		if g != "" {
			killErr := g.kill()
			usage, sampleErr := g.usage()
			p.usage = usage
			backendErr = errors.Join(killErr, sampleErr)
		} else if state := cmd.ProcessState; state != nil {
			p.usage.CPUSeconds = max(p.usage.CPUSeconds, (state.UserTime() + state.SystemTime()).Seconds())
			rss := state.SysUsage().(*syscall.Rusage).Maxrss
			p.usage.PeakMB = max(p.usage.PeakMB, (rss+1023)/1024)
		}
		exit.finalize(s, out.Bytes(), backendErr)
		exit.Usage = p.usage
		close(p.exited)
		p.mu.Unlock()
		done <- exit
	}()
	run.Handle = h
	run.Done = done
	run.Release = func(start bool) error {
		defer release.Close()
		if !start {
			return nil
		}
		p.started = time.Now()
		_, err := release.Write([]byte{1})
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
		if u, err := g.usage(); err == nil {
			p.usage = u
		}
		return p.usage
	}
	entries, _ := os.ReadDir("/proc")
	var pages, ticks int64
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		fields := stat(pid)
		if len(fields) < 20 || fields[2] != strconv.Itoa(p.pid) {
			continue
		}
		for _, n := range fields[11:15] {
			v, _ := strconv.ParseInt(n, 10, 64)
			ticks += v
		}
		b, _ := os.ReadFile("/proc/" + e.Name() + "/statm")
		if f := strings.Fields(string(b)); len(f) > 1 {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			pages += n
		}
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
			case <-time.After(100 * time.Millisecond):
				return Stop{}
			}
		} else {
			syscall.Kill(-p.pid, syscall.SIGTERM)
			grace := l.Grace
			if grace <= 0 {
				grace = 5 * time.Second
			}
			select {
			case <-p.exited:
			case <-time.After(grace):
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
		syscall.Kill(-p.pid, syscall.SIGKILL)
	}
	if g := l.taskGroup(h.DispatchID); g != "" {
		if err := g.remove(); err != nil {
			return err
		}
	}
	if err := os.Remove(h.RunFile); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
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
