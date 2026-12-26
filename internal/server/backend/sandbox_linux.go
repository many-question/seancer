package backend

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/kinds"
)

const home = "/home/task"

type bind struct {
	Source, Target string
	Writable       bool
}
type jail struct {
	Spec       Spec
	Mounts     []bind
	Root, Work string
	Probe      bool
}

func probeMount(bwrap string) error {
	dir, err := os.MkdirTemp("", "seancer-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	work := filepath.Join(dir, "home", "probe", "task")
	if err = os.MkdirAll(work, 0700); err != nil {
		return err
	}
	return isolate(Spec{Dir: work, RunFile: filepath.Join(dir, "run"), Bwrap: bwrap}, true)
}

func isolate(s Spec, probe bool) error {
	j := jail{Probe: probe}
	for _, path := range []string{
		"/usr/bin", "/usr/lib", "/usr/lib64", "/bin", "/lib", "/lib64",
		"/dev/null", "/dev/urandom", "/dev/random",
		"/etc/ld.so.cache", "/etc/hosts", "/etc/resolv.conf", "/etc/ssl/certs",
	} {
		if _, err := os.Stat(path); err == nil {
			j.Mounts = append(j.Mounts, bind{path, path, false})
		}
	}
	base := filepath.Dir(filepath.Dir(s.Dir))
	j.Work = filepath.Join(home, filepath.Base(filepath.Dir(s.Dir)), filepath.Base(s.Dir))
	j.Mounts = append(j.Mounts, bind{base, home, false}, bind{s.Dir, j.Work, true})
	for k, path := range s.Inputs {
		if k == "" || k == "." || k == ".." || filepath.Base(k) != k {
			return errors.New("invalid mount key")
		}
		dst := "/run/seancer/inputs/" + k
		j.Mounts = append(j.Mounts, bind{path, dst, false})
		s.Inputs[k] = dst
	}
	if s.AdapterDir != "" {
		j.Mounts = append(j.Mounts, bind{s.AdapterDir, "/run/seancer/adapter", false})
		s.AdapterDir = "/run/seancer/adapter"
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var cmd *exec.Cmd
	if s.Bwrap != "" {
		args := []string{"--unshare-user", "--unshare-pid", "--unshare-ipc", "--die-with-parent", "--cap-drop", "ALL", "--tmpfs", "/tmp"}
		for _, m := range j.Mounts {
			flag := "--ro-bind"
			if m.Writable {
				flag = "--bind"
			}
			args = append(args, flag, m.Source, m.Target)
		}
		args = append(args, "--ro-bind", exe, "/worker", "--remount-ro", "/", "--chdir", j.Work, "--", "/worker", "--internal-sandbox")
		cmd = exec.Command(s.Bwrap, args...)
		j.Mounts = nil
	} else {
		j.Root = s.RunFile + ".ns"
		if err = os.Mkdir(j.Root, 0700); err != nil {
			return err
		}
		defer os.Remove(j.Root)
		cmd = exec.Command(exe, "--internal-sandbox")
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}, Pdeathsig: syscall.SIGKILL}
	}
	j.Spec = s
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	cmd.Env = []string{"SEANCER_WRAPPER=1", "PATH=/usr/bin:/bin"}
	cmd.Stdin = bytes.NewReader(b)
	cmd.Stderr = os.Stderr
	if probe {
		proof, err := cmd.Output()
		if err != nil {
			return err
		}
		if string(proof) != "EROFS" {
			return errors.New("sandbox helper did not verify EROFS")
		}
		return nil
	}
	cmd.Stdout = os.Stdout
	return cmd.Run()
}

func sandbox() error {
	runtime.LockOSThread()
	var j jail
	if err := json.NewDecoder(os.Stdin).Decode(&j); err != nil {
		return err
	}
	if j.Root != "" {
		if err := j.mount(); err != nil {
			return err
		}
	}
	if j.Probe {
		err := os.WriteFile(home+"/.probe", nil, 0600)
		if !errors.Is(err, syscall.EROFS) {
			return fmt.Errorf("expected EROFS, got %v", err)
		}
		_, err = fmt.Fprint(os.Stdout, "EROFS")
		return err
	}
	return execute(j.Spec, home)
}

