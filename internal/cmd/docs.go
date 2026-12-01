package cmd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"google.golang.org/api/docs/v1"

	"github.com/kubot64/gog-lite/internal/config"
	"github.com/kubot64/gog-lite/internal/googleapi"
	"github.com/kubot64/gog-lite/internal/output"
)

// DocsCmd groups Docs subcommands.
type DocsCmd struct {
	Info        DocsInfoCmd        `cmd:"" help:"Get document metadata."`
	Cat         DocsCatCmd         `cmd:"" help:"Print document text content."`
	Create      DocsCreateCmd      `cmd:"" help:"Create a new document."`
	Export      DocsExportCmd      `cmd:"" help:"Export a document to PDF/DOCX/TXT."`
	Write       DocsWriteCmd       `cmd:"" help:"Write content to a document."`
	FindReplace DocsFindReplaceCmd `cmd:"" help:"Find and replace text in a document."`
}

// DocsInfoCmd gets document metadata.
type DocsInfoCmd struct {
	Account string `name:"account" required:"" short:"a" help:"Google account email."`
	DocID   string `name:"doc-id" required:"" help:"Google Docs document ID."`
}

func (c *DocsInfoCmd) Run(ctx context.Context, _ *RootFlags) error {
	if err := enforceActionPolicy(c.Account, "docs.info"); err != nil {
		return output.WriteError(output.ExitCodePermission, "policy_denied", err.Error())
	}

	svc, err := googleapi.NewDocsReadOnly(ctx, c.Account)
	if err != nil {
		return docsAuthError(err)
	}

	doc, err := svc.Documents.Get(c.DocID).Do()
	if err != nil {
		return writeGoogleAPIError("docs_info_error", err)
	}

	return output.WriteJSON(os.Stdout, map[string]any{
		"id":             doc.DocumentId,
		"title":          doc.Title,
		"revision_id":    doc.RevisionId,
		"document_style": doc.DocumentStyle,
	})
}

// DocsCatCmd prints document text content.
type DocsCatCmd struct {
	Account  string `name:"account" required:"" short:"a" help:"Google account email."`
	DocID    string `name:"doc-id" required:"" help:"Google Docs document ID."`
	MaxBytes int    `name:"max-bytes" default:"2000000" help:"Maximum bytes to return."`
}

func (c *DocsCatCmd) Run(ctx context.Context, _ *RootFlags) error {
	if err := enforceActionPolicy(c.Account, "docs.cat"); err != nil {
		return output.WriteError(output.ExitCodePermission, "policy_denied", err.Error())
	}

	if err := enforceRateLimit("docs.cat", 120, time.Minute); err != nil {
		return output.WriteError(output.ExitCodeError, "rate_limited", err.Error())
	}

	svc, err := googleapi.NewDocsReadOnly(ctx, c.Account)
	if err != nil {
		return docsAuthError(err)
	}

	doc, err := svc.Documents.Get(c.DocID).Do()
	if err != nil {
		return writeGoogleAPIError("docs_cat_error", err)
	}

	text, truncated := truncateText(docsPlainText(doc), c.MaxBytes)

	return output.WriteJSON(os.Stdout, map[string]any{
		"id":        doc.DocumentId,
		"title":     doc.Title,
		"content":   text,
		"truncated": truncated,
	})
}

func truncateText(text string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text, false
	}

	return text[:maxBytes], true
}

// DocsCreateCmd creates a new document.
type DocsCreateCmd struct {
	ApprovalFlags `embed:""`
	Account       string `name:"account" required:"" short:"a" help:"Google account email."`
	Title         string `name:"title" required:"" help:"Document title."`
	Content       string `name:"content" help:"Initial document content."`
	ContentStdin  bool   `name:"content-stdin" help:"Read initial content from stdin."`
}

