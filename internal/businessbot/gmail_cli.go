package businessbot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/mail"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	gmailCLIPath      = "/usr/local/bin/gwscli"
	gmailDraftTimeout = 45 * time.Second
	gmailArgumentSize = 131072 // Linux MAX_ARG_STRLEN, including the terminating NUL.
)

var (
	errGmailUnavailable = errors.New("Gmail draft creation is unavailable")
	errGmailTooLarge    = errors.New("Gmail draft exceeds the command argument limit")
	errGmailExisting    = errors.New("matching Gmail draft already exists")
	errGmailEdited      = errors.New("matching draft has been edited")
	errGmailUncertain   = errors.New("Gmail draft creation could not be verified")

	gmailIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	gmailViewPath  = regexp.MustCompile(`^/mail/(u/[0-9]*/)?$`)
)

type gmailDraft struct {
	To, Subject, Body, Filename string
	PDF                         []byte
}

type gmailDraftRef struct {
	ID        string `json:"id"`
	MessageID string `json:"messageId"`
	ThreadID  string `json:"threadId"`
	ViewURL   string `json:"viewUrl"`
}

type gmailAttachment struct {
	Filename string `json:"filename"`
	MIMEType string `json:"mimeType"`
}

type gmailDraftDetails struct {
	gmailDraftRef
	ToRecipients  []string          `json:"toRecipients"`
	CCRecipients  []string          `json:"ccRecipients"`
	BCCRecipients []string          `json:"bccRecipients"`
	Subject       *string           `json:"subject"`
	PlaintextBody string            `json:"plaintextBody"`
	LabelIDs      []string          `json:"labelIds"`
	Attachments   []gmailAttachment `json:"attachments"`
}

type gmailCLI func(context.Context, ...string) ([]byte, error)

func gmailCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, gmailCLIPath, append([]string{"gmail"}, args...)...)
	cmd.Env = []string{"HOME=/var/lib/business-gmail", "GWSCLI_TELEMETRY_ENABLED=0"}
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	return cmd
}

func runGmailCLI(ctx context.Context, args ...string) ([]byte, error) {
	cmd := gmailCommand(ctx, args...)
	output, err := cmd.Output()
	switch {
	case err == nil:
		return output, nil
	case errors.Is(err, syscall.E2BIG):
		return nil, errGmailTooLarge
	case cmd.Process == nil:
		return nil, errGmailUnavailable
	default:
		return nil, errGmailUncertain
	}
}

func createGmailDraft(ctx context.Context, d gmailDraft) (string, error) {
	return gmailCLI(runGmailCLI).createDraft(ctx, d)
}

func (cli gmailCLI) createDraft(ctx context.Context, d gmailDraft) (string, error) {
	args, query, err := gmailDraftArgs(d)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, gmailDraftTimeout)
	defer cancel()

	existingURL := ""
	found, err := cli.findDraft(ctx, query, func(ref gmailDraftRef) (bool, error) {
		draft, err := cli.readDraft(ctx, ref)
		if err != nil {
			return false, err
		}
		if *draft.Subject != d.Subject {
			return false, nil
		}
		if !draft.isTo(d.To) || len(draft.CCRecipients) != 0 || len(draft.BCCRecipients) != 0 || gmailPlaintext(draft.PlaintextBody) != gmailPlaintext(d.Body) {
			return false, errGmailEdited
		}
		if draft.Attachments == nil {
			// The filename filter identifies the attachment only for this exact revision.
			if ref.MessageID == "" {
				return false, errGmailUnavailable
			}
		} else if len(draft.Attachments) != 1 || !draft.Attachments[0].isPDF(d.Filename) {
			return false, errGmailEdited
		}
		existingURL = safeGmailViewURL(draft.ViewURL, ref.ViewURL)
		return true, nil
	})
	if errors.Is(err, errGmailEdited) {
		return "", errGmailEdited
	}
	if err != nil {
		return "", errGmailUnavailable
	}
	if found {
		return existingURL, errGmailExisting
	}

	raw, err := cli(ctx, args...)
	switch {
	case errors.Is(err, errGmailUnavailable):
		return "", errGmailUnavailable
	case errors.Is(err, errGmailTooLarge):
		return "", errGmailTooLarge
	}
	var created gmailDraftRef
	if err != nil || json.Unmarshal(raw, &created) != nil || !gmailIDPattern.MatchString(created.ID) {
		return "", errGmailUncertain
	}
	draft, err := cli.readDraft(ctx, created)
	if err != nil || !draft.isTo(d.To) || len(draft.CCRecipients) != 0 || len(draft.BCCRecipients) != 0 ||
		*draft.Subject != d.Subject || gmailPlaintext(draft.PlaintextBody) != gmailPlaintext(d.Body) {
		return "", errGmailUncertain
	}
	if draft.Attachments == nil {
		found, err := cli.findDraft(ctx, query, func(ref gmailDraftRef) (bool, error) {
			return ref.ID == draft.ID && ref.MessageID == draft.MessageID, nil
		})
		if err != nil || !found {
			return "", errGmailUncertain
		}
	} else if len(draft.Attachments) != 1 || !draft.Attachments[0].isPDF(d.Filename) {
		return "", errGmailUncertain
	}

	return safeGmailViewURL(draft.ViewURL, created.ViewURL), nil
}

