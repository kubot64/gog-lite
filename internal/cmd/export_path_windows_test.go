package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConfinedExportPinsWindowsDirectoryNames(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "exports")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	export, err := checkExportOutput(filepath.Join(dir, "report.txt"), dir)
	if err != nil {
		t.Fatal(err)
	}
	destination, err := export.openParent(true)
	if err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(base, "moved")
	renameErr := os.Rename(dir, moved)
	destination.Close()
	if renameErr == nil {
		t.Fatal("confined directory could be renamed while its export handle was open")
	}
	if err := os.Rename(dir, moved); err != nil {
		t.Fatalf("released export handle still prevents rename: %v", err)
	}
}

func TestConfinedExportRequiresExactWindowsPrefix(t *testing.T) {
	base := t.TempDir()
	allowed := filepath.Join(base, "exports")
	requested := filepath.Join(base, "EXPORTS", "report.txt")
	if _, err := checkExportOutput(requested, allowed); err == nil {
		t.Fatal("case-folded prefix must not stand in for the configured directory")
	}
}
