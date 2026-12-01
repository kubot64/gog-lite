package cmd

import (
	"errors"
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

func TestConfinedExportPinsTemporaryFileThroughPublication(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "report.txt")
	export, err := checkExportOutput(report, dir)
	if err != nil {
		t.Fatal(err)
	}
	dest, err := export.openParent(true)
	if err != nil {
		t.Fatal(err)
	}
	defer dest.Close()

	if !t.Run("publish open file", func(t *testing.T) {
		const stage = "stage.txt"
		tmp, err := dest.openTemp(stage)
		if err != nil {
			t.Fatal(err)
		}
		defer tmp.cleanup()
		if err := os.Rename(filepath.Join(dir, stage), filepath.Join(dir, "moved.txt")); err == nil {
			t.Fatal("the open staging file could be renamed")
		}
		if _, err := tmp.Write([]byte("report")); err != nil {
			t.Fatal(err)
		}
		if err := tmp.Sync(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(report, []byte("existing"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := tmp.publish("report.txt", false); !errors.Is(err, os.ErrExist) {
			t.Fatalf("want no-replace collision, got %v", err)
		}
		if err := tmp.publish("report.txt", true); err != nil {
			t.Fatalf("publish open file in its directory: %v", err)
		}
	}) {
		return
	}
	data, err := os.ReadFile(report)
	if err != nil || string(data) != "report" {
		t.Fatalf("published content = %q, want report (%v)", data, err)
	}

}