func (j jail) mount() error {
	if err := syscall.Mount("", "/", "", syscall.MS_PRIVATE|syscall.MS_REC, ""); err != nil {
		return err
	}
	const safe = syscall.MS_NOSUID | syscall.MS_NODEV
	if err := syscall.Mount("tmpfs", j.Root, "tmpfs", safe, "mode=755"); err != nil {
		return err
	}
	tmp := j.Root + "/tmp"
	if err := os.Mkdir(tmp, 0700); err != nil {
		return err
	}
	if err := syscall.Mount("tmpfs", tmp, "tmpfs", safe, "mode=1777"); err != nil {
		return err
	}
	for _, m := range j.Mounts {
		if err := m.mount(j.Root); err != nil {
			return fmt.Errorf("mount %s: %w", m.Target, err)
		}
	}
	if err := syscall.Mount("", j.Root, "", syscall.MS_REMOUNT|syscall.MS_RDONLY|safe, ""); err != nil {
		return err
	}
	if err := syscall.Chroot(j.Root); err != nil {
		return err
	}
	if err := os.Chdir(j.Work); err != nil {
		return err
	}
	// Drop the entire bounding set before exec, including for namespace UID 0.
	for cap := uintptr(0); ; cap++ {
		_, _, e := syscall.Syscall6(syscall.SYS_PRCTL, syscall.PR_CAPBSET_DROP, cap, 0, 0, 0, 0)
		if e == syscall.EINVAL {
			break
		}
		if e != 0 {
			return e
		}
	}
	const prSetNoNewPrivs = 38
	if _, _, e := syscall.Syscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); e != 0 {
		return e
	}
	return nil
}

func (m bind) mount(root string) error {
	dst := root + m.Target
	info, err := os.Stat(m.Source)
	if err != nil {
		return err
	}
	if !m.Writable {
		if info.IsDir() {
			err = os.MkdirAll(dst, 0755)
		} else {
			if err = os.MkdirAll(filepath.Dir(dst), 0755); err == nil {
				err = os.WriteFile(dst, nil, 0600)
			}
		}
		if err != nil {
			return err
		}
	}
	flags := uintptr(syscall.MS_BIND)
	if !m.Writable {
		flags |= syscall.MS_REC
	}
	if err = syscall.Mount(m.Source, dst, "", flags, ""); err != nil {
		return err
	}
	flags = syscall.MS_REMOUNT | syscall.MS_BIND | syscall.MS_NOSUID | syscall.MS_NODEV
	if !m.Writable {
		flags |= syscall.MS_RDONLY
	}
	if strings.HasPrefix(m.Target, "/dev/") {
		flags &^= syscall.MS_NODEV
	}
	if err = syscall.Mount("", dst, "", flags, ""); err != nil {
		return err
	}
	if info.IsDir() && !m.Writable {
		// Recursive binds retain child mount flags. Remount each child as well.
		data, err := os.ReadFile("/proc/self/mountinfo")
		if err != nil {
			return err
		}
		escaped := strings.NewReplacer("\\", "\\134", " ", "\\040", "\t", "\\011", "\n", "\\012").Replace(dst)
		for line := range strings.SplitSeq(string(data), "\n") {
			if f := strings.Fields(line); len(f) > 5 && strings.HasPrefix(f[4], escaped+"/") {
				target := strings.NewReplacer("\\040", " ", "\\011", "\t", "\\012", "\n", "\\134", "\\").Replace(f[4])
				child := flags
				for option := range strings.SplitSeq(f[5], ",") {
					switch option {
					case "noatime":
						child |= syscall.MS_NOATIME
					case "nodiratime":
						child |= syscall.MS_NODIRATIME
					case "noexec":
						child |= syscall.MS_NOEXEC
					}
				}
				if err = syscall.Mount("", target, "", child, ""); err != nil {
					return fmt.Errorf("child %s: %w", target, err)
				}
			}
		}
	}
	return nil
}

func execute(s Spec, base string) error {
	for key, entry := range s.Entries {
		if s.Inputs[key] == "" || !filepath.IsLocal(entry) {
			return errors.New("invalid archive entry")
		}
		s.Inputs[key] = filepath.Join(s.Inputs[key], entry)
	}
	os.Clearenv()
	os.Setenv("SEANCER_TASK_ID", s.TaskID)
	if s.Kind == "" || s.Kind == "echo" {
		result, err := kinds.RunEcho(s.Inputs)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	argv, err := kinds.Command(s.Kind, s.AdapterDir, s.Exec, s.Inputs)
	if err != nil {
		return err
	}
	inputs, err := json.Marshal(s.Inputs)
	if err != nil {
		return err
	}
	os.Setenv("PATH", "/usr/bin:/bin")
	os.Setenv("SEANCER_INPUTS", string(inputs))
	os.Setenv("SEANCER_HOME", base)
	if s.Token != "" {
		os.Setenv("SEANCER_TOKEN", s.Token)
		os.Setenv("SEANCER_URL", s.URL)
	}
	for _, kv := range s.Env {
		k, v, _ := strings.Cut(kv, "=")
		if s.Mode == proto.Service && strings.HasSuffix(k, "_LICENSE_FILE") {
			continue
		}
		os.Setenv(k, v)
	}
	f, err := os.OpenFile(s.Kind+".log", os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, fd := range []int{1, 2} {
		if err = syscall.Dup2(int(f.Fd()), fd); err != nil {
			return err
		}
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	return syscall.Exec(path, argv, os.Environ())
}
