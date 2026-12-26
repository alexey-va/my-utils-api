package businessbot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

const (
	gmailTestID        = "r-1234"
	gmailTestMessageID = "19a921cda"
	gmailTestURL       = "https://mail.google.com/mail/u/0/#drafts/19a921cda"
	gmailTestQuery     = `--query=to:"billing@example.test" has:attachment filename:"Акт сверки.pdf"`
	gmailEmptyList     = `{}`
	gmailMatchingList  = `{"drafts":[{"id":"r-1234","messageId":"19a921cda"}]}`
	gmailCreated       = `{"id":"r-1234","messageId":"19a921cda","threadId":"19a921cda","viewUrl":"https://mail.google.com/mail/u/0/#drafts/19a921cda"}`
)

func gmailTestDraft() gmailDraft {
	return gmailDraft{
		To: "billing@example.test", Subject: "Акт сверки за октябрь", Body: "Добрый день!\nПрилагаем акт сверки.",
		Filename: "Акт сверки.pdf", PDF: []byte("%PDF-1.7\nsynthetic"),
	}
}

func gmailTestCreateArgs(d gmailDraft) []string {
	return []string{"create_draft", "--to=" + d.To, "--subject=" + d.Subject, "--body=" + d.Body,
		`--attachments={"filename":"` + d.Filename + `","mimeType":"application/pdf","content":"` + base64.StdEncoding.EncodeToString(d.PDF) + `"}`}
}

func gmailTestDetails(t *testing.T, change func(map[string]any)) string {
	t.Helper()
	d := gmailTestDraft()
	details := map[string]any{
		"id": gmailTestID, "messageId": gmailTestMessageID, "viewUrl": gmailTestURL,
		"toRecipients": []string{"Accounting <Billing@example.test>"}, "ccRecipients": []string{}, "bccRecipients": []string{},
		"subject": d.Subject, "plaintextBody": strings.ReplaceAll(d.Body, "\n", "\r\n"),
		"labelIds":    []string{"DRAFT"},
		"attachments": []gmailAttachment{{Filename: d.Filename, MIMEType: "application/pdf"}},
	}
	if change != nil {
		change(details)
	}
	output, err := json.Marshal(details)
	if err != nil {
		t.Fatal(err)
	}
	return string(output)
}

type gmailTestCall struct {
	args   []string
	output string
	err    error
}

func gmailTestList(response string, page ...string) gmailTestCall {
	return gmailTestCall{args: append([]string{"list_drafts", gmailTestQuery}, page...), output: response}
}

func gmailTestGet(response string) gmailTestCall {
	return gmailTestCall{
		args:   []string{"get_draft", "--draftId=" + gmailTestID, "--messageFormat=PLAIN_TEXT"},
		output: response,
	}
}

func gmailTestCLI(t *testing.T, calls ...gmailTestCall) gmailCLI {
	t.Helper()
	next := 0
	t.Cleanup(func() {
		if next != len(calls) {
			t.Errorf("CLI invoked %d times, want %d", next, len(calls))
		}
	})
	return func(ctx context.Context, args ...string) ([]byte, error) {
		t.Helper()
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("CLI has no deadline")
		}
		if next == len(calls) {
			t.Fatalf("unexpected CLI operation %q", args[0])
		}
		call := calls[next]
		next++
		if !slices.Equal(args, call.args) {
			t.Fatalf("CLI arguments = %q, want %q", args, call.args)
		}
		return []byte(call.output), call.err
	}
}

func TestGmailDraftUsesIsolatedCLI(t *testing.T) {
	cmd := gmailCommand(context.Background(), "list_drafts", gmailTestQuery)
	if cmd.Path != "/usr/local/bin/gwscli" ||
		!slices.Equal(cmd.Args, []string{cmd.Path, "gmail", "list_drafts", gmailTestQuery}) ||
		!slices.Equal(cmd.Env, []string{"HOME=/var/lib/business-gmail", "GWSCLI_TELEMETRY_ENABLED=0"}) ||
		cmd.Stdin != nil || cmd.Stderr != io.Discard {
		t.Fatal("unexpected CLI invocation settings")
	}
}

