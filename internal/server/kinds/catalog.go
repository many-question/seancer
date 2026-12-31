package kinds

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

type catalogStamp struct {
	exists   bool
	modified time.Time
	size     int64
}

// Registration ends before serving requests. Only the individual kind's
// cache is locked during a refresh, including a failed refresh.
type catalogCache struct {
	mu    sync.Mutex
	ready bool
	stamp catalogStamp
	data  json.RawMessage
}

func (c *catalogCache) get(m Manifest) json.RawMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	stamp := catalogStamp{exists: true}
	if m.CatalogWatchEnv != "" {
		path := m.Env[m.CatalogWatchEnv]
		if path != "" && !filepath.IsAbs(path) {
			path = filepath.Join(m.AdapterDir, path)
		}
		info, err := os.Stat(path)
		stamp.exists = err == nil
		if err == nil {
			stamp.modified, stamp.size = info.ModTime(), info.Size()
		}
	}
	if !c.ready || stamp != c.stamp {
		c.ready, c.stamp, c.data = true, stamp, nil
		if stamp.exists {
			c.data = readCatalog(m)
		}
		if c.data == nil {
			log.Printf("catalog unavailable for kind %s", m.Kind.Kind)
		}
	}
	return bytes.Clone(c.data)
}

const catalogLimit = 256 << 10

type catalogBuffer struct{ buf bytes.Buffer }

func (b *catalogBuffer) Write(p []byte) (int, error) {
	if len(p) > catalogLimit-b.buf.Len() {
		return 0, io.ErrShortWrite
	}
	return b.buf.Write(p)
}

func readCatalog(m Manifest) json.RawMessage {
	const path = "/usr/local/bin:/usr/bin:/bin"
	exe := m.CatalogExec[0]
	if !filepath.IsAbs(exe) {
		if strings.ContainsRune(exe, filepath.Separator) {
			exe = filepath.Join(m.AdapterDir, exe)
		} else {
			// Resolve against the same restricted PATH supplied to the child.
			for _, dir := range filepath.SplitList(path) {
				if found, err := exec.LookPath(filepath.Join(dir, exe)); err == nil {
					exe = found
					break
				}
			}
			if !filepath.IsAbs(exe) {
				return nil
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, m.CatalogExec[1:]...)
	cmd.Dir = m.AdapterDir
	cmd.Env = append(m.EnvList(), "PATH="+path)
	cmd.WaitDelay = 100 * time.Millisecond
	var buf catalogBuffer
	cmd.Stdout = &buf
	if err := cmd.Run(); err != nil {
		return nil
	}
	data, err := proto.Canonicalize(buf.buf.Bytes())
	if err != nil || len(data) == 0 || data[0] != '{' {
		return nil
	}
	return data
}
