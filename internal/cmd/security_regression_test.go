package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/gmail/v1"

	"github.com/kubot64/gog-lite/internal/config"
	"github.com/kubot64/gog-lite/internal/googleauth"
	"github.com/kubot64/gog-lite/internal/output"
	"github.com/kubot64/gog-lite/internal/secrets"
)

func TestConfiguredWorkspaceApproval(t *testing.T) {
	for _, tt := range []struct {
		action string
		args   []string
	}{
		{"gmail.draft", []string{"gmail", "send", "--to", "recipient@example.com", "--subject", "Report"}},
		{"calendar.create", []string{"calendar", "create", "--title", "Review", "--start", "2026-01-01T10:00:00Z", "--end", "2026-01-01T11:00:00Z"}},
		{"calendar.update", []string{"calendar", "update", "--event-id", "event", "--title", "Review"}},
		{"docs.create", []string{"docs", "create", "--title", "Report"}},
		{"docs.export", []string{"docs", "export", "--doc-id", "doc", "--format", "txt", "--output", filepath.Join(t.TempDir(), "report.txt")}},
		{"docs.write", []string{"docs", "write", "--doc-id", "doc", "--content", "Report"}},
		{"sheets.append", []string{"sheets", "append", "--spreadsheet-id", "sheet", "--range", "A1", "--values", `[["Report"]]`}},
	} {
		t.Run(tt.action, func(t *testing.T) {
			setupFileKeyring(t)
			if err := config.WritePolicy(config.PolicyFile{RequireApprovalActions: []string{tt.action}}); err != nil {
				t.Fatal(err)
			}

			previous := os.Args
			t.Cleanup(func() { os.Args = previous })
			args := append(slices.Clone(tt.args), "--account", "sender@example.com")
			os.Args = append([]string{"gog-lite", "--dry-run"}, args...)
			preview := captureStdout(t, func() {
				if err := Execute(context.Background(), "test"); err != nil {
					t.Fatal(err)
				}
			})
			var payload struct {
				RequiresApproval bool `json:"requires_approval_token"`
			}
			if err := json.Unmarshal([]byte(preview), &payload); err != nil || !payload.RequiresApproval {
				t.Errorf("preview must report configured approval: %s (%v)", preview, err)
			}

			os.Args = append([]string{"gog-lite"}, args...)
			stderr := captureStderr(t, func() {
				if err := Execute(context.Background(), "test"); output.ExitCode(err) != output.ExitCodePermission {
					t.Errorf("without approval, want exit code 4: %v", err)
				}
			})
			assertErrorCode(t, stderr, "approval_required")
		})
	}
}

