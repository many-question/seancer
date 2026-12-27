package backend

import (
	"errors"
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
		if cur, e := current(pid, "", ""); e != nil || cur.ref() == ref {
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
