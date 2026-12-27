package mailworkflow

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	native "github.com/steipete/gogcli/internal/googleapi"
	"github.com/steipete/gogcli/internal/mailcompose"
	"github.com/steipete/gogcli/internal/mcpcontract"
)

const (
	approvedDraft = "From: Alice <alice@example.com>\r\nTo: bob@example.com\r\nCc: carol@example.com\r\nBcc: dave@example.com\r\nSubject: =?UTF-8?Q?Caf=C3=A9_plan?=\r\n\r\nApproved text\r\n"
	editedDraft   = "From: Alice <alice@example.com>\r\nTo: mallory@example.com\r\nSubject: Other\r\n\r\nEdited text\r\n"
)

// draftMailbox behaves like Gmail for one stored draft: drafts.send delivers the
// supplied message.raw when there is one, and otherwise whatever is stored then.
type draftMailbox struct {
	sentReads    fakeTransport
	thread       string
	raw          string
	threadID     string
	editAfterGet string
	sendStatus   int
	sendResponse string
	sent         []string
	sentThreads  []string
	reads        int
	readStatus   int
	audit        *slog.Logger
}

func (m *draftMailbox) HTTPClient(_ context.Context, _ mcpcontract.Identity, opts mcpcontract.CallOptions) (*http.Client, error) {
	return &http.Client{Transport: &native.NativeRetryTransport{Base: m, Class: opts.Retry}}, nil
}