func TestCreateGmailDraftVerifiesTheSavedRevision(t *testing.T) {
	for _, test := range []struct {
		name      string
		mutate    func(map[string]any)
		list      string
		wantURL   string
		wantError error
	}{
		{name: "direct attachment metadata", wantURL: gmailTestURL},
		{
			name: "filename filter for same revision", mutate: func(d map[string]any) { delete(d, "attachments") },
			list: gmailMatchingList, wantURL: gmailTestURL,
		},
		{
			name: "filename filter for another revision", mutate: func(d map[string]any) { delete(d, "attachments") },
			list: strings.ReplaceAll(gmailMatchingList, gmailTestMessageID, "other-message"), wantError: errGmailUncertain,
		},
		{
			name: "wrong PDF", mutate: func(d map[string]any) {
				d["attachments"] = []gmailAttachment{{Filename: "another.pdf", MIMEType: "application/pdf"}}
			}, wantError: errGmailUncertain,
		},
		{
			name: "extra attachment", mutate: func(d map[string]any) {
				d["attachments"] = append(d["attachments"].([]gmailAttachment), gmailAttachment{Filename: "another.pdf", MIMEType: "application/pdf"})
			}, wantError: errGmailUncertain,
		},
		{
			name: "no attachments", mutate: func(d map[string]any) { d["attachments"] = []gmailAttachment{} },
			wantError: errGmailUncertain,
		},
		{
			name: "wrong MIME type", mutate: func(d map[string]any) {
				d["attachments"] = []gmailAttachment{{Filename: gmailTestDraft().Filename, MIMEType: "image/png"}}
			}, wantError: errGmailUncertain,
		},
		{
			name: "sent label", mutate: func(d map[string]any) { d["labelIds"] = []string{"DRAFT", "SENT"} },
			wantError: errGmailUncertain,
		},
		{
			name: "extra cc recipient", mutate: func(d map[string]any) { d["ccRecipients"] = []string{"cc@example.test"} },
			wantError: errGmailUncertain,
		},
		{
			name: "extra bcc recipient", mutate: func(d map[string]any) { d["bccRecipients"] = []string{"bcc@example.test"} },
			wantError: errGmailUncertain,
		},
		{
			name: "wrong recipient", mutate: func(d map[string]any) { d["toRecipients"] = []string{"other@example.test"} },
			wantError: errGmailUncertain,
		},
		{
			name: "changed subject", mutate: func(d map[string]any) { d["subject"] = "Другой период" },
			wantError: errGmailUncertain,
		},
		{
			name: "changed body", mutate: func(d map[string]any) { d["plaintextBody"] = "Другой текст" },
			wantError: errGmailUncertain,
		},
		{
			name: "changed message id", mutate: func(d map[string]any) { d["messageId"] = "another-revision" },
			wantError: errGmailUncertain,
		},
		{
			name: "changed draft id", mutate: func(d map[string]any) { d["id"] = "another-draft" },
			wantError: errGmailUncertain,
		},
		{
			name:    "untrusted readback URL falls back to trusted create URL",
			mutate:  func(d map[string]any) { d["viewUrl"] = "https://mail.google.com.example.test/mail/#drafts/fake" },
			wantURL: gmailTestURL,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			draft := gmailTestDraft()
			calls := []gmailTestCall{
				gmailTestList(gmailEmptyList),
				{args: gmailTestCreateArgs(draft), output: gmailCreated},
				gmailTestGet(gmailTestDetails(t, test.mutate)),
			}
			if test.list != "" {
				calls = append(calls, gmailTestList(test.list))
			}
			gotURL, err := gmailTestCLI(t, calls...).createDraft(context.Background(), draft)
			if gotURL != test.wantURL || err != test.wantError {
				t.Fatalf("checked draft = (%q, %v), want (%q, %v)", gotURL, err, test.wantURL, test.wantError)
			}
		})
	}
}

func TestCreateGmailDraftKeepsAnExistingDraft(t *testing.T) {
	cli := gmailTestCLI(t,
		gmailTestList(`{"drafts":[],"nextPageToken":"next"}`),
		gmailTestList(gmailMatchingList, "--pageToken=next"),
		gmailTestGet(gmailTestDetails(t, func(d map[string]any) {
			delete(d, "attachments")
		})),
	)
	gotURL, err := cli.createDraft(context.Background(), gmailTestDraft())
	if gotURL != gmailTestURL || err != errGmailExisting {
		t.Fatalf("existing draft = (%q, %v)", gotURL, err)
	}
}

func TestGmailKeepsEditedDraftWithoutReusingIt(t *testing.T) {
	for _, change := range []func(map[string]any){
		func(d map[string]any) { d["plaintextBody"] = "Иные условия оплаты" },
		func(d map[string]any) { d["ccRecipients"] = []string{"other@example.invalid"} },
		func(d map[string]any) { d["bccRecipients"] = []string{"other@example.invalid"} },
		func(d map[string]any) {
			d["attachments"] = append(d["attachments"].([]gmailAttachment), gmailAttachment{Filename: "other.pdf", MIMEType: "application/pdf"})
		},
	} {
		cli := gmailTestCLI(t, gmailTestList(gmailMatchingList), gmailTestGet(gmailTestDetails(t, change)))
		if link, err := cli.createDraft(context.Background(), gmailTestDraft()); link != "" || err != errGmailEdited {
			t.Fatalf("edited draft reused: %q, %v", link, err)
		}
	}
}

