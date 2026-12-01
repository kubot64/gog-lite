package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/99designs/keyring"

	"github.com/kubot64/gog-lite/internal/config"
	"github.com/kubot64/gog-lite/internal/googleauth"
	"github.com/kubot64/gog-lite/internal/output"
	"github.com/kubot64/gog-lite/internal/secrets"
)

// AuthCmd groups auth subcommands.
type AuthCmd struct {
	Login           AuthLoginCmd           `cmd:"" help:"Authenticate a Google account (2-step headless flow). On Linux and macOS, step 1 reuses a saved auth URL only while this program still serves the callback port. On Windows the port is not held; copy the address-bar URL, and a saved URL is reused only while that port is free."`
	List            AuthListCmd            `cmd:"" help:"List authenticated accounts."`
	Remove          AuthRemoveCmd          `cmd:"" help:"Remove a stored account token."`
	Preflight       AuthPreflightCmd       `cmd:"" help:"Check readiness for AI-agent operations."`
	ApprovalToken   AuthApprovalTokenCmd   `cmd:"" help:"Issue one-time approval token for dangerous actions."`
	EmergencyRevoke AuthEmergencyRevokeCmd `cmd:"" help:"Revoke the Google refresh token and block the account. Delete the local token only when revoke is confirmed. An address already in blocked_accounts is not added again."`
}

// AuthLoginCmd implements the 2-step headless OAuth flow.
//
// Step 1 (no --auth-url):  prints {"auth_url": "..."}
// Step 2 (--auth-url set): exchanges code, stores token, prints {"stored": true, ...}
type AuthLoginCmd struct {
	Account      string `name:"account" required:"" short:"a" help:"Google account email."`
	Services     string `name:"services" default:"gmail,calendar,docs" help:"Comma-separated services to authorize (gmail, calendar, docs, drive, sheets, slides)."`
	AuthURL      string `name:"auth-url" help:"Redirect URL from browser (step 2)."`
	ForceConsent bool   `name:"force-consent" help:"Force Google consent screen (re-requests refresh token)."`
}