func gmailDraftArgs(d gmailDraft) ([]string, string, error) {
	address, err := mail.ParseAddress(d.To)
	if err != nil || address.Address != d.To || !safeGmailSearchTerm(d.To) ||
		!safeGmailSearchTerm(d.Filename) || strings.ContainsRune(d.Filename, '/') ||
		len(d.Filename) <= len(".pdf") || !strings.HasSuffix(strings.ToLower(d.Filename), ".pdf") ||
		strings.TrimSpace(d.Subject) == "" || !utf8.ValidString(d.Subject) ||
		strings.IndexFunc(d.Subject, unicode.IsControl) >= 0 ||
		strings.TrimSpace(d.Body) == "" || !utf8.ValidString(d.Body) || strings.ContainsRune(d.Body, 0) ||
		!bytes.HasPrefix(d.PDF, []byte("%PDF-")) || len(d.PDF) == len("%PDF-") {
		return nil, "", errGmailUnavailable
	}
	if len(d.PDF) >= gmailArgumentSize {
		return nil, "", errGmailTooLarge
	}

	attachment, err := json.Marshal(struct {
		gmailAttachment
		Content string `json:"content"`
	}{
		gmailAttachment: gmailAttachment{Filename: d.Filename, MIMEType: "application/pdf"},
		Content:         base64.StdEncoding.EncodeToString(d.PDF),
	})
	if err != nil {
		return nil, "", errGmailUnavailable
	}
	args := []string{"create_draft", "--to=" + d.To, "--subject=" + d.Subject, "--body=" + d.Body, "--attachments=" + string(attachment)}
	query := `to:"` + d.To + `" has:attachment filename:"` + d.Filename + `"`
	if len("--query="+query) >= gmailArgumentSize {
		return nil, "", errGmailTooLarge
	}
	for _, arg := range args {
		if len(arg) >= gmailArgumentSize {
			return nil, "", errGmailTooLarge
		}
	}
	return args, query, nil
}

func safeGmailSearchTerm(term string) bool {
	return term != "" && utf8.ValidString(term) && !strings.ContainsAny(term, "\"\\") &&
		strings.IndexFunc(term, unicode.IsControl) == -1
}

func (cli gmailCLI) findDraft(ctx context.Context, query string, matches func(gmailDraftRef) (bool, error)) (bool, error) {
	args := []string{"list_drafts", "--query=" + query}
	seen := map[string]bool{}
	for {
		if ctx.Err() != nil {
			return false, errGmailUnavailable
		}
		raw, err := cli(ctx, args...)
		var list struct {
			Drafts        []gmailDraftRef `json:"drafts"`
			NextPageToken string          `json:"nextPageToken"`
		}
		if err != nil || json.Unmarshal(raw, &list) != nil {
			return false, errGmailUnavailable
		}
		if list.Drafts == nil {
			// gwscli omits the drafts field when there are no matches.
			var empty map[string]json.RawMessage
			if json.Unmarshal(raw, &empty) != nil || empty == nil || len(empty) != 0 {
				return false, errGmailUnavailable
			}
		}
		for _, ref := range list.Drafts {
			if !gmailIDPattern.MatchString(ref.ID) {
				return false, errGmailUnavailable
			}
			match, err := matches(ref)
			if match || err != nil {
				return match, err
			}
		}
		token := list.NextPageToken
		if token == "" {
			return false, nil
		}
		page := "--pageToken=" + token
		if seen[token] || len(page) >= gmailArgumentSize || strings.IndexFunc(token, unicode.IsControl) >= 0 {
			return false, errGmailUnavailable
		}
		seen[token] = true
		args = append(args[:2], page)
	}
}

func (cli gmailCLI) readDraft(ctx context.Context, ref gmailDraftRef) (gmailDraftDetails, error) {
	raw, err := cli(ctx, "get_draft", "--draftId="+ref.ID, "--messageFormat=PLAIN_TEXT")
	var draft gmailDraftDetails
	if err != nil || json.Unmarshal(raw, &draft) != nil ||
		draft.ID != ref.ID || !gmailIDPattern.MatchString(draft.MessageID) ||
		(ref.MessageID != "" && draft.MessageID != ref.MessageID) ||
		(ref.ThreadID != "" && draft.ThreadID != "" && draft.ThreadID != ref.ThreadID) ||
		draft.Subject == nil || !slices.Contains(draft.LabelIDs, "DRAFT") ||
		slices.ContainsFunc(draft.LabelIDs, func(label string) bool {
			return label == "SENT" || label == "TRASH" || label == "SPAM"
		}) {
		return gmailDraftDetails{}, errGmailUncertain
	}
	return draft, nil
}

func (draft gmailDraftDetails) isTo(expected string) bool {
	if len(draft.ToRecipients) != 1 {
		return false
	}
	mailbox, err := mail.ParseAddress(draft.ToRecipients[0])
	return err == nil && strings.EqualFold(mailbox.Address, expected)
}

func (a gmailAttachment) isPDF(filename string) bool {
	return a.Filename == filename && strings.EqualFold(a.MIMEType, "application/pdf")
}

func gmailPlaintext(body string) string {
	return strings.ReplaceAll(body, "\r\n", "\n")
}

func safeGmailViewURL(values ...string) string {
	for _, raw := range values {
		link, err := url.Parse(raw)
		if err != nil || link.Scheme != "https" || link.Host != "mail.google.com" || link.User != nil ||
			!gmailViewPath.MatchString(link.EscapedPath()) || link.Fragment == "" ||
			strings.ContainsAny(raw, "\"'<>\\;,") || strings.IndexFunc(link.Fragment, unicode.IsControl) >= 0 ||
			strings.IndexFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
			continue
		}
		if link.RawQuery != "" {
			params, err := url.ParseQuery(link.RawQuery)
			if err != nil || len(params) != 1 || len(params["authuser"]) != 1 || params.Get("authuser") == "" ||
				strings.IndexFunc(params.Get("authuser"), unicode.IsControl) >= 0 {
				continue
			}
		}
		return raw
	}
	return ""
}