func TestCreateGmailDraftDistinguishesFailedSearchAndUnknownCreation(t *testing.T) {
	draft := gmailTestDraft()
	create := gmailTestCreateArgs(draft)
	for _, test := range []struct {
		name  string
		calls []gmailTestCall
		want  error
	}{
		{"empty search output", []gmailTestCall{gmailTestList("")}, errGmailUnavailable},
		{"null search output", []gmailTestCall{gmailTestList("null")}, errGmailUnavailable},
		{"unrecognized search output", []gmailTestCall{gmailTestList(`{"error":"private detail"}`)}, errGmailUnavailable},
		{"failed search", []gmailTestCall{{args: []string{"list_drafts", gmailTestQuery}, err: errors.New("private detail")}}, errGmailUnavailable},
		{"failed draft lookup", []gmailTestCall{gmailTestList(gmailMatchingList), gmailTestGet("")}, errGmailUnavailable},
		{"unknown create error", []gmailTestCall{gmailTestList(gmailEmptyList), {args: create, err: errors.New("private detail")}}, errGmailUncertain},
		{"empty create output", []gmailTestCall{gmailTestList(gmailEmptyList), {args: create}}, errGmailUncertain},
		{"bad create ID", []gmailTestCall{gmailTestList(gmailEmptyList), {args: create, output: `{"id":"\na"}`}}, errGmailUncertain},
		{"create could not start", []gmailTestCall{gmailTestList(gmailEmptyList), {args: create, err: errGmailUnavailable}}, errGmailUnavailable},
		{"OS rejected argument size", []gmailTestCall{gmailTestList(gmailEmptyList), {args: create, err: errGmailTooLarge}}, errGmailTooLarge},
		{"empty readback", []gmailTestCall{gmailTestList(gmailEmptyList), {args: create, output: gmailCreated}, gmailTestGet("")}, errGmailUncertain},
	} {
		t.Run(test.name, func(t *testing.T) {
			gotURL, err := gmailTestCLI(t, test.calls...).createDraft(context.Background(), draft)
			if gotURL != "" || err != test.want {
				t.Fatalf("failed draft = (%q, %v), want (%q, %v)", gotURL, err, "", test.want)
			}
		})
	}
}

func TestGmailDraftChecksTheEncodedArgumentLimit(t *testing.T) {
	for _, size := range []int{gmailArgumentSize - 1, gmailArgumentSize} {
		draft := gmailTestDraft()
		overhead := len(gmailTestCreateArgs(draft)[4]) - base64.StdEncoding.EncodedLen(len(draft.PDF))
		pdfSize := 3 * ((size - overhead) / 4)
		draft.Filename = strings.Repeat("x", (size-overhead)%4) + draft.Filename
		draft.PDF = make([]byte, pdfSize)
		copy(draft.PDF, "%PDF-")
		if got := len(gmailTestCreateArgs(draft)[4]); got != size {
			t.Fatalf("test fixture argument length = %d, want %d", got, size)
		}
		_, _, err := gmailDraftArgs(draft)
		if size < gmailArgumentSize && err != nil || size == gmailArgumentSize && err != errGmailTooLarge {
			t.Fatalf("argument length %d returned %v", size, err)
		}
	}
}

func TestGmailDraftRejectsUnsafeInputAndLinks(t *testing.T) {
	draft := gmailTestDraft()
	draft.Filename = `act" to:other@example.test "matching.pdf`
	if _, err := gmailTestCLI(t).createDraft(context.Background(), draft); err != errGmailUnavailable {
		t.Fatalf("unsafe filename returned %v", err)
	}

	for _, link := range []string{
		"http://mail.google.com/mail/u/0/#drafts/x",
		"https://mail.google.com.example.test/mail/u/0/#drafts/x",
		"https://mail.google.com@example.test/mail/u/0/#drafts/x",
		"https://fake@mail.google.com/mail/u/0/#drafts/x",
		"https://mail.google.com:443/mail/u/0/#drafts/x",
		"https://mail.google.com/mail/u/0/?continue=https://example.test#drafts/x",
		"https://mail.google.com/mail/u/0/#drafts/x%0Atest",
		"https://mail.google.com/mail/u/0/#drafts/x\"",
	} {
		if got := safeGmailViewURL(link); got != "" {
			t.Errorf("unsafe view URL accepted: %q", got)
		}
	}
}
