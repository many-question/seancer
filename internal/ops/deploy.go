package ops

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"
)

type artifact struct {
	local, name, hash string
}

func artifacts(action string, o Options) ([]artifact, error) {
	if o.Path == "" {
		return nil, errors.New("local path required")
	}
	files := []artifact{{local: o.Path, name: "seancerd"}}
	if action == "deploy adapter" {
		files = []artifact{{local: filepath.Join(o.Path, "run.py"), name: "run.py"}}
		if o.WithManifest {
			files = append(files, artifact{local: filepath.Join(o.Path, "manifest.json"), name: "manifest.json"})
		}
	}
	for i, f := range files {
		file, err := os.Open(f.local)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return nil, errors.New("expected non-empty regular file")
		}
		h := sha256.New()
		if f.name == "seancerd" {
			var magic [4]byte
			if _, err = io.ReadFull(io.TeeReader(file, h), magic[:]); err != nil || string(magic[:]) != "\x7fELF" {
				return nil, errors.New("expected Linux ELF executable")
			}
		}
		if _, err = io.Copy(h, file); err != nil {
			return nil, err
		}
		files[i].hash = hex.EncodeToString(h.Sum(nil))
	}
	return files, nil
}

func (m *Manager) deploy(ctx context.Context, n Node, files []artifact, o Options) (object, error) {
	result := object{}
	if o.Restart && !o.Force {
		if err := m.check(ctx, n, true); err != nil {
			return result, err
		}
	}
	var temps []string
	var moves string
	// Keep the original files until all uploads, hashes and labels have succeeded.
	defer func() {
		if len(temps) > 0 {
			clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			m.Runner.Run(clean, n.SSH, "rm -f -- "+words(temps...))
		}
	}()
	hashes := map[string]string{}
	for _, f := range files {
		dst, mode := n.Bin, "0755"
		if f.name != "seancerd" {
			dst = path.Join(n.Adapter, f.name)
		}
		if f.name == "manifest.json" {
			mode = "0600"
		}
		tmp := dst + ".tmp-" + rand.Text()
		temps = append(temps, tmp)
		if err := m.Runner.Copy(ctx, n.SSH, f.local, tmp); err != nil {
			return result, fmt.Errorf("upload %s: %w", f.name, err)
		}
		script := "printf '%s  %s\\n' " + words(f.hash, tmp) + " | sha256sum -c - >/dev/null\nchmod " + mode + " " + quote(tmp)
		if _, err := m.Runner.Run(ctx, n.SSH, script); err != nil {
			return result, fmt.Errorf("verification or chmod failed for %s: %w", f.name, err)
		}
		if f.name == "seancerd" && n.Label != "" {
			if _, err := m.Runner.Run(ctx, n.privileged(), "sudo -n chcon -t "+words(n.Label, tmp)); err != nil {
				return result, fmt.Errorf("chcon: %w", err)
			}
		}
		moves += "mv -fT -- " + words(tmp, dst) + "\n"
		hashes[f.name] = f.hash
	}
	if _, err := m.Runner.Run(ctx, n.SSH, moves); err != nil {
		return result, fmt.Errorf("publish: %w", err)
	}
	temps = nil
	result["sha256"] = hashes
	if o.Restart {
		return result, m.service(ctx, n, "restart", o.Force)
	}
	return result, nil
}
