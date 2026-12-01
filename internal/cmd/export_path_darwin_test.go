package cmd

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfinedExportChecksDarwinACL(t *testing.T) {
	setupFileKeyring(t)
	dir := t.TempDir()
	t.Cleanup(func() {
		if msg, err := exec.Command("/bin/chmod", "-N", dir).CombinedOutput(); err != nil {
			t.Errorf("clear test ACL: %v: %s", err, msg)
		}
	})
	applyACL := func(rule string) {
		t.Helper()
		if msg, err := exec.Command("/bin/chmod", "+a", rule, dir).CombinedOutput(); err != nil {
			t.Fatalf("set test ACL: %v: %s", err, msg)
		}
	}
	applyACL("everyone deny delete")
	if _, err := checkExportOutput(filepath.Join(dir, "report.txt"), dir); err != nil {
		t.Fatalf("deny-only ACL must be allowed: %v", err)
	}
	applyACL("everyone allow delete_child")
	if _, err := checkExportOutput(filepath.Join(dir, "report.txt"), dir); err == nil || !strings.Contains(err.Error(), "mutable ACL") {
		t.Fatalf("mutable directory ACL must be denied: %v", err)
	}
}