func (c *AuthLoginCmd) Run(ctx context.Context, root *RootFlags) error {
	account := normalizeEmail(c.Account)
	if err := enforceActionPolicy(account, "auth.login"); err != nil {
		return output.WriteError(output.ExitCodePermission, "policy_denied", err.Error())
	}
	services, err := parseServices(c.Services)
	if err != nil {
		return output.WriteError(output.ExitCodeError, "invalid_services", err.Error())
	}

	scopes, err := googleauth.ScopesForServices(services)
	if err != nil {
		return output.WriteError(output.ExitCodeError, "scope_error", err.Error())
	}
	serviceNames := make([]string, 0, len(services))
	for _, svc := range services {
		serviceNames = append(serviceNames, string(svc))
	}
	exchanging := strings.TrimSpace(c.AuthURL) != ""
	audit := auditEntry{Action: "auth.login", Account: account, Target: strings.Join(serviceNames, ","), DryRun: root.DryRun}
	if root.DryRun {
		if err := appendAuditLog(root.AuditLog, audit); err != nil {
			return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
		}
		return output.WriteJSON(os.Stdout, newDryRunPayload("auth.login", map[string]any{
			"account":       account,
			"services":      serviceNames,
			"force_consent": c.ForceConsent,
		}, dryRunPayloadOptions{WouldCallAPI: exchanging}))
	}

	deps := currentCommandDeps()
	creds, err := deps.readCredentials()
	if err != nil {
		var credsMissing *config.CredentialsMissingError
		if errors.As(err, &credsMissing) {
			return output.WriteError(output.ExitCodeError, "credentials_missing", err.Error())
		}

		return output.WriteError(output.ExitCodeError, "credentials_error", err.Error())
	}

	opts := googleauth.AuthorizeOptions{
		Scopes:       scopes,
		ForceConsent: c.ForceConsent,
	}

	// Step 2: exchange code for token.
	if exchanging {
		if err := appendAuditLog(root.AuditLog, audit); err != nil {
			return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
		}
		result, err := deps.authStep2(ctx, creds, opts, c.AuthURL)
		if err != nil {
			return output.WriteError(output.ExitCodeError, "auth_exchange_error", authExchangeErrorMessage(err))
		}
		tokenEmail := normalizeEmail(result.Email)
		if tokenEmail == "" || tokenEmail != account {
			return output.WriteError(
				output.ExitCodeError,
				"account_mismatch",
				fmt.Sprintf("--account %q does not match authorized account %q", c.Account, result.Email),
			)
		}

		store, err := secrets.OpenDefault()
		if err != nil {
			return output.WriteError(output.ExitCodeError, "keyring_error", err.Error())
		}

		tok := secrets.Token{
			Email:        account,
			Services:     serviceNames,
			Scopes:       scopes,
			RefreshToken: result.RefreshToken,
		}

		if err := store.SetToken(account, tok); err != nil {
			return output.WriteError(output.ExitCodeError, "store_token_error", err.Error())
		}
		return output.WriteJSON(os.Stdout, map[string]any{
			"stored":   true,
			"email":    account,
			"services": serviceNames,
		})
	}

	// Step 1: generate auth URL.
	step1, err := deps.authStep1(ctx, creds, opts)
	if err != nil {
		return output.WriteError(output.ExitCodeError, "auth_url_error", err.Error())
	}

	return output.WriteJSON(os.Stdout, map[string]any{
		"auth_url":  step1.AuthURL,
		"next_step": step1.NextStep,
	})
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// AuthListCmd lists all authenticated accounts.
type AuthListCmd struct{}

func (c *AuthListCmd) Run(_ context.Context, _ *RootFlags) error {
	store, err := secrets.OpenDefault()
	if err != nil {
		return output.WriteError(output.ExitCodeError, "keyring_error", err.Error())
	}

	tokens, err := store.ListTokens()
	if err != nil {
		return output.WriteError(output.ExitCodeError, "list_error", err.Error())
	}

	type accountInfo struct {
		Email     string   `json:"email"`
		Services  []string `json:"services,omitempty"`
		CreatedAt string   `json:"created_at,omitempty"`
	}

	accounts := make([]accountInfo, 0, len(tokens))
	for _, tok := range tokens {
		ai := accountInfo{
			Email:    tok.Email,
			Services: tok.Services,
		}
		if !tok.CreatedAt.IsZero() {
			ai.CreatedAt = tok.CreatedAt.Format("2006-01-02T15:04:05Z")
		}
		accounts = append(accounts, ai)
	}

	return output.WriteJSON(os.Stdout, map[string]any{
		"accounts": accounts,
	})
}

// AuthRemoveCmd removes a stored account token.
type AuthRemoveCmd struct {
	Account string `name:"account" required:"" short:"a" help:"Google account email to remove."`
}

func (c *AuthRemoveCmd) Run(_ context.Context, root *RootFlags) error {
	if err := enforceActionAllowlist("auth.remove"); err != nil {
		return output.WriteError(output.ExitCodePermission, "policy_denied", err.Error())
	}
	account := normalizeEmail(c.Account)
	if err := appendAuditLog(root.AuditLog, auditEntry{Action: "auth.remove", Account: account, DryRun: root.DryRun}); err != nil {
		return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
	}
	if root.DryRun {
		return output.WriteJSON(os.Stdout, newDryRunPayload("auth.remove", map[string]any{"account": account}, dryRunPayloadOptions{}))
	}

	store, err := secrets.OpenDefault()
	if err != nil {
		return output.WriteError(output.ExitCodeError, "keyring_error", err.Error())
	}

	if err := store.DeleteToken(c.Account); err != nil {
		return output.WriteError(output.ExitCodeError, "remove_error", err.Error())
	}
	return output.WriteJSON(os.Stdout, map[string]any{
		"removed": true,
		"email":   c.Account,
	})
}

type AuthPreflightCmd struct {
	Account        string `name:"account" required:"" short:"a" help:"Google account email."`
	RequireActions string `name:"require-actions" help:"Comma-separated action IDs to verify (e.g. gmail.send,calendar.create)."`
}

func (c *AuthPreflightCmd) Run(_ context.Context, _ *RootFlags) error {
	account := normalizeEmail(c.Account)
	required := splitCSV(c.RequireActions)

	type checkResult struct {
		Name    string `json:"name"`
		OK      bool   `json:"ok"`
		Message string `json:"message,omitempty"`
	}

	checks := make([]checkResult, 0, 4+len(required))
	ready := true

	if _, err := config.ReadCredentials(); err != nil {
		ready = false
		checks = append(checks, checkResult{Name: "credentials", OK: false, Message: err.Error()})
	} else {
		checks = append(checks, checkResult{Name: "credentials", OK: true})
	}

	store, err := secrets.OpenDefault()
	if err != nil {
		ready = false
		checks = append(checks, checkResult{Name: "keyring", OK: false, Message: err.Error()})
	} else {
		checks = append(checks, checkResult{Name: "keyring", OK: true})
		if _, err := store.GetToken(account); err != nil {
			ready = false
			checks = append(checks, checkResult{Name: "token", OK: false, Message: err.Error()})
		} else {
			checks = append(checks, checkResult{Name: "token", OK: true})
		}
	}

	for _, action := range required {
		if err := enforceActionPolicy(account, action); err != nil {
			ready = false
			checks = append(checks, checkResult{Name: "policy:" + action, OK: false, Message: err.Error()})
		} else {
			checks = append(checks, checkResult{Name: "policy:" + action, OK: true})
		}
	}

	return output.WriteJSON(os.Stdout, map[string]any{
		"ready":  ready,
		"email":  account,
		"checks": checks,
	})
}

type AuthApprovalTokenCmd struct {
	Account     string `name:"account" required:"" short:"a" help:"Google account email."`
	Action      string `name:"action" required:"" help:"Action ID (e.g. docs.write.replace)."`
	TTL         string `name:"ttl" default:"10m" help:"Token TTL duration (e.g. 5m, 15m, 1h)."`
	RevealToken bool   `name:"reveal-token" help:"Include the full approval token in stdout JSON (less safe)."`
}

func (c *AuthApprovalTokenCmd) Run(_ context.Context, root *RootFlags) error {
	account := normalizeEmail(c.Account)
	action := strings.ToLower(strings.TrimSpace(c.Action))
	if action == "" {
		return output.WriteError(output.ExitCodeError, "invalid_action", "action is required")
	}

	if err := enforceActionPolicy(account, "auth.approval_token"); err != nil {
		return output.WriteError(output.ExitCodePermission, "policy_denied", err.Error())
	}
	if err := enforceActionPolicy(account, canonicalApprovalAction(action)); err != nil {
		return output.WriteError(output.ExitCodePermission, "policy_denied", err.Error())
	}

	required, err := actionRequiresApproval(action)
	if err != nil {
		return output.WriteError(output.ExitCodeError, "policy_error", err.Error())
	}
	if !required {
		return output.WriteError(output.ExitCodeError, "approval_not_required",
			fmt.Sprintf("action %q does not require approval token", action))
	}

	ttl, err := time.ParseDuration(c.TTL)
	if err != nil {
		return output.WriteError(output.ExitCodeError, "invalid_ttl", fmt.Sprintf("parse ttl: %v", err))
	}

	if root.DryRun {
		if err := appendAuditLog(root.AuditLog, auditEntry{
			Action:  "auth.approval_token",
			Account: account,
			Target:  action,
			DryRun:  true,
		}); err != nil {
			return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
		}

		return output.WriteJSON(os.Stdout, newDryRunPayload("auth.approval_token", map[string]any{
			"account": account,
			"action":  action,
			"ttl":     c.TTL,
		}, dryRunPayloadOptions{WouldCallAPI: false}))
	}

	if err := appendAuditLog(root.AuditLog, auditEntry{
		Action:  "auth.approval_token",
		Account: account,
		Target:  action,
		DryRun:  false,
	}); err != nil {
		return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
	}
	sweepIssuedApprovalTokenFiles(time.Now().UTC())

	token, expiresAt, err := issueApprovalToken(account, action, ttl)
	if err != nil {
		return output.WriteError(output.ExitCodeError, "approval_token_error", err.Error())
	}
	tokenFile, err := writeIssuedApprovalTokenFile(token)
	if err != nil {
		return output.WriteError(output.ExitCodeError, "approval_token_error", err.Error())
	}

	payload := map[string]any{
		"issued":         true,
		"account":        account,
		"action":         action,
		"token_redacted": redactApprovalToken(token),
		"token_file":     tokenFile,
		"expires_at":     expiresAt,
	}
	if c.RevealToken {
		payload["token"] = token
	}

	return output.WriteJSON(os.Stdout, payload)
}

type AuthEmergencyRevokeCmd struct {
	Account string `name:"account" required:"" short:"a" help:"Google account email to revoke and block."`
}

// revokeRefreshToken posts the refresh token to Google. Tests replace it.
var revokeRefreshToken = googleauth.RevokeRefreshToken

func (c *AuthEmergencyRevokeCmd) Run(ctx context.Context, root *RootFlags) error {
	if err := enforceActionAllowlist("auth.emergency_revoke"); err != nil {
		return output.WriteError(output.ExitCodePermission, "policy_denied", err.Error())
	}
	account := normalizeEmail(c.Account)
	if err := appendAuditLog(root.AuditLog, auditEntry{Action: "auth.emergency_revoke", Account: account, DryRun: root.DryRun}); err != nil {
		return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
	}
	if root.DryRun {
		return output.WriteJSON(os.Stdout, map[string]any{
			"dry_run": true,
			"action":  "auth.emergency_revoke",
			"params": map[string]any{
				"account": account,
			},
		})
	}

	store, err := secrets.OpenDefault()
	if err != nil {
		return output.WriteError(output.ExitCodeError, "keyring_error", err.Error())
	}

	tok, err := store.GetToken(account)
	if err != nil {
		if errors.Is(err, keyring.ErrKeyNotFound) {
			if err := blockAccount(account); err != nil {
				return err
			}
			return output.WriteError(
				output.ExitCodeNotFound,
				"remote_revoke_failed",
				"リモート失効に失敗した。保存された refresh token がない。ローカルではブロック済み",
			)
		}

		return output.WriteError(output.ExitCodeError, "keyring_error", err.Error())
	}

	err = revokeRefreshToken(ctx, tok.RefreshToken)
	switch {
	case err == nil:
		return finishEmergencyRevoke(store, account, false)
	case errors.Is(err, googleauth.ErrAlreadyRevoked):
		return finishEmergencyRevoke(store, account, true)
	default:
		// Revoke was not confirmed (transport error, 5xx, or a refusal other than
		// invalid_token). Block locally anyway and keep the refresh token for retry.
		if blockErr := blockAccount(account); blockErr != nil {
			return blockErr
		}
		return output.WriteError(
			output.ExitCodeError,
			"remote_revoke_failed",
			fmt.Sprintf("リモート失効に失敗した。ローカルではブロック済み。トークンは残っているので再実行する: %s", err.Error()),
		)
	}
}

func finishEmergencyRevoke(store *secrets.Store, account string, alreadyRevoked bool) error {
	if err := blockAccount(account); err != nil {
		return err
	}
	if err := store.DeleteToken(account); err != nil {
		return output.WriteError(output.ExitCodeError, "remove_error", err.Error())
	}
	return output.WriteJSON(os.Stdout, map[string]any{
		"revoked":         true,
		"already_revoked": alreadyRevoked,
		"blocked":         true,
		"email":           account,
	})
}

func blockAccount(account string) error {
	account = normalizeEmail(account)
	if _, err := config.EnsureDir(); err != nil {
		return output.WriteError(output.ExitCodeError, "policy_error", err.Error())
	}
	path, err := config.PolicyPath()
	if err != nil {
		return output.WriteError(output.ExitCodeError, "policy_error", err.Error())
	}
	if err := withFileLock(path, func() error {
		p, err := config.ReadPolicy()
		if err != nil {
			return err
		}
		if slices.Contains(p.BlockedAccounts, account) {
			return nil
		}
		return config.UpdatePolicy(func(p *config.PolicyFile) error {
			p.BlockedAccounts = append(p.BlockedAccounts, account)
			return nil
		})
	}); err != nil {
		return output.WriteError(output.ExitCodeError, "policy_error", err.Error())
	}
	return nil
}

// parseServices parses a comma-separated list of service names.
func parseServices(csv string) ([]googleauth.Service, error) {
	parts := strings.Split(csv, ",")
	out := make([]googleauth.Service, 0, len(parts))

	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}

		svc, err := googleauth.ParseService(p)
		if err != nil {
			return nil, fmt.Errorf("unknown service %q", p)
		}

		out = append(out, svc)
	}

	if len(out) == 0 {
		return nil, fmt.Errorf("no services specified")
	}

	return out, nil
}

func splitCSV(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}

	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" {
			out = append(out, p)
		}
	}

	return out
}