func TestDocsReplaceRequiresItsOwnActionPermission(t *testing.T) {
	setupFileKeyring(t)
	policy := config.PolicyFile{
		AllowedActions:        []string{"docs.write"},
		ExemptApprovalActions: []string{"docs.write.replace"},
	}
	if err := config.WritePolicy(policy); err != nil {
		t.Fatal(err)
	}
	cmd := &DocsWriteCmd{Account: "owner@example.com", DocID: "doc", Replace: true, ConfirmReplace: true}
	for _, dryRun := range []bool{false, true} {
		stderr := captureStderr(t, func() {
			if err := cmd.Run(context.Background(), &RootFlags{DryRun: dryRun}); output.ExitCode(err) != output.ExitCodePermission {
				t.Errorf("dry_run=%v: want policy_denied, got %v", dryRun, err)
			}
		})
		assertErrorCode(t, stderr, "policy_denied")
	}
	policy.AllowedActions = []string{"docs.write.replace"}
	if err := config.WritePolicy(policy); err != nil {
		t.Fatal(err)
	}
	_ = captureStdout(t, func() {
		if err := cmd.Run(context.Background(), &RootFlags{DryRun: true}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAuthLoginChecksActionPolicyBeforeOAuth(t *testing.T) {
	setupFileKeyring(t)
	if err := config.WritePolicy(config.PolicyFile{AllowedActions: []string{"gmail.search"}}); err != nil {
		t.Fatal(err)
	}
	restore := setCommandDepsForTest(func(d *commandDeps) {
		d.readCredentials = func() (config.ClientCredentials, error) {
			t.Error("denied login reached credential lookup")
			return config.ClientCredentials{}, errors.New("unexpected credential lookup")
		}
	})
	t.Cleanup(restore)
	for _, input := range []string{"", "http://127.0.0.1:1234/oauth2/callback"} {
		cmd := &AuthLoginCmd{Account: "owner@example.com", Services: "gmail", AuthURL: input}
		stderr := captureStderr(t, func() {
			if err := cmd.Run(context.Background(), &RootFlags{}); output.ExitCode(err) != output.ExitCodePermission {
				t.Errorf("want policy_denied, got %v", err)
			}
		})
		assertErrorCode(t, stderr, "policy_denied")
	}
}

func TestAuthLoginRedactsMalformedRedirect(t *testing.T) {
	setupFileKeyring(t)
	cmd := &AuthLoginCmd{
		Account: "owner@example.com", Services: "gmail",
		AuthURL: "http://127.0.0.1:1234/%zz?code=example-code&state=example-state",
	}
	stderr := captureStderr(t, func() {
		if err := cmd.Run(context.Background(), &RootFlags{}); output.ExitCode(err) != output.ExitCodeError {
			t.Errorf("want an exchange error, got %v", err)
		}
	})
	assertErrorCode(t, stderr, "auth_exchange_error")
	var diagnostic struct{ Error string }
	if err := json.Unmarshal([]byte(stderr), &diagnostic); err != nil || diagnostic.Error != "invalid redirect URL" {
		t.Fatalf("want fixed invalid redirect diagnostic, got %q (%v)", diagnostic.Error, err)
	}
}

func TestGmailDraftRequiresAuditBeforeWrite(t *testing.T) {
	setupFileKeyring(t)
	var requests atomic.Int32
	auditPath, err := resolveAuditLogPath("")
	if err != nil {
		t.Fatal(err)
	}
	restore := setCommandDepsForTest(func(d *commandDeps) {
		d.newGmailWriteService = func(ctx context.Context, _ string) (*gmail.Service, error) {
			return newTestGmailService(ctx, t, func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				if err := verifyAuditLog(auditPath); err != nil {
					t.Errorf("audit chain at mutation: %v", err)
				}
				entries, err := readAuditEntries(auditPath)
				if err != nil || len(entries) != 1 || entries[0].Action != "gmail.draft" || entries[0].DryRun {
					t.Errorf("expected one real audit record before the mutation, got %v (%v)", entries, err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"draft","message":{"id":"message"}}`))
			})
		}
	})
	t.Cleanup(restore)
	cmd := &GmailSendCmd{Account: "sender@example.com", To: "recipient@example.com", Subject: "Report"}
	stderr := captureStderr(t, func() {
		if err := cmd.Run(context.Background(), &RootFlags{AuditLog: filepath.Join(t.TempDir(), "audit.log")}); err == nil {
			t.Error("expected an audit error")
		}
	})
	assertErrorCode(t, stderr, "audit_error")
	if got := requests.Load(); got != 0 {
		t.Fatalf("sent %d requests before auditing succeeded", got)
	}
	_ = captureStdout(t, func() {
		if err := cmd.Run(context.Background(), &RootFlags{}); err != nil {
			t.Fatal(err)
		}
	})
	if got := requests.Load(); got != 1 {
		t.Fatalf("sent %d requests after successful audit, want one", got)
	}
}

func TestConfiguredGmailApprovalTokenWorksOnce(t *testing.T) {
	setupFileKeyring(t)
	const account = "sender@example.com"
	if err := config.WritePolicy(config.PolicyFile{RequireApprovalActions: []string{"gmail.send"}}); err != nil {
		t.Fatal(err)
	}
	issue := &AuthApprovalTokenCmd{Account: account, Action: "gmail.send", TTL: "10m"}
	stdout := captureStdout(t, func() {
		if err := issue.Run(context.Background(), &RootFlags{}); err != nil {
			t.Fatal(err)
		}
	})
	var approval struct {
		File string `json:"token_file"`
	}
	if err := json.Unmarshal([]byte(stdout), &approval); err != nil || approval.File == "" {
		t.Fatalf("no approval token file in issuer response: %v", err)
	}
	var requests atomic.Int32
	restore := setCommandDepsForTest(func(d *commandDeps) {
		d.newGmailWriteService = func(ctx context.Context, _ string) (*gmail.Service, error) {
			return newTestGmailService(ctx, t, func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"draft","message":{"id":"message"}}`))
			})
		}
	})
	t.Cleanup(restore)
	cmd := &GmailSendCmd{
		ApprovalFlags: ApprovalFlags{ApprovalTokenFile: approval.File},
		Account:       account,
		To:            "recipient@example.com",
		Subject:       "Report",
	}
	stderr := captureStderr(t, func() {
		if err := cmd.Run(context.Background(), &RootFlags{AuditLog: filepath.Join(t.TempDir(), "audit.log")}); err == nil {
			t.Error("expected an audit error")
		}
	})
	assertErrorCode(t, stderr, "audit_error")
	_ = captureStdout(t, func() {
		if err := cmd.Run(context.Background(), &RootFlags{}); err != nil {
			t.Fatal(err)
		}
	})
	stderr = captureStderr(t, func() {
		if err := cmd.Run(context.Background(), &RootFlags{}); output.ExitCode(err) != output.ExitCodePermission {
			t.Errorf("used approval token must be refused: %v", err)
		}
	})
	assertErrorCode(t, stderr, "approval_required")
	if got := requests.Load(); got != 1 {
		t.Fatalf("one approval must permit one draft, got %d requests", got)
	}
}

func TestAuthMutationsRespectActionAllowlist(t *testing.T) {
	setupFileKeyring(t)
	const account = "owner@example.com"
	store := openTestStore(t)
	if err := store.SetToken(account, secrets.Token{RefreshToken: "test-refresh"}); err != nil {
		t.Fatal(err)
	}
	if err := config.WritePolicy(config.PolicyFile{AllowedActions: []string{"gmail.search"}}); err != nil {
		t.Fatal(err)
	}
	stubRevoke(t, func(context.Context, string) error {
		t.Error("a denied command must not contact the provider")
		return errors.New("unexpected revoke")
	})
	for _, cmd := range []interface {
		Run(context.Context, *RootFlags) error
	}{
		&AuthEmergencyRevokeCmd{Account: account}, &AuthRemoveCmd{Account: account},
	} {
		stderr := captureStderr(t, func() {
			if err := cmd.Run(context.Background(), &RootFlags{}); output.ExitCode(err) != output.ExitCodePermission {
				t.Errorf("%T: want exit code 4 for a denied action, got %v", cmd, err)
			}
		})
		assertErrorCode(t, stderr, "policy_denied")
	}
	if _, err := store.GetToken(account); err != nil {
		t.Fatalf("denied actions changed the stored token: %v", err)
	}
	policy, err := config.ReadPolicy()
	if err != nil || len(policy.BlockedAccounts) != 0 {
		t.Fatalf("denied actions changed account blocks: %+v (%v)", policy, err)
	}
}

func TestAuthDryRunPreservesCredentialsAndSkipsOAuth(t *testing.T) {
	setupFileKeyring(t)
	const account = "owner@example.com"
	store := openTestStore(t)
	if err := store.SetToken(account, secrets.Token{RefreshToken: "test-refresh"}); err != nil {
		t.Fatal(err)
	}
	unexpected := errors.New("dry run entered OAuth")
	restore := setCommandDepsForTest(func(d *commandDeps) {
		d.authStep1 = func(context.Context, config.ClientCredentials, googleauth.AuthorizeOptions) (googleauth.Step1Result, error) {
			return googleauth.Step1Result{}, unexpected
		}
		d.authStep2 = func(context.Context, config.ClientCredentials, googleauth.AuthorizeOptions, string) (googleauth.Step2Result, error) {
			return googleauth.Step2Result{}, unexpected
		}
	})
	t.Cleanup(restore)
	for _, cmd := range []interface {
		Run(context.Context, *RootFlags) error
	}{
		&AuthRemoveCmd{Account: account},
		&AuthLoginCmd{Account: account, Services: "gmail"},
		&AuthLoginCmd{Account: account, Services: "gmail", AuthURL: "http://127.0.0.1:1234/oauth2/callback"},
	} {
		stdout := captureStdout(t, func() {
			if err := cmd.Run(context.Background(), &RootFlags{DryRun: true}); err != nil {
				t.Errorf("%T preview: %v", cmd, err)
			}
		})
		var preview struct {
			DryRun bool `json:"dry_run"`
		}
		if err := json.Unmarshal([]byte(stdout), &preview); err != nil || !preview.DryRun {
			t.Errorf("%T must return preview JSON, got %s (%v)", cmd, stdout, err)
		}
	}
	if _, err := store.GetToken(account); err != nil {
		t.Fatalf("preview changed the stored token: %v", err)
	}
}

func TestEmergencyRevocationsSharePolicyAcrossProcesses(t *testing.T) {
	const childAccountEnv = "GOG_LITE_TEST_POLICY_CHILD_ACCOUNT"
	const childBlockedEnv = "GOG_LITE_TEST_POLICY_CHILD_BLOCKED"
	if account := os.Getenv(childAccountEnv); account != "" {
		wantCode := "remote_revoke_failed"
		if os.Getenv(childBlockedEnv) == "1" {
			setLockAcquireTimeout(t, 100*time.Millisecond)
			wantCode = "policy_error"
		}
		stubRevoke(t, func(context.Context, string) error { return errors.New("test transport failure") })
		stderr := captureStderr(t, func() {
			_ = (&AuthEmergencyRevokeCmd{Account: account}).Run(context.Background(), &RootFlags{})
		})
		assertErrorCode(t, stderr, wantCode)
		return
	}

	setupFileKeyring(t)
	store := openTestStore(t)
	const first, second = "first@example.com", "second@example.com"
	for _, account := range []string{first, second} {
		if err := store.SetToken(account, secrets.Token{RefreshToken: "test-refresh"}); err != nil {
			t.Fatal(err)
		}
	}
	path, err := config.PolicyPath()
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	newChild := func() *exec.Cmd {
		child := exec.CommandContext(ctx, exe, "-test.run=^TestEmergencyRevocationsSharePolicyAcrossProcesses$")
		child.Env = append(os.Environ(), childAccountEnv+"="+second)
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		return child
	}
	if err := withFileLock(path, func() error {
		child := newChild()
		child.Env = append(child.Env, childBlockedEnv+"=1")
		return child.Run()
	}); err != nil {
		t.Fatal(err)
	}
	policy, err := config.ReadPolicy()
	if err != nil || len(policy.BlockedAccounts) != 0 {
		t.Fatalf("policy changed while its lock was held: %v (%v)", policy.BlockedAccounts, err)
	}
	child := newChild()
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	stubRevoke(t, func(context.Context, string) error { return errors.New("test transport failure") })
	stderr := captureStderr(t, func() {
		_ = (&AuthEmergencyRevokeCmd{Account: first}).Run(context.Background(), &RootFlags{})
	})
	assertErrorCode(t, stderr, "remote_revoke_failed")
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	policy, err = config.ReadPolicy()
	if err != nil || !slices.Equal(policy.BlockedAccounts, []string{first, second}) {
		t.Fatalf("want both account blocks, got %v (%v)", policy.BlockedAccounts, err)
	}
}