func (c *DocsCreateCmd) Run(ctx context.Context, root *RootFlags) error {
	if err := enforceActionPolicy(c.Account, "docs.create"); err != nil {
		return output.WriteError(output.ExitCodePermission, "policy_denied", err.Error())
	}

	content := c.Content

	if c.ContentStdin {
		s, err := readStdinWithLimit(maxStdinBytes)
		if err != nil {
			return output.WriteError(output.ExitCodeError, "stdin_error", fmt.Sprintf("read stdin: %v", err))
		}

		content = s
	}

	dryRun := root.DryRun
	required, err := configuredApprovalRequired("docs.create")
	if err != nil {
		return err
	}

	if dryRun {
		if err := appendAuditLog(root.AuditLog, auditEntry{
			Action:  "docs.create",
			Account: normalizeEmail(c.Account),
			Target:  c.Title,
			DryRun:  true,
		}); err != nil {
			return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
		}
		return output.WriteJSON(os.Stdout, newDryRunPayload("docs.create", map[string]any{
			"account":        c.Account,
			"title":          c.Title,
			"content_length": len(content),
		}, dryRunPayloadOptions{RequiresApprovalToken: required, WouldCallAPI: true}))
	}

	if err := enforceWriteRateLimit("docs.create"); err != nil {
		return output.WriteError(output.ExitCodeError, "rate_limited", err.Error())
	}

	if err := appendAuditLog(root.AuditLog, auditEntry{
		Action:  "docs.create",
		Account: normalizeEmail(c.Account),
		DryRun:  false,
	}); err != nil {
		return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
	}

	if err := c.ApprovalFlags.consumeIfRequired(required, c.Account, "docs.create"); err != nil {
		return err
	}

	docSvc, err := currentCommandDeps().newDocsWriteService(ctx, c.Account)
	if err != nil {
		return docsAuthError(err)
	}

	doc := &docs.Document{Title: c.Title}

	created, err := docSvc.Documents.Create(doc).Do()
	if err != nil {
		return writeGoogleAPIError("docs_create_error", err)
	}

	// If initial content provided, insert it.
	if strings.TrimSpace(content) != "" {
		req := &docs.BatchUpdateDocumentRequest{
			Requests: []*docs.Request{
				{
					InsertText: &docs.InsertTextRequest{
						Text:     content,
						Location: &docs.Location{Index: 1},
					},
				},
			},
		}

		if _, err := docSvc.Documents.BatchUpdate(created.DocumentId, req).Do(); err != nil {
			return writeGoogleAPIError("docs_write_error", err)
		}
	}

	return output.WriteJSON(os.Stdout, map[string]any{
		"id":    created.DocumentId,
		"title": created.Title,
		"url":   fmt.Sprintf("https://docs.google.com/document/d/%s/edit", created.DocumentId),
	})
}

// DocsExportCmd exports a document to PDF, DOCX, TXT, ODT, or HTML.
type DocsExportCmd struct {
	ApprovalFlags `embed:""`
	Account       string `name:"account" required:"" short:"a" help:"Google account email."`
	DocID         string `name:"doc-id" required:"" help:"Google Docs document ID."`
	Format        string `name:"format" required:"" help:"Export format: pdf, docx, txt, odt, html."`
	Output        string `name:"output" required:"" help:"Output file path."`
	Overwrite     bool   `name:"overwrite" help:"Allow overwriting an existing output file (default: disabled)."`
}

var exportMIMETypes = map[string]string{
	"pdf":  "application/pdf",
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"txt":  "text/plain",
	"odt":  "application/vnd.oasis.opendocument.text",
	"html": "text/html",
}

