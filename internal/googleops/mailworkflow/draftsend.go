package mailworkflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"maps"
	"net/mail"
	"slices"
	"strings"

	gmailapi "google.golang.org/api/gmail/v1"

	native "github.com/steipete/gogcli/internal/googleapi"
	"github.com/steipete/gogcli/internal/mcpcontract"
)

const (
	draftReviewOperation = "mail_draft_review"
	draftSendOperation   = "mail_draft_send"
)

type DraftReviewInput struct {
	mcpcontract.Selection
	DraftID string `json:"draft_id"`
}

type DraftSendInput struct {
	mcpcontract.Selection
	DraftID               string `json:"draft_id"`
	ApprovalID            string `json:"approval_id" jsonschema:"ID of the message or record in which a person approved this draft; required. It is returned with the result for later comparison; the server cannot verify it"`
	ExpectedContentDigest string `json:"expected_content_digest" jsonschema:"content_digest that mail_draft_review returned for the approved draft; required. It ties the send to that content and is never proof of approval"`
}

// DraftReview identifies the draft's current content. Gmail replaces the message
// and its ID on every draft edit, so message_id names the body the digest covers.
type DraftReview struct {
	DraftID       string `json:"draft_id"`
	MessageID     string `json:"message_id" jsonschema:"Read the body with gmail_get_message; every draft edit gets a new message ID"`
	ThreadID      string `json:"thread_id,omitempty"`
	ContentDigest string `json:"content_digest" jsonschema:"Covers the complete MIME message, attachments included, and its thread"`
	From          string `json:"from,omitempty"`
	To            string `json:"to,omitempty"`
	Cc            string `json:"cc,omitempty"`
	Bcc           string `json:"bcc,omitempty"`
	ReplyTo       string `json:"reply_to,omitempty" jsonschema:"Where answers go when it differs from the sender"`
	Subject       string `json:"subject,omitempty"`
	RawSize       int    `json:"raw_size"`

	OtherHeaders []DraftHeader     `json:"other_headers" jsonschema:"Every header not shown above, such as Sender, In-Reply-To and References"`
	Bodies       []DraftBody       `json:"bodies" jsonschema:"Every text part in full. Plain text and HTML can differ, and recipients usually see the HTML"`
	Attachments  []DraftAttachment `json:"attachments" jsonschema:"Every part that is not in bodies, inline images included, and every named text part"`
}

type DraftHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type DraftBody struct {
	ContentType string `json:"content_type"`
	Text        string `json:"text"`
}

