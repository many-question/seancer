// Package configutil decodes TOML without coupling client and server policies.
package configutil

import (
	"fmt"
	"io"
	"os"

	"github.com/pelletier/go-toml/v2"
)

func Decode(r io.Reader, dst any, strict bool) error {
	dec := toml.NewDecoder(r)
	if strict {
		dec.DisallowUnknownFields()
	}
	return dec.Decode(dst)
}

func Load(path string, dst any, strict bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = Decode(f, dst, strict); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
