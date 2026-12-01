package cmd

import (
	"fmt"
	"io"
	"os"
)

type exportTemp interface {
	io.Writer
	Sync() error
	publish(string, bool) error
	cleanup()
}

func (d *exportDestination) openTemp(name string) (exportTemp, error) {
	if len(d.guards) != 0 {
		return openPinnedExportTemp(d.guards[len(d.guards)-1], name)
	}
	file, err := d.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &rootedExportTemp{File: file, root: d.Root, path: name}, nil
}

type rootedExportTemp struct {
	*os.File
	root    *os.Root
	path    string
	renamed bool
}

func (t *rootedExportTemp) publish(name string, overwrite bool) error {
	if err := t.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if overwrite {
		if err := t.root.Rename(t.path, name); err != nil {
			return err
		}
		t.renamed = true
		return nil
	}
	// Linking publishes the complete file atomically and fails if the target exists.
	return t.root.Link(t.path, name)
}

func (t *rootedExportTemp) cleanup() {
	_ = t.Close()
	if !t.renamed {
		_ = t.root.Remove(t.path)
	}
}
