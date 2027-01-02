package backend

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"time"
)

type member struct {
	pid, parent, group int
	start              uint64
	ticks, pages       int64
}

// /proc/PID/stat starts at field 3 after stat strips PID and comm.
func members(pid int, ref string) []member {
	entries, _ := os.ReadDir("/proc")
	children := map[int][]member{}
	var group []member
	verified := false
	for _, e := range entries {
		id, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		v := stat(id)
		if len(v) < 22 {
			continue
		}
		m := member{pid: id}
		m.parent, _ = strconv.Atoi(v[1])
		m.group, _ = strconv.Atoi(v[2])
		m.start, err = strconv.ParseUint(v[19], 10, 64)
		if err != nil {
			continue
		}
		m.pages, _ = strconv.ParseInt(v[21], 10, 64)
		for _, n := range v[11:15] {
			ticks, _ := strconv.ParseInt(n, 10, 64)
			m.ticks += ticks
		}
		if id == pid {
			verified = m.group == pid && (identity{PID: id, PGID: m.group, Ticks: m.start}).ref() == ref
		}
		children[m.parent] = append(children[m.parent], m)
		if m.group == pid {
			group = append(group, m)
		}
	}
	if !verified {
		return nil
	}
	// Traverse descendants separately: group members can appear again in the tree.
	queue := []int{pid}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, m := range children[parent] {
			queue = append(queue, m.pid)
			if m.group != pid {
				group = append(group, m)
			}
		}
		delete(children, parent)
	}
	return group
}

func (m member) alive() bool {
	v := stat(m.pid)
	if len(v) < 20 || v[0] == "Z" {
		return false
	}
	start, err := strconv.ParseUint(v[19], 10, 64)
	return err == nil && start == m.start
}

func (l *LocalBackend) stopBasic(pid int, ref string) error {
	tree := members(pid, ref)
	if len(tree) == 0 {
		return syscall.ESRCH
	}
	send := func(sig syscall.Signal) error {
		var err error
		// The original group may outlive its leader. Never target a reused leader.
		if cur, e := current(pid, "", ""); e == nil && cur.ref() == ref {
			if e := syscall.Kill(-pid, sig); e != nil && !errors.Is(e, syscall.ESRCH) {
				err = e
			}
		}
		for _, m := range tree {
			if (sig == syscall.SIGKILL || m.group != pid) && m.alive() {
				if e := syscall.Kill(m.pid, sig); e != nil && !errors.Is(e, syscall.ESRCH) {
					err = errors.Join(err, e)
				}
			}
		}
		return err
	}
	if err := send(syscall.SIGTERM); err != nil {
		return err
	}
	until := time.Now().Add(l.grace())
	for time.Now().Before(until) {
		running := false
		for _, m := range tree {
			if m.alive() {
				running = true
				break
			}
		}
		if !running {
			return nil
		}
		time.Sleep(min(20*time.Millisecond, time.Until(until)))
	}
	return send(syscall.SIGKILL)
}

func (l *LocalBackend) grace() time.Duration {
	l.settings.RLock()
	defer l.settings.RUnlock()
	if l.Grace > 0 {
		return l.Grace
	}
	return 5 * time.Second
}

func (p *process) merge(u Usage) {
	p.usage.CPUSeconds = max(p.usage.CPUSeconds, u.CPUSeconds)
	p.usage.PeakMB = max(p.usage.PeakMB, u.PeakMB)
	p.usage.OOM = p.usage.OOM || u.OOM
}

// A detached shim leads both the session and its process group. After it
// exits, signal only individually rechecked members, never a bare PGID.
func sweepBasic(pid int, ref string) error {
	var id identity
	if _, err := fmt.Sscanf(ref, "%d:%d:%d", &id.PID, &id.PGID, &id.Ticks); err != nil || pid <= 1 || id.PID != pid || id.PGID != pid || id.ref() != ref || id.Ticks == 0 {
		return nil
	}
	if syscall.Kill(-pid, 0) == syscall.ESRCH {
		return nil
	}
	until := time.Now().Add(2 * time.Second)
	for {
		if v := stat(pid); len(v) >= 20 {
			ticks, _ := strconv.ParseUint(v[19], 10, 64)
			if ticks != id.Ticks || pid != os.Getpid() && v[0] != "Z" && v[0] != "X" {
				return nil
			}
		}
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return err
		}
		found := false
		group := strconv.Itoa(pid)
		for _, e := range entries {
			n, err := strconv.Atoi(e.Name())
			if err != nil || n == pid || n == os.Getpid() || n <= 1 {
				continue
			}
			v := stat(n)
			if len(v) < 20 || v[2] != group || v[3] != group || v[0] == "Z" {
				continue
			}
			start, err := strconv.ParseUint(v[19], 10, 64)
			if err != nil || start < id.Ticks {
				continue
			}
			var st syscall.Stat_t
			if syscall.Stat("/proc/"+e.Name(), &st) != nil || st.Uid != uint32(os.Getuid()) {
				continue
			}
			now := stat(n)
			if len(now) < 20 || now[19] != v[19] || now[2] != group || now[3] != group || now[0] == "Z" {
				continue
			}
			if err = syscall.Kill(n, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
				return err
			}
			found = true
		}
		if !found {
			return nil
		}
		if time.Now().After(until) {
			return errors.New("task process group did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