func (c *DocsExportCmd) Run(ctx context.Context, root *RootFlags) error {
	if err := enforceActionPolicy(c.Account, "docs.export"); err != nil {
		return output.WriteError(output.ExitCodePermission, "policy_denied", err.Error())
	}
	if err := ensureWithinAllowedOutputDir(c.Output, root.AllowedOutputDir); err != nil {
		return output.WriteError(output.ExitCodePermission, "output_not_allowed", err.Error())
	}
	if err := ensureExportOutsideConfigDir(c.Output); err != nil {
		return output.WriteError(output.ExitCodePermission, "output_not_allowed", err.Error())
	}

	mimeType, ok := exportMIMETypes[strings.ToLower(c.Format)]
	if !ok {
		return output.WriteError(output.ExitCodeError, "invalid_format",
			fmt.Sprintf("unsupported format %q; use pdf, docx, txt, odt, or html", c.Format))
	}

	dryRun := root.DryRun
	if err := rejectOutputPathSymlinks(c.Output); err != nil {
		return output.WriteError(output.ExitCodeError, "output_not_allowed", err.Error())
	}
	required, err := configuredApprovalRequired("docs.export")
	if err != nil {
		return err
	}

	if dryRun {
		if err := appendAuditLog(root.AuditLog, auditEntry{
			Action:  "docs.export",
			Account: normalizeEmail(c.Account),
			Target:  c.Output,
			DryRun:  true,
		}); err != nil {
			return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
		}
		return output.WriteJSON(os.Stdout, newDryRunPayload("docs.export", map[string]any{
			"account":   c.Account,
			"doc_id":    c.DocID,
			"format":    c.Format,
			"output":    c.Output,
			"overwrite": c.Overwrite,
		}, dryRunPayloadOptions{RequiresApprovalToken: required, WouldCallAPI: true}))
	}

	if err := enforceWriteRateLimit("docs.export"); err != nil {
		return output.WriteError(output.ExitCodeError, "rate_limited", err.Error())
	}

	if err := appendAuditLog(root.AuditLog, auditEntry{
		Action:  "docs.export",
		Account: normalizeEmail(c.Account),
		Target:  c.Output,
		DryRun:  false,
	}); err != nil {
		return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
	}

	if err := c.ApprovalFlags.consumeIfRequired(required, c.Account, "docs.export"); err != nil {
		return err
	}

	driveSvc, err := currentCommandDeps().newDriveReadOnlyService(ctx, c.Account)
	if err != nil {
		return docsAuthError(err)
	}

	destination, name, err := openExportOutput(c.Output, root.AllowedOutputDir)
	if err != nil {
		return output.WriteError(output.ExitCodeError, "file_write_error", fmt.Sprintf("open output directory: %v", err))
	}
	defer destination.Close()

	resp, err := driveSvc.Files.Export(c.DocID, mimeType).Download()
	if err != nil {
		return writeGoogleAPIError("docs_export_error", err)
	}

	defer resp.Body.Close()

	written, err := writeFileAtomically(destination, name, resp.Body, c.Overwrite)
	if err != nil {
		return output.WriteError(output.ExitCodeError, "file_write_error", fmt.Sprintf("write output file: %v", err))
	}

	return output.WriteJSON(os.Stdout, map[string]any{
		"exported":      true,
		"doc_id":        c.DocID,
		"format":        c.Format,
		"output":        c.Output,
		"bytes_written": written,
	})
}

// DocsWriteCmd writes content to a document.
type DocsWriteCmd struct {
	Account           string `name:"account" required:"" short:"a" help:"Google account email."`
	DocID             string `name:"doc-id" required:"" help:"Google Docs document ID."`
	Content           string `name:"content" help:"Content to write."`
	ContentStdin      bool   `name:"content-stdin" help:"Read content from stdin."`
	Replace           bool   `name:"replace" help:"Replace all existing content."`
	ConfirmReplace    bool   `name:"confirm-replace" help:"Required confirmation flag when using --replace."`
	ApprovalToken     string `name:"approval-token" help:"One-time approval token for dangerous actions. Newly issued tokens do not start with '-'."`
	ApprovalTokenFile string `name:"approval-token-file" help:"Path to a file containing the approval token."`
}

