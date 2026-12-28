package config

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const maxPEM = 1 << 20

var errFile = errors.New("invalid credential file")

type Credential struct {
	Name          string     `json:"name"`
	HasCA         bool       `json:"has_ca"`
	HasClientCert bool       `json:"has_client_cert"`
	NotAfter      *time.Time `json:"not_after,omitempty"`
}

// Never follow links from the picker, including the credentials directory itself.
func credentialRoot(dir string) (*os.Root, error) {
	parent, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	return child(parent, "credentials")
}
func child(root *os.Root, name string) (*os.Root, error) {
	i, err := root.Lstat(name)
	if err != nil || !i.IsDir() || !ValidCredentialDir(name) {
		return nil, errFile
	}
	return root.OpenRoot(name)
}
func regular(i os.FileInfo, err error) bool {
	return err == nil && i.Mode().IsRegular() && i.Size() <= maxPEM
}

func readBounded(f *os.File, err error) ([]byte, error) {
	if err != nil {
		return nil, errFile
	}
	defer f.Close()
	if !regular(f.Stat()) {
		return nil, errFile
	}
	b, err := io.ReadAll(io.LimitReader(f, maxPEM+1))
	if err != nil || len(b) > maxPEM {
		return nil, errFile
	}
	return b, nil
}

// ReadPEM is called only when constructing a transport. Standard credential
// directories remain confined even if their contents change after scanning.
func (s Server) ReadPEM(path string) ([]byte, error) {
	full := s.CredentialPath(path)
	if dir := s.CredentialDir(); dir != "" {
		root, err := credentialRoot(s.CredentialPath("."))
		if err != nil {
			return nil, errFile
		}
		defer root.Close()
		folder, err := child(root, dir)
		if err != nil {
			return nil, errFile
		}
		defer folder.Close()
		name := filepath.Base(full)
		if !regular(folder.Lstat(name)) {
			return nil, errFile
		}
		return readBounded(folder.Open(name))
	}
	if !regular(os.Stat(full)) {
		return nil, errFile
	}
	return readBounded(os.Open(full))
}

// Only public certificates are opened here. The key is checked by metadata.
func Credentials(file string) []Credential {
	out := []Credential{}
	root, err := credentialRoot(filepath.Dir(file))
	if err != nil {
		return out
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir, err := child(root, e.Name())
		if err != nil {
			continue
		}
		v := Credential{Name: e.Name(), HasCA: regular(dir.Lstat("ca.crt"))}
		v.HasClientCert = regular(dir.Lstat("client.crt")) && regular(dir.Lstat("client.key"))
		if v.HasClientCert {
			b, _ := readBounded(dir.Open("client.crt"))
			if block, _ := pem.Decode(b); block != nil && block.Type == "CERTIFICATE" {
				if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
					v.NotAfter = &cert.NotAfter
				}
			}
		}
		dir.Close()
		if v.HasCA || v.HasClientCert {
			out = append(out, v)
		}
	}
	return out
}
