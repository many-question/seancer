package backend

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
)

type group string

func (g group) file(name string) string { return filepath.Join(string(g), name) }
func (g group) write(name, value string) error {
	f, err := os.OpenFile(g.file(name), os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(value)
	return errors.Join(err, f.Close())
}
func (g group) limits(r proto.Resources, pids int64) error {
	if r.MemoryMB <= 0 || r.MemoryMB > math.MaxInt64>>20 || r.CPU <= 0 || r.CPU > math.MaxInt64/100000 || pids <= 0 {
		return errors.New("invalid cgroup limits")
	}
	for name, value := range map[string]string{
		"memory.max": strconv.FormatInt(r.MemoryMB<<20, 10), "memory.swap.max": "0",
		"cpu.max": fmt.Sprintf("%d 100000", r.CPU*100000), "pids.max": strconv.FormatInt(pids, 10),
	} {
		if err := g.write(name, value); err != nil {
			return err
		}
	}
	return nil
}
func (g group) counter(name, key string) (int64, error) {
	b, err := os.ReadFile(g.file(name))
	if err != nil {
		return 0, err
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		fields := strings.Fields(line)
		if key == "" && len(fields) == 1 || len(fields) == 2 && fields[0] == key {
			return strconv.ParseInt(fields[len(fields)-1], 10, 64)
		}
	}
	return 0, fmt.Errorf("missing counter %s in %s", key, name)
}
func (g group) usage() (Usage, error) {
	cpu, e1 := g.counter("cpu.stat", "usage_usec")
	peak, e2 := g.counter("memory.peak", "")
	oom, e3 := g.counter("memory.events", "oom_kill")
	return Usage{CPUSeconds: float64(cpu) / 1e6, PeakMB: (peak + (1 << 20) - 1) >> 20, OOM: oom > 0}, errors.Join(e1, e2, e3)
}
func (g group) kill() error { return g.write("cgroup.kill", "1") }
func (g group) remove() error {
	if err := g.kill(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for i := 0; ; i++ {
		err := os.Remove(string(g))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if !errors.Is(err, syscall.EBUSY) || i >= 100 {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func (l *LocalBackend) taskGroup(dispatch string) group {
	if l.root == "" || dispatch == "" {
		return ""
	}
	return group(filepath.Join(l.root, "seancer-"+dispatch))
}

// Probe the actual controller files, not just access bits or cgroup.controllers.
func (l *LocalBackend) VerifySandbox(c config.Config) error {
	if err := probeMount(c.Backend.BwrapPath); err != nil {
		return fmt.Errorf("sandbox mount: %w", err)
	}
	root := c.Backend.CgroupRoot
	if root == "" {
		data, err := os.ReadFile("/proc/self/cgroup")
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if path, ok := strings.CutPrefix(line, "0::/"); ok {
				root = filepath.Join("/sys/fs/cgroup", path)
				break
			}
		}
	}
	var st syscall.Statfs_t
	if !filepath.IsAbs(root) || syscall.Statfs(root, &st) != nil || st.Type != 0x63677270 {
		return errors.New("expected delegated cgroup v2 root")
	}
	// A systemd-delegated service starts in the subtree root. cgroup v2
	// requires the root to be empty before enabling domain controllers.
	if c.Backend.CgroupRoot == "" {
		if filepath.Clean(root) == "/sys/fs/cgroup" {
			return errors.New("no delegated service subtree")
		}
		parent := filepath.Dir(root)
		if filepath.Base(root) == "daemon" && parent != "/sys/fs/cgroup" && syscall.Access(parent, 2) == nil {
			// DelegateSubgroup=daemon already placed us in the leaf.
			root = parent
		} else {
			leaf := group(filepath.Join(root, "daemon"))
			if err := os.Mkdir(string(leaf), 0700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			if err := leaf.write("cgroup.procs", strconv.Itoa(os.Getpid())); err != nil {
				return err
			}
		}
		if err := group(root).write("cgroup.subtree_control", "+cpu +memory +pids"); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp(root, "seancer-probe-")
	if err != nil {
		return err
	}
	g := group(dir)
	err = g.limits(proto.Resources{CPU: 1, MemoryMB: 128}, c.Backend.PidsMax)
	if err == nil {
		_, err = g.usage()
	}
	if err == nil {
		// Delegation must also allow moving a worker from the daemon's leaf.
		cmd := exec.Command("/bin/sleep", "30")
		if err = cmd.Start(); err == nil {
			err = g.write("cgroup.procs", strconv.Itoa(cmd.Process.Pid))
			if err == nil {
				err = g.kill()
			}
			cmd.Process.Kill()
			cmd.Wait()
		}
	}
	if err = errors.Join(err, g.remove()); err != nil {
		return fmt.Errorf("cgroup delegation: %w", err)
	}
	l.root, l.bwrap, l.pids = root, c.Backend.BwrapPath, c.Backend.PidsMax
	return nil
}

// Sweep only the dedicated task subtree after recovery, before new dispatches.
func (l *LocalBackend) SweepGroups(active map[string]bool) error {
	if l.root == "" {
		return nil
	}
	entries, err := os.ReadDir(l.root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		id, ok := strings.CutPrefix(e.Name(), "seancer-")
		if e.IsDir() && ok && id != "" && !active[id] {
			if err = l.taskGroup(id).remove(); err != nil {
				return err
			}
		}
	}
	return nil
}