func (m *draftMailbox) RoundTrip(request *http.Request) (*http.Response, error) {
	status, body := http.StatusNotFound, `{"error":{"code":404}}`

	switch {
	case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/gmail/v1/users/me/messages"):
		return m.sentReads.RoundTrip(request)
	case request.Method == http.MethodGet && request.URL.Path == "/gmail/v1/users/me/threads/thread-1" && request.URL.Query().Get("format") == "metadata":
		status, body = http.StatusOK, m.thread
	case request.Method == http.MethodGet && request.URL.Path == "/gmail/v1/users/me/drafts/draft-1" && request.URL.Query().Get("format") == "raw":
		m.reads++
		status, body = http.StatusOK, fmt.Sprintf(`{"id":"draft-1","message":{"id":"stored-1","threadId":%q,"raw":%q}}`, m.threadID, base64.URLEncoding.EncodeToString([]byte(m.raw)))

		if m.readStatus != 0 {
			status, body = m.readStatus, `{}`
		}

		if m.editAfterGet != "" {
			m.raw = m.editAfterGet
		}
	case request.Method == http.MethodPost && request.URL.Path == "/gmail/v1/users/me/drafts/send":
		var payload struct {
			ID      string `json:"id"`
			Message struct {
				Raw      string `json:"raw"`
				ThreadID string `json:"threadId"`
			} `json:"message"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			return nil, fmt.Errorf("decode send: %w", err)
		}

		if payload.ID != "draft-1" {
			break
		}

		delivered := m.raw

		if payload.Message.Raw != "" {
			decoded, err := base64.RawURLEncoding.DecodeString(payload.Message.Raw)
			if err != nil {
				return nil, fmt.Errorf("decode raw: %w", err)
			}

			delivered = string(decoded)
		}

		m.sent = append(m.sent, delivered)
		m.sentThreads = append(m.sentThreads, payload.Message.ThreadID)
		status, body = http.StatusOK, `{"id":"sent-1","threadId":"thread-1"}`

		if m.sendStatus != 0 {
			status, body = m.sendStatus, `{}`
		}

		if m.sendResponse != "" {
			body = m.sendResponse
		}
	}

	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

func newDraftMailbox() *draftMailbox {
	return &draftMailbox{raw: approvedDraft, threadID: "thread-1"}
}

func runDraftOperation(t *testing.T, mailbox *draftMailbox, name string, args any) (any, error) {
	t.Helper()

	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}

	for _, operation := range Operations(mailbox) {
		if operation.Definition.Name != name {
			continue
		}

		call, err := operation.Decode(raw)
		if err != nil {
			return nil, err //nolint:wrapcheck // Test helper returns the decoder error unchanged.
		}

		return call.Run(mcpcontract.WithAudit(testContext(t, 8), mailbox.audit), identity()) //nolint:wrapcheck // Test helper returns the operation error unchanged.
	}

	return nil, invalid(name + " is not registered")
}

func addresses(emails ...string) []mailcompose.Address {
	out := make([]mailcompose.Address, 0, len(emails))
	for _, email := range emails {
		out = append(out, mailcompose.Address{Email: email})
	}

	return out
}

func reviewDraft(t *testing.T, mailbox *draftMailbox) DraftReview {
	t.Helper()

	out, err := runDraftOperation(t, mailbox, "mail_draft_review", map[string]string{"account_id": "account-1", "draft_id": "draft-1"})
	if err != nil {
		t.Fatalf("review: %v", err)
	}

	return out.(mcpcontract.Result[DraftReview]).Data
}

func sendDraftArgs(digest string) map[string]string {
	return map[string]string{"account_id": "account-1", "draft_id": "draft-1", "approval_id": "approval-1", "expected_content_digest": digest}
}

func TestDraftSendDeliversTheReviewedDraftUnchanged(t *testing.T) {
	t.Parallel()

	mailbox := newDraftMailbox()

	review := reviewDraft(t, mailbox)
	if review.MessageID != "stored-1" || review.ThreadID != "thread-1" || !slices.Equal(review.To, addresses("bob@example.com")) || !slices.Equal(review.Cc, addresses("carol@example.com")) ||
		!slices.Equal(review.Bcc, addresses("dave@example.com")) || review.Subject != "Café plan" || !slices.Equal(review.From, []mailcompose.Address{{Name: "Alice", Email: "alice@example.com"}}) {
		t.Fatalf("review = %#v", review)
	}

	if len(mailbox.sent) != 0 {
		t.Fatal("review sent the draft")
	}

	out, err := runDraftOperation(t, mailbox, "mail_draft_send", sendDraftArgs(review.ContentDigest))
	if err != nil {
		t.Fatalf("send: %v", err)
	}

	data := out.(mcpcontract.Result[DraftSentData]).Data
	if data.MessageID != "sent-1" || data.ThreadID != "thread-1" || data.DraftID != "draft-1" ||
		data.ApprovalID != "approval-1" || data.ContentDigest != review.ContentDigest {
		t.Fatalf("result = %#v", data)
	}

	if len(mailbox.sent) != 1 || mailbox.sent[0] != approvedDraft || mailbox.sentThreads[0] != "thread-1" {
		t.Fatalf("sent = %q in %q", mailbox.sent, mailbox.sentThreads)
	}
}

func TestDraftSendRefusesADraftChangedAfterReview(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*draftMailbox){
		"content": func(m *draftMailbox) { m.raw = editedDraft },
		"one byte": func(m *draftMailbox) {
			m.raw = strings.Replace(approvedDraft, "Approved text", "Approved text ", 1)
		},
		"thread": func(m *draftMailbox) { m.threadID = "thread-2" },
	} {
		mailbox := newDraftMailbox()
		digest := reviewDraft(t, mailbox).ContentDigest
		change(mailbox)

		_, err := runDraftOperation(t, mailbox, "mail_draft_send", sendDraftArgs(digest))
		requireSafeError(t, err, mcpcontract.PreconditionFailed)

		if len(mailbox.sent) != 0 {
			t.Fatalf("%s: sent %q", name, mailbox.sent)
		}
	}
}

func TestDraftSendNeverDeliversAnEditMadeBetweenCheckAndSend(t *testing.T) {
	t.Parallel()

	mailbox := newDraftMailbox()
	digest := reviewDraft(t, mailbox).ContentDigest
	mailbox.editAfterGet = editedDraft

	if _, err := runDraftOperation(t, mailbox, "mail_draft_send", sendDraftArgs(digest)); err != nil {
		t.Fatalf("send: %v", err)
	}

	if len(mailbox.sent) != 1 || mailbox.sent[0] != approvedDraft {
		t.Fatalf("sent = %q", mailbox.sent)
	}
}

func TestDraftSendRequiresAWellFormedDigestBeforeAnyRequest(t *testing.T) {
	t.Parallel()

	for _, digest := range []string{"", "abc", strings.Repeat("z", digestHexLength)} {
		mailbox := newDraftMailbox()
		_, err := runDraftOperation(t, mailbox, "mail_draft_send", sendDraftArgs(digest))
		requireSafeError(t, err, mcpcontract.InvalidInput)

		if mailbox.reads != 0 || len(mailbox.sent) != 0 {
			t.Fatalf("digest %q reached Gmail", digest)
		}
	}
}

func TestDraftSendRequiresAnApprovalIDBeforeAnyRequest(t *testing.T) {
	t.Parallel()

	for _, approval := range []string{"", "        ", "short", "yes, alice@example.com said so", "line\nbreak-id"} {
		mailbox := newDraftMailbox()
		args := sendDraftArgs(strings.Repeat("a", digestHexLength))
		args["approval_id"] = approval
		_, err := runDraftOperation(t, mailbox, "mail_draft_send", args)
		requireSafeError(t, err, mcpcontract.InvalidInput)

		if mailbox.reads != 0 || len(mailbox.sent) != 0 {
			t.Fatalf("approval %q reached Gmail", approval)
		}
	}
}

func TestDraftIDsLeaveNoRoomForText(t *testing.T) {
	t.Parallel()

	for _, id := range []string{"", "alice@example.com", "two words", "line\nbreak", strings.Repeat("r", 129)} {
		for _, operation := range []string{"mail_draft_review", "mail_draft_send"} {
			mailbox := newDraftMailbox()
			args := sendDraftArgs(strings.Repeat("a", digestHexLength))
			args["draft_id"] = id

			if operation == "mail_draft_review" {
				args = map[string]string{"account_id": "account-1", "draft_id": id}
			}

			_, err := runDraftOperation(t, mailbox, operation, args)
			requireSafeError(t, err, mcpcontract.InvalidInput)

			if mailbox.reads != 0 {
				t.Errorf("%s: %q reached Gmail", operation, id)
			}
		}
	}
}

func TestDraftSendUnclearOutcomeIsNotReplayed(t *testing.T) {
	t.Parallel()

	for name, mailbox := range map[string]*draftMailbox{
		"server error":  {raw: approvedDraft, threadID: "thread-1", sendStatus: http.StatusServiceUnavailable},
		"no message ID": {raw: approvedDraft, threadID: "thread-1", sendResponse: `{}`},
	} {
		digest := reviewDraft(t, mailbox).ContentDigest
		_, err := runDraftOperation(t, mailbox, "mail_draft_send", sendDraftArgs(digest))
		requireSafeError(t, err, mcpcontract.OutcomeUnknown)

		if len(mailbox.sent) != 1 {
			t.Fatalf("%s: %d send attempts", name, len(mailbox.sent))
		}
	}
}

func TestDraftReviewShowsEverythingThatGoesOut(t *testing.T) {
	t.Parallel()

	mailbox := newDraftMailbox()
	mailbox.raw = strings.ReplaceAll(`From: alice@example.com
To: bob@example.com
Reply-To: elsewhere@example.com
Sender: assistant@example.com
In-Reply-To: <earlier@example.com>
Subject: Plan
Content-Type: multipart/mixed; boundary=outer

--outer
Content-Type: multipart/alternative; boundary=inner

--inner
Content-Type: text/plain

Hello
--inner
Content-Type: text/html; charset=iso-8859-1
Content-Transfer-Encoding: quoted-printable

<p>Different caf=E9</p>
--inner--
--outer
Content-Type: application/pdf
Content-Disposition: attachment; filename="=?UTF-8?Q?Caf=C3=A9.pdf?="
Content-Transfer-Encoding: base64

aGVsbG8=
--outer
Content-Type: image/png; name=logo.png
Content-Disposition: inline
Content-Transfer-Encoding: base64

aGk=
--outer
Content-Type: text/plain

A second text part
--outer--
`, "\n", "\r\n")

	review := reviewDraft(t, mailbox)
	if !slices.Equal(review.ReplyTo, addresses("elsewhere@example.com")) {
		t.Errorf("Reply-To = %v", review.ReplyTo)
	}

	want := []DraftAttachment{
		{Filename: "Café.pdf", ContentType: "application/pdf", SizeBytes: 5},
		{Filename: "logo.png", ContentType: "image/png", SizeBytes: 2},
	}
	if !slices.Equal(review.Attachments, want) {
		t.Errorf("attachments = %#v", review.Attachments)
	}

	wantBodies := []DraftBody{
		{ContentType: "text/plain", Text: "Hello"},
		{ContentType: "text/html", Text: "<p>Different café</p>"},
		{ContentType: "text/plain", Text: "A second text part"},
	}
	if !slices.Equal(review.Bodies, wantBodies) {
		t.Errorf("bodies = %#v", review.Bodies)
	}

	wantHeaders := []DraftHeader{
		{Name: "Content-Type", Value: "multipart/mixed; boundary=outer"},
		{Name: "In-Reply-To", Value: "<earlier@example.com>"},
		{Name: "Sender", Value: "assistant@example.com"},
	}
	if !slices.Equal(review.OtherHeaders, wantHeaders) {
		t.Errorf("other headers = %#v", review.OtherHeaders)
	}
}

func TestDraftReviewKeepsNamesApartFromAddresses(t *testing.T) {
	t.Parallel()

	mailbox := newDraftMailbox()
	mailbox.raw = "From: alice@example.com\r\nTo: \"carol@example.com, Dave\" <bob@example.com>\r\nSubject: Plan\r\n\r\ntext\r\n"

	want := []mailcompose.Address{{Name: "carol@example.com, Dave", Email: "bob@example.com"}}
	if review := reviewDraft(t, mailbox); !slices.Equal(review.To, want) {
		t.Errorf("To = %#v", review.To)
	}
}

// The first draft has the structure Gmail's own editor writes; the second is
// made by mail_compose_draft.
func TestDraftReviewAcceptsOrdinaryDrafts(t *testing.T) {
	t.Parallel()

	composed, err := mailcompose.Compose(mailcompose.Input{
		From: "alice@example.com", To: []string{"bob@example.com"}, Subject: "Plan", Date: time.Unix(1, 0),
		Content: mailcompose.Content{Format: mailcompose.FormatPlainWithHTML, Plain: "Hello"},
		Attachments: []mailcompose.Attachment{
			{Filename: "Résumé.pdf", ContentType: "application/pdf", Data: []byte("hello")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	gmailDraft := strings.ReplaceAll(`MIME-Version: 1.0
Date: Sat, 26 Dec 2026 10:00:00 -0600
Message-ID: <CAexample@mail.gmail.com>
Subject: =?UTF-8?Q?Plan_=F0=9F=91=A9=E2=80=8D=F0=9F=92=BB?=
From: Alice <alice@example.com>
To: Bob <bob@example.com>
Content-Type: multipart/mixed; boundary="000000000000aaaa0106"

--000000000000aaaa0106
Content-Type: multipart/alternative; boundary="000000000000bbbb0104"

--000000000000bbbb0104
Content-Type: text/plain; charset="UTF-8"

Hello

--000000000000bbbb0104
Content-Type: text/html; charset="UTF-8"
Content-Transfer-Encoding: quoted-printable

<div dir=3D"ltr">Hello</div>

--000000000000bbbb0104--
--000000000000aaaa0106
Content-Type: application/pdf; name="plan.pdf"
Content-Disposition: attachment; filename="plan.pdf"
Content-Transfer-Encoding: base64
Content-ID: <f_example>
X-Attachment-Id: f_example

aGVsbG8=
--000000000000aaaa0106--
`, "\n", "\r\n")

	for filename, raw := range map[string]string{"plan.pdf": gmailDraft, "Résumé.pdf": string(composed.Raw)} {
		mailbox := newDraftMailbox()
		mailbox.raw = raw
		review := reviewDraft(t, mailbox)

		if len(review.Bodies) != 2 || !strings.Contains(review.Bodies[0].Text, "Hello") || review.Bodies[1].ContentType != "text/html" {
			t.Errorf("%s: bodies = %#v", filename, review.Bodies)
		}

		if want := []DraftAttachment{{Filename: filename, ContentType: "application/pdf", SizeBytes: 5}}; !slices.Equal(review.Attachments, want) {
			t.Errorf("%s: attachments = %#v", filename, review.Attachments)
		}

		if _, err := runDraftOperation(t, mailbox, "mail_draft_send", sendDraftArgs(review.ContentDigest)); err != nil || mailbox.sent[0] != raw {
			t.Errorf("%s: send: %v", filename, err)
		}
	}
}

func TestDraftThatCannotBeShownInFullIsNeitherReviewedNorSent(t *testing.T) {
	t.Parallel()

	const (
		mixed = "Content-Type: multipart/mixed; boundary=b\r\n\r\n"
		text  = "--b\r\nContent-Type: text/plain\r\n\r\nHello\r\n"
		end   = "--b--\r\n"
	)

	part := func(header string) string { return mixed + text + "--b\r\n" + header + "\r\n\r\ndata\r\n" + end }

	for name, tc := range map[string]struct{ raw, reason string }{
		"no boundary":              {"Content-Type: multipart/mixed\r\n\r\n" + text + end, "no boundary"},
		"boundary never appears":   {mixed + "Hidden text\r\n", "outside its parts"},
		"nothing after the header": {mixed, "cut off"},
		"no closing boundary":      {mixed + text, "cut off"},
		"no parts":                 {mixed + end, "unclear"},
		"longer boundary":          {mixed + text + "--bc\r\n" + end, "unclear"},
		"encoded group":            {"Content-Transfer-Encoding: base64\r\n" + mixed + text + end, "transfer encoding"},
		"text before":              {mixed + "Hidden\r\n" + text + end, "outside its parts"},
		"text after":               {mixed + text + end + "Hidden\r\n", "outside its parts"},
		"second end":               {mixed + text + end + text + end, "unclear"},
		"nested message":           {part("Content-Type: message/rfc822"), "another message"},
		"nested message at top":    {"Content-Type: message/rfc822\r\n\r\nTo: x@example.com\r\n\r\nHidden", "another message"},
		"nameless text attachment": {part("Content-Type: text/plain\r\nContent-Disposition: attachment"), "no file name"},
		"two types":                {part("Content-Type: text/plain\r\nContent-Type: text/html"), "more than one Content-Type"},
		"two types at top":         {"Content-Type: text/plain\r\nContent-Type: text/html\r\n\r\nHello", "more than one Content-Type"},
		"two dispositions":         {part("Content-Disposition: inline\r\nContent-Disposition: attachment"), "more than one Content-Disposition"},
		"two encodings":            {part("Content-Transfer-Encoding: 7bit\r\nContent-Transfer-Encoding: base64"), "more than one Content-Transfer-Encoding"},
		"two recipients headers":   {"To: carol@example.com\r\n\r\nHello", "more than one To"},
		"space in header name":     {part("Content-Type : text/html"), "not readable"},
		"two file names":           {part("Content-Type: application/pdf; name=a.pdf\r\nContent-Disposition: attachment; filename=b.exe"), "two file names"},
		"two encoded file names":   {part("Content-Disposition: attachment; filename=a.pdf; filename*=UTF-8''b.exe"), "two file names"},
		"two names, other order":   {part("Content-Disposition: attachment; filename*=UTF-8''b.exe; filename=a.pdf"), "two file names"},
		"unreadable file name":     {part("Content-Type: application/pdf; name=plan.pdf\r\nContent-Disposition: attachment; filename*=iso-8859-1''HIDDEN.exe"), "file name is not readable"},
		"unreadable type name":     {part("Content-Type: application/pdf; name*=iso-8859-1''HIDDEN.exe\r\nContent-Disposition: attachment; filename=plan.pdf"), "file name is not readable"},
		"part starts with a space": {mixed + "--b\r\n Hidden\r\n\r\nHello\r\n" + end, "starts with a space"},
		"part starts with a tab":   {mixed + "--b\r\n\tHidden\r\nContent-Type: text/plain\r\n\r\nHello\r\n" + end, "starts with a space"},
		"type text":                {part("Content-Type: text"), "Content-Type is not readable"},
		"type html at top":         {"Content-Type: html\r\n\r\nHello", "Content-Type is not readable"},
		"nameless program":         {part("Content-Type: application/octet-stream"), "no file name"},
		"direction in subject":     {"Subject: =?UTF-8?Q?a=E2=80=AEb?=\r\n\r\nHello", "subject contains"},
		"line break in subject":    {"Subject: =?UTF-8?Q?a=0Ab?=\r\n\r\nHello", "subject contains"},
		"direction character":      {part("Content-Type: application/pdf\r\nContent-Disposition: attachment; filename*=UTF-8''a%E2%80%AEfdp.exe"), "direction characters"},
		"control character":        {part("Content-Type: application/pdf\r\nContent-Disposition: attachment; filename*=UTF-8''a%0Ab.pdf"), "direction characters"},
		"unknown character set":    {"Content-Type: text/html; charset=unknown-charset\r\n\r\nHello", "character set"},
		"broken character":         {"Content-Type: text/html; charset=utf-8\r\n\r\nbad \xff byte", "cannot be decoded"},
		"unknown encoding":         {"Content-Transfer-Encoding: x-unknown\r\n\r\nHello", "unknown transfer encoding"},
		"broken base64":            {"Content-Transfer-Encoding: base64\r\n\r\naGVsbG8=aGVs!", "cannot be decoded"},
		"lone carriage return":     {"\r\nHello\rHidden", "control characters"},
		"unreadable address":       {"Cc: not an address\r\n\r\nHello", "address is not readable"},
	} {
		mailbox := newDraftMailbox()
		mailbox.raw = "To: bob@example.com\r\n" + tc.raw

		_, err := runDraftOperation(t, mailbox, "mail_draft_review", map[string]string{"account_id": "account-1", "draft_id": "draft-1"})
		if err == nil || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("%s: review: err = %v, want %q", name, err, tc.reason)
			continue
		}

		requireSafeError(t, err, mcpcontract.InvalidInput)

		if _, err = runDraftOperation(t, mailbox, "mail_draft_send", sendDraftArgs(draftDigest("thread-1", []byte(mailbox.raw)))); err == nil || len(mailbox.sent) != 0 {
			t.Errorf("%s: send: err = %v, sent = %d", name, err, len(mailbox.sent))
		}
	}
}

func TestDraftSendLeavesATraceBeforeAndAfter(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status int
		digest string
		want   []string
	}{
		"guard stop": {want: []string{"mail draft send requested"}},
		"sent":       {want: []string{"mail draft send requested", "mail draft sent"}},
		"unclear":    {status: http.StatusBadGateway, want: []string{"mail draft send requested"}},
		"changed":    {digest: strings.Repeat("a", digestHexLength), want: []string{"mail draft send requested"}},
	} {
		mailbox := newDraftMailbox()
		digest := reviewDraft(t, mailbox).ContentDigest

		mailbox.sendStatus = tc.status
		if name == "guard stop" {
			mailbox.sentReads.sentList = `{"messages":[{"id":"prior"}]}`
			mailbox.sentReads.sentMetadata = map[string]string{"/gmail/v1/users/me/messages/prior": `{"id":"prior","internalDate":"1000","payload":{"headers":[{"name":"To","value":"bob@example.com"},{"name":"Subject","value":"Café plan"}]}}`}
		}

		if tc.digest != "" {
			digest = tc.digest
		}

		var output bytes.Buffer

		mailbox.audit = slog.New(slog.NewJSONHandler(&output, nil))

		_, err := runDraftOperation(t, mailbox, "mail_draft_send", sendDraftArgs(digest))
		if name == "guard stop" {
			requireSafeError(t, err, mcpcontract.PreconditionFailed)

			if len(mailbox.sent) != 0 || strings.Contains(output.String(), "message_id") {
				t.Fatalf("guard refusal looked like success: %s", output.String())
			}
		}

		var messages []string

		for line := range strings.Lines(output.String()) {
			var entry map[string]string
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatal(err)
			}

			messages = append(messages, entry["msg"])

			if entry["approval_id"] != "approval-1" || entry["draft_id"] != "draft-1" || entry["content_digest"] != digest || (entry["message_id"] == "sent-1") != (entry["msg"] == "mail draft sent") {
				t.Errorf("%s: %s", name, line)
			}
		}

		if !slices.Equal(messages, tc.want) || strings.Contains(output.String(), "example.com") {
			t.Errorf("%s: log = %s", name, output.String())
		}
	}
}

func TestDraftSendSaysWhenNothingWasSent(t *testing.T) {
	t.Parallel()

	for status, want := range map[int]struct {
		category mcpcontract.ErrorCategory
		message  string
	}{
		http.StatusNotFound:           {mcpcontract.NotFound, "may already have been sent"},
		http.StatusForbidden:          {mcpcontract.Forbidden, "nothing was sent"},
		http.StatusServiceUnavailable: {mcpcontract.UpstreamFailure, "nothing was sent"},
	} {
		mailbox := newDraftMailbox()
		digest := reviewDraft(t, mailbox).ContentDigest
		mailbox.readStatus = status

		_, err := runDraftOperation(t, mailbox, "mail_draft_send", sendDraftArgs(digest))
		requireSafeError(t, err, want.category)

		if !strings.Contains(err.Error(), want.message) || len(mailbox.sent) != 0 {
			t.Errorf("HTTP %d: err = %v, sent = %d", status, err, len(mailbox.sent))
		}
	}
}

func TestStoredDraftChecksRealEnvelopeBeforeSending(t *testing.T) {
	for _, addr := range []string{"bob@example.com", "carol@example.com", "dave@example.com"} {
		t.Run(addr, func(t *testing.T) {
			m := newDraftMailbox()
			m.sentReads = *sentFixture(t, 72*time.Hour, "To", addr, "Re: Café plan").transport
			digest := reviewDraft(t, m).ContentDigest
			_, err := runDraftOperation(t, m, "mail_draft_send", sendDraftArgs(digest))
			requireSafeError(t, err, mcpcontract.PreconditionFailed)

			if len(m.sent) != 0 || !strings.Contains(err.Error(), "same subject") || !strings.Contains(m.sentReads.search.URL.Query().Get("q"), addr) {
				t.Fatalf("draft check %v: %v", m.sent, err)
			}
			args := map[string]any{
				"account_id": "account-1", "draft_id": "draft-1", "approval_id": "approval-1", "expected_content_digest": digest,
				"sent_approval": map[string]any{"message_ids": []string{"m1"}, "approval_ref": "D-0123", "reason": "different request"},
			}

			addMatches(&fixture{transport: &m.sentReads}, 2)
			_, err = runDraftOperation(t, m, "mail_draft_send", args)
			requireSafeError(t, err, mcpcontract.PreconditionFailed)

			if len(m.sent) != 0 || !strings.Contains(err.Error(), "m2") {
				t.Fatalf("unnamed match %v: %v", m.sent, err)
			}
			args["sent_approval"] = map[string]any{"message_ids": []string{"m1", "m2"}, "approval_ref": "D-0123", "reason": "different request"}
			out, err := runDraftOperation(t, m, "mail_draft_send", args)

			receipt, _ := json.Marshal(out)
			if err != nil || len(m.sent) != 1 || m.sent[0] != approvedDraft || !bytes.Contains(receipt, []byte(`"message_ids":["m1","m2"]`)) || !bytes.Contains(receipt, []byte(`"approval_ref":"D-0123"`)) || !bytes.Contains(receipt, []byte(`"approval_id":"approval-1"`)) {
				t.Fatalf("send result: %s %v", receipt, err)
			}
		})
	}
}

func TestStoredReplyChecksSourceInDraftThread(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		pass         bool
	}{
		{"verified", "<earlier@example.org>", true},
		{"unrelated", "<another@example.org>", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newDraftMailbox()
			m.raw = "In-Reply-To: <earlier@example.org>\r\n" + approvedDraft
			m.sentReads = *sentFixture(t, 96*time.Hour, "Cc", "dave@example.com", "Café plan").transport
			const path = "/gmail/v1/users/me/messages/m1"
			m.sentReads.sentMetadata[path] = strings.Replace(m.sentReads.sentMetadata[path], `"id":"m1"`, `"id":"m1","threadId":"thread-1"`, 1)
			m.thread = fmt.Sprintf(`{"id":"thread-1","messages":[{"id":"inbound","threadId":"thread-1","internalDate":"%d","payload":{"headers":[{"name":"From","value":"dave@example.com"},{"name":"Message-ID","value":%q}]}}]}`, now().Add(-72*time.Hour).UnixMilli(), tc.source)

			_, err := runDraftOperation(t, m, "mail_draft_send", sendDraftArgs(reviewDraft(t, m).ContentDigest))
			if tc.pass {
				if err != nil || len(m.sent) != 1 {
					t.Fatalf("reply: %v", err)
				}
			} else if err == nil || len(m.sent) != 0 || !strings.Contains(err.Error(), "same subject") || !strings.Contains(err.Error(), "m1 ") {
				t.Fatalf("expected same subject refusal for m1, got %v", err)
			}
		})
	}
}