func (c *DocsWriteCmd) Run(ctx context.Context, root *RootFlags) error {
	if err := enforceActionPolicy(c.Account, "docs.write"); err != nil {
		return output.WriteError(output.ExitCodePermission, "policy_denied", err.Error())
	}

	content := c.Content

	if c.ContentStdin {
		s, err := readStdinWithLimit(maxStdinBytes)
		if err != nil {
			return output.WriteError(output.ExitCodeError, "stdin_error", fmt.Sprintf("read stdin: %v", err))
		}

		content = s
	}

	dryRun := root.DryRun
	if !dryRun && c.Replace && !c.ConfirmReplace {
		return output.WriteError(output.ExitCodeError, "replace_requires_confirmation",
			"--replace requires --confirm-replace to reduce destructive mistakes")
	}

	approvalAction := "docs.write"
	required, err := configuredApprovalRequired(approvalAction)
	if err != nil {
		return err
	}
	if c.Replace {
		replaceRequired, err := configuredApprovalRequired("docs.write.replace")
		if err != nil {
			return err
		}
		if replaceRequired {
			required, approvalAction = true, "docs.write.replace"
		}
	}

	if dryRun {
		if err := appendAuditLog(root.AuditLog, auditEntry{
			Action:  "docs.write",
			Account: normalizeEmail(c.Account),
			Target:  c.DocID,
			DryRun:  true,
		}); err != nil {
			return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
		}
		return output.WriteJSON(os.Stdout, newDryRunPayload("docs.write", map[string]any{
			"account":         c.Account,
			"doc_id":          c.DocID,
			"content_length":  len(content),
			"replace":         c.Replace,
			"confirm_replace": c.ConfirmReplace,
		}, dryRunPayloadOptions{
			RequiresConfirmation:  c.Replace,
			RequiresApprovalToken: required,
			WouldCallAPI:          true,
		}))
	}

	if err := enforceWriteRateLimit("docs.write"); err != nil {
		return output.WriteError(output.ExitCodeError, "rate_limited", err.Error())
	}

	if err := appendAuditLog(root.AuditLog, auditEntry{
		Action:  "docs.write",
		Account: normalizeEmail(c.Account),
		Target:  c.DocID,
		DryRun:  false,
	}); err != nil {
		return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
	}

	approval := ApprovalFlags{ApprovalToken: c.ApprovalToken, ApprovalTokenFile: c.ApprovalTokenFile}
	if err := approval.consumeIfRequired(required, c.Account, approvalAction); err != nil {
		return err
	}

	docSvc, err := currentCommandDeps().newDocsWriteService(ctx, c.Account)
	if err != nil {
		return docsAuthError(err)
	}

	var requests []*docs.Request

	if c.Replace {
		// Get document length to delete all content.
		doc, err := docSvc.Documents.Get(c.DocID).Do()
		if err != nil {
			return writeGoogleAPIError("docs_get_error", err)
		}

		docLen := docBodyLength(doc)

		if docLen > 1 {
			requests = append(requests, &docs.Request{
				DeleteContentRange: &docs.DeleteContentRangeRequest{
					Range: &docs.Range{
						StartIndex: 1,
						EndIndex:   docLen,
					},
				},
			})
		}
	}

	if strings.TrimSpace(content) != "" {
		requests = append(requests, &docs.Request{
			InsertText: &docs.InsertTextRequest{
				Text:     content,
				Location: &docs.Location{Index: 1},
			},
		})
	}

	if len(requests) == 0 {
		return output.WriteJSON(os.Stdout, map[string]any{
			"written": false,
			"doc_id":  c.DocID,
			"reason":  "no content to write",
		})
	}

	if _, err := docSvc.Documents.BatchUpdate(c.DocID, &docs.BatchUpdateDocumentRequest{
		Requests: requests,
	}).Do(); err != nil {
		return writeGoogleAPIError("docs_write_error", err)
	}

	return output.WriteJSON(os.Stdout, map[string]any{
		"written": true,
		"doc_id":  c.DocID,
		"replace": c.Replace,
	})
}

// DocsFindReplaceCmd performs find-and-replace in a document.
type DocsFindReplaceCmd struct {
	Account            string `name:"account" required:"" short:"a" help:"Google account email."`
	DocID              string `name:"doc-id" required:"" help:"Google Docs document ID."`
	Find               string `name:"find" required:"" help:"Text to find."`
	Replace            string `name:"replace" required:"" help:"Replacement text."`
	MatchCase          bool   `name:"match-case" help:"Case-sensitive matching."`
	ConfirmFindReplace bool   `name:"confirm-find-replace" help:"Required confirmation flag for find-replace operations."`
	ApprovalToken      string `name:"approval-token" help:"One-time approval token for dangerous actions. Newly issued tokens do not start with '-'."`
	ApprovalTokenFile  string `name:"approval-token-file" help:"Path to a file containing the approval token."`
}

