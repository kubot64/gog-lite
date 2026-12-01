package cmd

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kubot64/gog-lite/internal/config"
	"github.com/kubot64/gog-lite/internal/output"
)

const (
	approvalTokenEntropyBytes = 24
	// approvalTokenMaxAttempts bounds redraws when URL-safe base64 starts with
	// '-'. Kong treats a space-separated argument that starts with '-' as a flag.
	approvalTokenMaxAttempts = 8
)

type approvalTokenState struct {
	Token     string `json:"token"`
	Account   string `json:"account"`
	Action    string `json:"action"`
	ExpiresAt string `json:"expires_at"`
	Used      bool   `json:"used"`
}

type ApprovalFlags struct {
	ApprovalToken     string `name:"approval-token" help:"One-time approval token for this action."`
	ApprovalTokenFile string `name:"approval-token-file" help:"Path to a file containing the approval token."`
}

func configuredApprovalRequired(action string) (bool, error) {
	required, err := actionRequiresApproval(action)
	if err != nil {
		return false, output.WriteError(output.ExitCodeError, "policy_error", err.Error())
	}
	return required, nil
}

func (f ApprovalFlags) consumeIfRequired(required bool, account, action string) error {
	if !required {
		return nil
	}
	token, err := resolveApprovalTokenInput(f.ApprovalToken, f.ApprovalTokenFile)
	if err == nil {
		err = consumeApprovalToken(account, action, token)
	}
	if err != nil {
		return output.WriteError(output.ExitCodePermission, "approval_required", err.Error())
	}
	return nil
}

func redactApprovalToken(token string) string {
	token = strings.TrimSpace(token)
	if len(token) <= 8 {
		return strings.Repeat("*", len(token))
	}

	return token[:4] + "..." + token[len(token)-4:]
}

func issueApprovalToken(account, action string, ttl time.Duration) (string, string, error) {
	if ttl <= 0 {
		return "", "", fmt.Errorf("ttl must be positive")
	}

	account = normalizeEmail(account)
	action = strings.ToLower(strings.TrimSpace(action))
	if account == "" || action == "" {
		return "", "", fmt.Errorf("account and action are required")
	}

	token, err := randomToken()
	if err != nil {
		return "", "", err
	}
	expiresAt := time.Now().UTC().Add(ttl)

	st := approvalTokenState{
		Token:     token,
		Account:   account,
		Action:    action,
		ExpiresAt: expiresAt.Format(time.RFC3339),
	}

	path, err := approvalTokenPath(token)
	if err != nil {
		return "", "", err
	}
	if err := rejectApprovalTokenSymlink(path); err != nil {
		return "", "", err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", "", fmt.Errorf("ensure approvals dir: %w", err)
	}

	if err := writeApprovalTokenState(path, st); err != nil {
		return "", "", fmt.Errorf("write approval token: %w", err)
	}

	return token, st.ExpiresAt, nil
}

func consumeApprovalToken(account, action, token string) error {
	account = normalizeEmail(account)
	action = strings.ToLower(strings.TrimSpace(action))
	token = strings.TrimSpace(token)
	if account == "" || action == "" || token == "" {
		return fmt.Errorf("approval token, account, and action are required")
	}

	path, err := approvalTokenPath(token)
	if err != nil {
		return err
	}
	if err := rejectApprovalTokenSymlink(path); err != nil {
		return err
	}

	return withFileLock(path, func() error {
		if err := rejectApprovalTokenSymlink(path); err != nil {
			return err
		}

		b, err := os.ReadFile(path) //nolint:gosec
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("approval token not found")
			}

			return fmt.Errorf("read approval token: %w", err)
		}

		var st approvalTokenState
		if err := json.Unmarshal(b, &st); err != nil {
			return fmt.Errorf("decode approval token: %w", err)
		}

		if st.Used {
			return fmt.Errorf("approval token already used")
		}
		if st.Account != account || canonicalApprovalAction(st.Action) != canonicalApprovalAction(action) {
			return fmt.Errorf("approval token does not match account/action")
		}

		exp, err := time.Parse(time.RFC3339, st.ExpiresAt)
		if err != nil || time.Now().UTC().After(exp) {
			return fmt.Errorf("approval token expired")
		}

		st.Used = true
		out, err := json.Marshal(st)
		if err != nil {
			return fmt.Errorf("encode approval token: %w", err)
		}
		if err := writeApprovalTokenBytes(path, out); err != nil {
			return fmt.Errorf("mark approval token used: %w", err)
		}

		removeIssuedApprovalTokenFile(token)

		return nil
	})
}

func resolveApprovalTokenInput(token, tokenFile string) (string, error) {
	token = strings.TrimSpace(token)
	tokenFile = strings.TrimSpace(tokenFile)

	switch {
	case token != "" && tokenFile != "":
		return "", fmt.Errorf("approval token and approval token file are mutually exclusive")
	case tokenFile != "":
		b, err := os.ReadFile(tokenFile) //nolint:gosec
		if err != nil {
			return "", fmt.Errorf("read approval token file: %w", err)
		}

		token = strings.TrimSpace(string(b))
	case token == "":
		return "", fmt.Errorf("approval token is required")
	}

	if err := validateApprovalToken(token); err != nil {
		return "", err
	}

	return token, nil
}

