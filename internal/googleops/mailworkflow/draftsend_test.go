package mailworkflow

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	native "github.com/steipete/gogcli/internal/googleapi"
	"github.com/steipete/gogcli/internal/mcpcontract"
)

const (
	approvedDraft = "From: Alice <alice@example.com>\r\nTo: bob@example.com\r\nCc: carol@example.com\r\nBcc: dave@example.com\r\nSubject: =?UTF-8?Q?Caf=C3=A9_plan?=\r\n\r\nApproved text\r\n"
	editedDraft   = "From: Alice <alice@example.com>\r\nTo: mallory@example.com\r\nSubject: Other\r\n\r\nEdited text\r\n"
)

// draftMailbox behaves like Gmail for one stored draft: drafts.send delivers the
// supplied message.raw when there is one, and otherwise whatever is stored then.
type draftMailbox struct {
	raw          string
	threadID     string
	editAfterGet string
	sendStatus   int
	sendResponse string
	sent         []string
	sentThreads  []string
	reads        int
	readStatus   int
}

func (m *draftMailbox) HTTPClient(_ context.Context, _ mcpcontract.Identity, opts mcpcontract.CallOptions) (*http.Client, error) {
	return &http.Client{Transport: &native.NativeRetryTransport{Base: m, Class: opts.Retry}}, nil
}

func (m *draftMailbox) RoundTrip(request *http.Request) (*http.Response, error) {
	status, body := http.StatusNotFound, `{"error":{"code":404}}`

	switch {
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

func runDraftOperation(t *testing.T, mailbox *draftMailbox, name string, args map[string]string) (any, error) {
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

		return call.Run(testContext(t, 8), identity()) //nolint:wrapcheck // Test helper returns the operation error unchanged.
	}

	return nil, invalid(name + " is not registered")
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
	if review.MessageID != "stored-1" || review.ThreadID != "thread-1" || review.To != "bob@example.com" || review.Cc != "carol@example.com" ||
		review.Bcc != "dave@example.com" || review.Subject != "Café plan" || !strings.Contains(review.From, "alice@example.com") {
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

	for _, approval := range []string{"", "  "} {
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
	if review.ReplyTo != "elsewhere@example.com" {
		t.Errorf("Reply-To = %q", review.ReplyTo)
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

func TestDraftReviewRefusesADraftThatCannotBeShownInFull(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"To: bob@example.com\r\nContent-Type: multipart/mixed\r\n\r\ntext\r\n",
		"To: bob@example.com\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\ncut off",
		"To: bob@example.com\r\nContent-Type: text/html; charset=unknown-charset\r\n\r\ntext\r\n",
		"To: bob@example.com\r\nContent-Type: text/html; charset=utf-8\r\n\r\nbad \xff byte\r\n",
		"To: bob@example.com\r\nContent-Transfer-Encoding: x-unknown\r\n\r\ntext\r\n",
	} {
		mailbox := newDraftMailbox()
		mailbox.raw = raw
		_, err := runDraftOperation(t, mailbox, "mail_draft_review", map[string]string{"account_id": "account-1", "draft_id": "draft-1"})
		requireSafeError(t, err, mcpcontract.InvalidInput)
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