func (c *DocsFindReplaceCmd) Run(ctx context.Context, root *RootFlags) error {
	dryRun := root.DryRun
	if err := enforceActionPolicy(c.Account, "docs.find_replace"); err != nil {
		return output.WriteError(output.ExitCodePermission, "policy_denied", err.Error())
	}
	if !dryRun && !c.ConfirmFindReplace {
		return output.WriteError(output.ExitCodeError, "find_replace_requires_confirmation",
			"docs find-replace requires --confirm-find-replace")
	}

	if dryRun {
		required, err := actionRequiresApproval("docs.find_replace")
		if err != nil {
			return output.WriteError(output.ExitCodeError, "policy_error", err.Error())
		}
		if err := appendAuditLog(root.AuditLog, auditEntry{
			Action:  "docs.find_replace",
			Account: normalizeEmail(c.Account),
			Target:  c.DocID,
			DryRun:  true,
		}); err != nil {
			return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
		}
		return output.WriteJSON(os.Stdout, newDryRunPayload("docs.find_replace", map[string]any{
			"account":    c.Account,
			"doc_id":     c.DocID,
			"find":       c.Find,
			"replace":    c.Replace,
			"match_case": c.MatchCase,
		}, dryRunPayloadOptions{
			RequiresConfirmation:  true,
			RequiresApprovalToken: required,
			WouldCallAPI:          true,
		}))
	}

	if err := enforceWriteRateLimit("docs.find_replace"); err != nil {
		return output.WriteError(output.ExitCodeError, "rate_limited", err.Error())
	}

	if err := appendAuditLog(root.AuditLog, auditEntry{
		Action:  "docs.find_replace",
		Account: normalizeEmail(c.Account),
		Target:  c.DocID,
		DryRun:  false,
	}); err != nil {
		return output.WriteError(output.ExitCodeError, "audit_error", err.Error())
	}

	required, err := actionRequiresApproval("docs.find_replace")
	if err != nil {
		return output.WriteError(output.ExitCodeError, "policy_error", err.Error())
	}
	if required {
		token, err := resolveApprovalTokenInput(c.ApprovalToken, c.ApprovalTokenFile)
		if err != nil {
			return output.WriteError(output.ExitCodePermission, "approval_required", err.Error())
		}
		if err := consumeApprovalToken(c.Account, "docs.find_replace", token); err != nil {
			return output.WriteError(output.ExitCodePermission, "approval_required", err.Error())
		}
	}

	docSvc, err := currentCommandDeps().newDocsWriteService(ctx, c.Account)
	if err != nil {
		return docsAuthError(err)
	}

	req := &docs.BatchUpdateDocumentRequest{
		Requests: []*docs.Request{
			{
				ReplaceAllText: &docs.ReplaceAllTextRequest{
					ContainsText: &docs.SubstringMatchCriteria{
						Text:      c.Find,
						MatchCase: c.MatchCase,
					},
					ReplaceText: c.Replace,
				},
			},
		},
	}

	resp, err := docSvc.Documents.BatchUpdate(c.DocID, req).Do()
	if err != nil {
		return writeGoogleAPIError("docs_find_replace_error", err)
	}

	occurrences := int64(0)
	if resp != nil && len(resp.Replies) > 0 && resp.Replies[0].ReplaceAllText != nil {
		occurrences = resp.Replies[0].ReplaceAllText.OccurrencesChanged
	}

	return output.WriteJSON(os.Stdout, map[string]any{
		"replaced":    true,
		"doc_id":      c.DocID,
		"find":        c.Find,
		"replace":     c.Replace,
		"occurrences": occurrences,
	})
}