type DraftAttachment struct {
	Filename    string `json:"filename,omitempty"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
}

type DraftSentData struct {
	DraftID       string `json:"draft_id"`
	MessageID     string `json:"message_id"`
	ThreadID      string `json:"thread_id,omitempty"`
	ContentDigest string `json:"content_digest"`
	ApprovalID    string `json:"approval_id"`
}

type storedDraft struct {
	message *gmailapi.Message
	mime    []byte
	digest  string
}

func reviewStoredDraft(ctx context.Context, provider mcpcontract.ClientProvider, id mcpcontract.Identity, in DraftReviewInput) (mcpcontract.Result[DraftReview], error) {
	stored, err := loadDraft(ctx, provider, id, in.DraftID)
	if err != nil {
		return mcpcontract.Result[DraftReview]{}, err
	}

	parsed, err := mail.ReadMessage(bytes.NewReader(stored.mime))
	if err != nil {
		return mcpcontract.Result[DraftReview]{}, invalid("draft is not a readable email message")
	}

	parts, err := readDraftParts(parsed)
	if err != nil {
		return mcpcontract.Result[DraftReview]{}, invalid("draft text or attachments cannot be shown in full, so it cannot be reviewed here")
	}

	// Each header taken here is shown under its own name; the rest is listed.
	field := func(name string) string {
		values := parsed.Header[name]
		delete(parsed.Header, name)

		return decodeHeader(strings.Join(values, ", "))
	}

	review := DraftReview{
		DraftID:       in.DraftID,
		MessageID:     stored.message.Id,
		ThreadID:      stored.message.ThreadId,
		ContentDigest: stored.digest,
		From:          field("From"),
		To:            field("To"),
		Cc:            field("Cc"),
		Bcc:           field("Bcc"),
		ReplyTo:       field("Reply-To"),
		Subject:       field("Subject"),
		RawSize:       len(stored.mime),
		OtherHeaders:  []DraftHeader{},
		Bodies:        parts.bodies,
		Attachments:   parts.attachments,
	}

	for _, name := range slices.Sorted(maps.Keys(parsed.Header)) {
		for _, value := range parsed.Header[name] {
			review.OtherHeaders = append(review.OtherHeaders, DraftHeader{Name: name, Value: decodeHeader(value)})
		}
	}

	return mcpcontract.NewResult(id, review), nil
}

func sendStoredDraft(ctx context.Context, provider mcpcontract.ClientProvider, id mcpcontract.Identity, in DraftSendInput) (mcpcontract.Result[DraftSentData], error) {
	if err := requireBudget(ctx, 2); err != nil {
		return mcpcontract.Result[DraftSentData]{}, notSent(err)
	}

	stored, err := loadDraft(ctx, provider, id, in.DraftID)
	if err != nil {
		return mcpcontract.Result[DraftSentData]{}, notSent(err)
	}

	if subtle.ConstantTimeCompare([]byte(strings.ToLower(in.ExpectedContentDigest)), []byte(stored.digest)) != 1 {
		return mcpcontract.Result[DraftSentData]{}, &mcpcontract.Error{Category: mcpcontract.PreconditionFailed, Message: "draft changed after its review; it was not sent and needs a new review and approval"}
	}

	// Retries of the read can use up the budget.
	if err = requireBudget(ctx, 1); err != nil {
		return mcpcontract.Result[DraftSentData]{}, notSent(err)
	}

	api, err := service(ctx, provider, id, draftSendOperation)
	if err != nil {
		return mcpcontract.Result[DraftSentData]{}, notSent(err)
	}

	// Sending by ID alone would deliver whatever the draft holds at that moment.
	// Gmail sends the supplied MIME message instead, so an edit made after the
	// digest check cannot go out. Gmail then deletes the draft with that edit.
	// https://developers.google.com/workspace/gmail/api/guides/drafts#send_drafts
	sent, err := api.Users.Drafts.Send("me", &gmailapi.Draft{
		Id:      in.DraftID,
		Message: &gmailapi.Message{Raw: base64.RawURLEncoding.EncodeToString(stored.mime), ThreadId: stored.message.ThreadId},
	}).Context(ctx).Do()
	if err != nil {
		return mcpcontract.Result[DraftSentData]{}, sendFailure(native.NativeWritePublicError(err))
	}

	if sent == nil || blank(sent.Id) {
		return mcpcontract.Result[DraftSentData]{}, outcomeUnknown("Google returned no message ID; reconcile before repeating")
	}

	return mcpcontract.NewResult(id, DraftSentData{
		DraftID:       in.DraftID,
		MessageID:     sent.Id,
		ThreadID:      sent.ThreadId,
		ContentDigest: stored.digest,
		ApprovalID:    in.ApprovalID,
	}), nil
}

// notSent marks a failure that happened before Gmail was asked to send.
func notSent(err error) error {
	failure := native.NativePublicError(err)
	if failure.Category == mcpcontract.NotFound {
		return sendFailure(failure)
	}

	return &mcpcontract.Error{Category: failure.Category, Message: "nothing was sent: " + failure.Message, Retryable: failure.Retryable}
}

// sendFailure explains a missing draft: Gmail deletes a draft when it sends it,
// so a repeated call after a lost answer finds nothing.
func sendFailure(failure *mcpcontract.Error) error {
	if failure.Category != mcpcontract.NotFound {
		return failure
	}

	return &mcpcontract.Error{Category: mcpcontract.NotFound, Message: "draft not found; this call sent nothing, but the draft may already have been sent. Check the Sent folder first"}
}

func loadDraft(ctx context.Context, provider mcpcontract.ClientProvider, id mcpcontract.Identity, draftID string) (storedDraft, error) {
	api, err := service(ctx, provider, id, draftReviewOperation)
	if err != nil {
		return storedDraft{}, err
	}

	draft, err := api.Users.Drafts.Get("me", draftID).Format("raw").Context(ctx).Do()
	if err != nil {
		return storedDraft{}, native.NativePublicError(err)
	}

	if draft == nil || draft.Message == nil || blank(draft.Message.Raw) {
		return storedDraft{}, &mcpcontract.Error{Category: mcpcontract.UpstreamFailure, Message: "Google returned no draft content"}
	}

	mimeBytes, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(draft.Message.Raw, "="))
	if err != nil {
		return storedDraft{}, &mcpcontract.Error{Category: mcpcontract.UpstreamFailure, Message: "Google returned unreadable draft content"}
	}

	hash := sha256.New()
	writeHash(hash, "draft", draft.Message.ThreadId, string(mimeBytes))

	return storedDraft{message: draft.Message, mime: mimeBytes, digest: hex.EncodeToString(hash.Sum(nil))}, nil
}

func validateDraftReview(in DraftReviewInput) error {
	return validateID("draft_id", in.DraftID)
}

func validateDraftSend(in DraftSendInput) error {
	if err := validateID("draft_id", in.DraftID); err != nil {
		return err
	}

	if err := validateID("approval_id", in.ApprovalID); err != nil {
		return err
	}

	if in.ExpectedContentDigest == "" {
		return invalid("expected_content_digest is required")
	}

	return validateExpectedDigest(in.ExpectedContentDigest)
}