func approvalTokenPath(token string) (string, error) {
	token = strings.TrimSpace(token)
	if err := validateApprovalToken(token); err != nil {
		return "", err
	}

	dir, err := config.EnsureDir()
	if err != nil {
		return "", fmt.Errorf("resolve config dir: %w", err)
	}

	approvalsDir := filepath.Join(dir, "approvals")
	baseAbs, err := filepath.Abs(approvalsDir)
	if err != nil {
		return "", fmt.Errorf("resolve approvals dir: %w", err)
	}

	// The filename is a hash so a directory listing does not reveal the token.
	candidate := filepath.Join(baseAbs, approvalTokenFilename(token))
	candidateAbs, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve approval token path: %w", err)
	}

	prefix := baseAbs + string(os.PathSeparator)
	if !strings.HasPrefix(candidateAbs, prefix) {
		return "", fmt.Errorf("invalid approval token path")
	}

	return candidateAbs, nil
}

func approvalTokenFilename(token string) string {
	sum := sha256.Sum256([]byte(token))

	return hex.EncodeToString(sum[:]) + ".json"
}

func approvalTokenIssuedDir() (string, error) {
	dir, err := config.EnsureDir()
	if err != nil {
		return "", fmt.Errorf("resolve config dir: %w", err)
	}

	issuedDir := filepath.Join(dir, "approvals", "issued")
	if err := os.MkdirAll(issuedDir, 0o700); err != nil {
		return "", fmt.Errorf("ensure issued approvals dir: %w", err)
	}

	return issuedDir, nil
}

// issuedApprovalTokenFilename uses the same hash as the state file, so cleanup
// can find a token's issued file without trusting a user-supplied path.
func issuedApprovalTokenFilename(token string) string {
	return strings.TrimSuffix(approvalTokenFilename(token), ".json") + issuedApprovalTokenExt
}

const issuedApprovalTokenExt = ".token"

// removeIssuedApprovalTokenFile deletes the issued file for token, if any.
// It is best-effort: a used token cannot be replayed even if the file stays.
func removeIssuedApprovalTokenFile(token string) {
	dir, err := approvalTokenIssuedDir()
	if err != nil {
		return
	}

	path := filepath.Join(dir, issuedApprovalTokenFilename(token))
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}

	_ = os.Remove(path)
}

// sweepIssuedApprovalTokenFiles deletes issued files whose token is used,
// expired, or has no state. Files it did not create are left alone.
func sweepIssuedApprovalTokenFiles(now time.Time) {
	dir, err := approvalTokenIssuedDir()
	if err != nil {
		return
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		name := entry.Name()
		hash, ok := strings.CutSuffix(name, issuedApprovalTokenExt)
		if !ok || !entry.Type().IsRegular() || !isSHA256Hex(hash) {
			continue
		}

		if !issuedApprovalTokenStale(filepath.Join(filepath.Dir(dir), hash+".json"), now) {
			continue
		}

		_ = os.Remove(filepath.Join(dir, name))
	}
}

func issuedApprovalTokenStale(statePath string, now time.Time) bool {
	b, err := os.ReadFile(statePath) //nolint:gosec
	if err != nil {
		return os.IsNotExist(err)
	}

	var st approvalTokenState
	if err := json.Unmarshal(b, &st); err != nil {
		return false
	}
	if st.Used {
		return true
	}

	exp, err := time.Parse(time.RFC3339, st.ExpiresAt)

	return err == nil && now.After(exp)
}

func isSHA256Hex(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)

	return err == nil && strings.ToLower(s) == s
}

func writeIssuedApprovalTokenFile(token string) (string, error) {
	dir, err := approvalTokenIssuedDir()
	if err != nil {
		return "", err
	}

	finalPath := filepath.Join(dir, issuedApprovalTokenFilename(token))
	if err := rejectApprovalTokenSymlink(finalPath); err != nil {
		return "", err
	}

	tmp, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return "", fmt.Errorf("create issued approval token file: %w", err)
	}

	path := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(path)
		}
	}()

	if _, err := tmp.WriteString(token + "\n"); err != nil {
		return "", fmt.Errorf("write issued approval token file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return "", fmt.Errorf("chmod issued approval token file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return "", fmt.Errorf("sync issued approval token file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close issued approval token file: %w", err)
	}
	if err := os.Rename(path, finalPath); err != nil {
		return "", fmt.Errorf("rename issued approval token file: %w", err)
	}

	cleanup = false

	return finalPath, nil
}

func randomToken() (string, error) {
	return randomTokenFrom(rand.Reader)
}

// randomTokenFrom draws until the token does not start with '-'. Tokens that
// already exist, including ones that start with '-', stay valid.
func randomTokenFrom(r io.Reader) (string, error) {
	for attempt := 0; attempt < approvalTokenMaxAttempts; attempt++ {
		b := make([]byte, approvalTokenEntropyBytes)
		if _, err := io.ReadFull(r, b); err != nil {
			return "", fmt.Errorf("generate approval token: %w", err)
		}

		token := base64.RawURLEncoding.EncodeToString(b)
		if !strings.HasPrefix(token, "-") {
			return token, nil
		}
	}

	return "", fmt.Errorf("generate approval token: token must not start with '-'")
}

func validateApprovalToken(token string) error {
	if token == "" {
		return fmt.Errorf("approval token is required")
	}

	for _, r := range token {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_':
		default:
			return fmt.Errorf("approval token has invalid format")
		}
	}

	return nil
}

func rejectApprovalTokenSymlink(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		return fmt.Errorf("stat approval token: %w", err)
	}

	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("approval token file must not be a symlink")
	}

	return nil
}

func writeApprovalTokenState(path string, st approvalTokenState) error {
	out, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("encode approval token: %w", err)
	}

	return writeApprovalTokenBytes(path, out)
}

func writeApprovalTokenBytes(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".approval-token-*")
	if err != nil {
		return fmt.Errorf("create temp approval token: %w", err)
	}

	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write temp approval token: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod temp approval token: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp approval token: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp approval token: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("commit approval token: %w", err)
	}

	cleanup = false

	return nil
}