// docsPlainText extracts plain text from a Google Docs document.
func docsPlainText(doc *docs.Document) string {
	if doc.Body == nil {
		return ""
	}

	var sb strings.Builder

	for _, elem := range doc.Body.Content {
		if elem.Paragraph == nil {
			continue
		}

		for _, pe := range elem.Paragraph.Elements {
			if pe.TextRun != nil {
				sb.WriteString(pe.TextRun.Content)
			}
		}
	}

	return sb.String()
}

// docBodyLength returns the index of the last character in the document body.
func docBodyLength(doc *docs.Document) int64 {
	if doc.Body == nil || len(doc.Body.Content) == 0 {
		return 1
	}

	last := doc.Body.Content[len(doc.Body.Content)-1]

	return last.EndIndex
}

func openExportOutput(outputPath, allowedDir string) (*os.Root, string, error) {
	if strings.TrimSpace(outputPath) == "" {
		return nil, "", fmt.Errorf("output path is empty")
	}
	absolute, err := filepath.Abs(outputPath)
	if err != nil {
		return nil, "", fmt.Errorf("resolve output path: %w", err)
	}
	if err := rejectOutputPathSymlinks(absolute); err != nil {
		return nil, "", err
	}

	if allowedDir = strings.TrimSpace(allowedDir); allowedDir == "" {
		allowedDir = filepath.Dir(absolute)
	}
	anchor, err := resolvePathForContainment(allowedDir)
	if err != nil {
		return nil, "", fmt.Errorf("resolve allowed output dir: %w", err)
	}
	resolved, err := resolvePathForContainment(absolute)
	if err != nil {
		return nil, "", fmt.Errorf("resolve output path: %w", err)
	}
	name, err := filepath.Rel(anchor, resolved)
	if err != nil || !filepath.IsLocal(name) || name == "." {
		return nil, "", fmt.Errorf("output file must be under %s", anchor)
	}

	if err := os.MkdirAll(anchor, 0o700); err != nil {
		return nil, "", fmt.Errorf("ensure output dir: %w", err)
	}
	anchorInfo, err := os.Lstat(anchor)
	if err != nil || !anchorInfo.IsDir() {
		return nil, "", fmt.Errorf("allowed output directory is unavailable: %s", anchor)
	}
	root, err := os.OpenRoot(anchor)
	if err != nil {
		return nil, "", fmt.Errorf("open output dir: %w", err)
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(anchorInfo, opened) {
		return nil, "", fmt.Errorf("allowed output directory changed while opening it")
	}

	dir := filepath.Dir(name)
	if err := root.MkdirAll(dir, 0o700); err != nil {
		return nil, "", fmt.Errorf("ensure output dir: %w", err)
	}
	destination, err := root.OpenRoot(dir)
	if err != nil {
		return nil, "", fmt.Errorf("open destination directory: %w", err)
	}
	if err := rejectOutputPathSymlinks(absolute); err != nil {
		_ = destination.Close()
		return nil, "", err
	}
	if err := ensureExportOutsideConfigDir(resolved); err != nil {
		_ = destination.Close()
		return nil, "", err
	}
	expected, err := os.Stat(filepath.Dir(resolved))
	opened, statErr := destination.Stat(".")
	if err != nil || statErr != nil || !os.SameFile(expected, opened) {
		_ = destination.Close()
		return nil, "", fmt.Errorf("destination directory changed while opening it")
	}
	return destination, filepath.Base(name), nil
}

func writeFileAtomically(root *os.Root, name string, src io.Reader, overwrite bool) (int64, error) {
	if !overwrite {
		if _, err := root.Lstat(name); err == nil {
			return 0, fmt.Errorf("output file already exists; pass --overwrite to replace it")
		} else if !os.IsNotExist(err) {
			return 0, fmt.Errorf("check output file: %w", err)
		}
	}

	tmpPath := ".gog-lite-export-" + rand.Text()
	tmp, err := root.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, fmt.Errorf("create temp file: %w", err)
	}
	defer func() {
		_ = tmp.Close()
		_ = root.Remove(tmpPath)
	}()

	written, err := io.Copy(tmp, src)
	if err != nil {
		return 0, err
	}
	if err := tmp.Sync(); err != nil {
		return 0, fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("close temp file: %w", err)
	}

	if overwrite {
		if err := root.Rename(tmpPath, name); err != nil {
			return 0, fmt.Errorf("replace output file: %w", err)
		}
		return written, nil
	}

	// Linking publishes the complete file atomically and fails if the target exists.
	if err := root.Link(tmpPath, name); errors.Is(err, os.ErrExist) {
		return 0, fmt.Errorf("output file already exists; pass --overwrite to replace it")
	} else if err != nil {
		return 0, fmt.Errorf("commit output file: %w", err)
	}

	return written, nil
}

