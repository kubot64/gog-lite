package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type exportOutput struct {
	path     string
	confined bool
}

var errExportPathDenied = errors.New("output path is not allowed")

type exportDestination struct {
	*os.Root
	guards []*os.File
}

func (d *exportDestination) Close() {
	_ = d.Root.Close()
	for i := len(d.guards) - 1; i >= 0; i-- {
		_ = d.guards[i].Close()
	}
}

func checkExportOutput(outputPath, allowedDir string) (exportOutput, error) {
	if strings.TrimSpace(outputPath) == "" {
		return exportOutput{}, fmt.Errorf("output path is empty")
	}
	path, err := absoluteExportPath(outputPath)
	if err != nil {
		return exportOutput{}, fmt.Errorf("resolve output path: %w", err)
	}
	if !filepath.IsLocal(filepath.Base(path)) {
		return exportOutput{}, fmt.Errorf("output path must name a file")
	}

	allowedDir = strings.TrimSpace(allowedDir)
	confined := allowedDir != ""
	if confined {
		allowed, err := absoluteExportPath(allowedDir)
		if err != nil {
			return exportOutput{}, fmt.Errorf("resolve allowed output dir: %w", err)
		}
		rel, err := filepath.Rel(allowed, path)
		// A case-folded Windows comparison can accept different directory
		// objects under a case-sensitive parent. Require the exact prefix.
		if err != nil || !filepath.IsLocal(rel) || rel == "." || filepath.Join(allowed, rel) != path {
			return exportOutput{}, fmt.Errorf("output path must be under %s", allowed)
		}
	}
	if err := ensureExportOutsideConfigDir(path); err != nil {
		return exportOutput{}, err
	}

	export := exportOutput{path: path, confined: confined}
	root, err := export.openParent(false)
	if root != nil {
		root.Close()
	}
	return export, err
}

func absoluteExportPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		// These aliases are part of the system layout. Do not resolve arbitrary links.
		for _, alias := range []string{"/etc", "/tmp", "/var"} {
			if absolute == alias || strings.HasPrefix(absolute, alias+"/") {
				return "/private" + absolute, nil
			}
		}
	}
	return absolute, nil
}

// openParent walks from the volume root using only single-component operations
// on checked directory handles. The publication path is relative to the same
// final handle. Preview stops at a missing component without creating it.
func (e exportOutput) openParent(create bool) (*exportDestination, error) {
	volumeRoot := filepath.VolumeName(e.path) + string(os.PathSeparator)
	parent, err := filepath.Rel(volumeRoot, filepath.Dir(e.path))
	if err != nil {
		return nil, fmt.Errorf("resolve output parent: %w", err)
	}
	root, err := os.OpenRoot(volumeRoot)
	if err != nil {
		return nil, fmt.Errorf("open volume root: %w", err)
	}
	var guards []*os.File
	defer func() {
		if root != nil {
			(&exportDestination{Root: root, guards: guards}).Close()
		}
	}()
	if guards, err = e.protect(root, guards); err != nil {
		return nil, err
	}

	if parent != "." {
		for component := range strings.SplitSeq(parent, string(os.PathSeparator)) {
			child, err := openExportDirectory(root, component, create)
			if !create && errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			if err != nil {
				return nil, fmt.Errorf("open output directory %q: %w", component, err)
			}
			if guards, err = e.protect(child, guards); err != nil {
				_ = child.Close()
				return nil, err
			}
			// Check attachment after securing the child. Until then an ACL on
			// the child might still have allowed its directory entry to move.
			current, err := root.Lstat(component)
			opened, statErr := child.Stat(".")
			if err != nil || statErr != nil || !current.IsDir() || !os.SameFile(current, opened) {
				_ = child.Close()
				return nil, fmt.Errorf("%w: output directory changed while opening it", errExportPathDenied)
			}
			_ = root.Close()
			root = child
		}
	}
	leaf, err := root.Lstat(filepath.Base(e.path))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil && !leaf.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: existing output path must be a regular file", errExportPathDenied)
	}
	result := &exportDestination{Root: root, guards: guards}
	root = nil
	return result, nil
}

func (e exportOutput) protect(root *os.Root, guards []*os.File) ([]*os.File, error) {
	if !e.confined {
		return guards, nil
	}
	guard, err := protectExportDirectory(root)
	if err != nil {
		return guards, fmt.Errorf("%w: %s: %v", errExportPathDenied, root.Name(), err)
	}
	if guard != nil {
		guards = append(guards, guard)
	}
	return guards, nil
}

func openExportDirectory(parent *os.Root, name string, create bool) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: directory components must be directories, without symlinks", errExportPathDenied)
	}
	return parent.OpenRoot(name)
}