func rejectOutputPathSymlinks(outputPath string) error {
	absPath, err := filepath.Abs(outputPath)
	if err != nil {
		return fmt.Errorf("resolve output path: %w", err)
	}

	current := absPath
	for {
		info, err := os.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				if runtime.GOOS == "darwin" && isDarwinSystemPathAlias(current) {
					// macOS exposes common roots like /var as symlinks to /private/var.
				} else {
					return fmt.Errorf("output path must not use symlinks")
				}
			}
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("stat output path: %w", err)
		}

		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
		current = parent
	}
}

func isDarwinSystemPathAlias(path string) bool {
	switch filepath.Clean(path) {
	case "/var", "/tmp", "/etc":
		return true
	default:
		return false
	}
}

func ensureWithinAllowedOutputDir(outputPath, allowedDir string) error {
	allowedDir = strings.TrimSpace(allowedDir)
	if allowedDir == "" {
		return nil
	}

	outResolved, err := resolvePathForContainment(outputPath)
	if err != nil {
		return fmt.Errorf("resolve output path: %w", err)
	}
	allowedResolved, err := resolvePathForContainment(allowedDir)
	if err != nil {
		return fmt.Errorf("resolve allowed output dir: %w", err)
	}
	name, err := filepath.Rel(allowedResolved, outResolved)
	if err != nil || !filepath.IsLocal(name) || name == "." {
		return fmt.Errorf("output path must be under %s", allowedResolved)
	}

	return nil
}

func ensureExportOutsideConfigDir(outputPath string) error {
	dir, err := config.Dir()
	if err != nil {
		return err
	}
	configDir, err := resolvePathForContainment(dir)
	if err != nil {
		return err
	}
	resolved, err := resolvePathForContainment(outputPath)
	if err != nil {
		return err
	}
	if name, err := filepath.Rel(configDir, resolved); err == nil && filepath.IsLocal(name) {
		return fmt.Errorf("output path must be outside the gog-lite config directory")
	}
	// Compare existing ancestors by identity for case-insensitive filesystems.
	configInfo, err := os.Stat(configDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for current := resolved; ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err == nil && os.SameFile(configInfo, info) {
			return fmt.Errorf("output path must be outside the gog-lite config directory")
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}

func resolvePathForContainment(path string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}

	if _, err := os.Lstat(absPath); err == nil {
		resolved, err := filepath.EvalSymlinks(absPath)
		if err != nil {
			return "", err
		}

		return filepath.Clean(resolved), nil
	} else if !os.IsNotExist(err) {
		return "", err
	}

	current := absPath
	missing := make([]string, 0, 4)
	for {
		if _, err := os.Lstat(current); err == nil {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}

			return filepath.Clean(resolved), nil
		} else if !os.IsNotExist(err) {
			return "", err
		}

		parent := filepath.Dir(current)
		if parent == current {
			return filepath.Clean(absPath), nil
		}

		missing = append(missing, filepath.Base(current))
		current = parent
	}
}

func docsAuthError(err error) error {
	var authErr *googleapi.AuthRequiredError
	if isAuthErr(err, &authErr) {
		return output.WriteError(output.ExitCodeAuth, "auth_required", err.Error())
	}

	return output.WriteError(output.ExitCodeError, "docs_error", err.Error())
}
