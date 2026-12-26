package mailworkflow

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	gmailapi "google.golang.org/api/gmail/v1"

	native "github.com/steipete/gogcli/internal/googleapi"
	"github.com/steipete/gogcli/internal/mailcompose"
	"github.com/steipete/gogcli/internal/mcpcontract"
)

const (
	draftReviewOperation = "mail_draft_review"
	draftSendOperation   = "mail_draft_send"
)

// Both IDs go to the log, so their form leaves no room for an address or text.
var (
	approvalIDPattern = regexp.MustCompile(`^[A-Za-z0-9:._-]{8,200}$`)
	draftIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

type DraftReviewInput struct {
	mcpcontract.Selection
	DraftID string `json:"draft_id"`
}

type DraftSendInput struct {
	SentApproval *SentApproval `json:"sent_approval,omitempty" jsonschema:"Name every approved Sent match and its approval reference. The check runs again. This assertion is never proof of human approval."`
	mcpcontract.Selection
	DraftID               string `json:"draft_id"`
	ApprovalID            string `json:"approval_id" jsonschema:"ID of the message or record in which a person approved this draft; required. 8 to 200 letters, digits or : . _ - without spaces. It is logged and returned for later comparison; the server cannot verify it"`
	ExpectedContentDigest string `json:"expected_content_digest" jsonschema:"content_digest that mail_draft_review returned for the approved draft; required. It ties the send to that content and is never proof of approval"`
}

// DraftReview identifies the draft's current content. Gmail replaces the message
// and its ID on every draft edit, so message_id names the body the digest covers.
type DraftReview struct {
	DraftID       string `json:"draft_id"`
	MessageID     string `json:"message_id" jsonschema:"Read the body with gmail_get_message; every draft edit gets a new message ID"`
	ThreadID      string `json:"thread_id,omitempty"`
	ContentDigest string `json:"content_digest" jsonschema:"Covers the complete MIME message, attachments included, and its thread"`
	Subject       string `json:"subject,omitempty"`
	RawSize       int    `json:"raw_size"`

	From    []mailcompose.Address `json:"from"`
	To      []mailcompose.Address `json:"to"`
	Cc      []mailcompose.Address `json:"cc"`
	Bcc     []mailcompose.Address `json:"bcc"`
	ReplyTo []mailcompose.Address `json:"reply_to" jsonschema:"Where answers go when it differs from the sender"`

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
	SentApproval  *SentApproval `json:"sent_approval,omitempty"`
	DraftID       string        `json:"draft_id"`
	MessageID     string        `json:"message_id"`
	ThreadID      string        `json:"thread_id,omitempty"`
	ContentDigest string        `json:"content_digest"`
	ApprovalID    string        `json:"approval_id"`
}

type storedDraft struct {
	message *gmailapi.Message
	mime    []byte
	content draftContent
	digest  string
}

func reviewStoredDraft(ctx context.Context, provider mcpcontract.ClientProvider, id mcpcontract.Identity, in DraftReviewInput) (mcpcontract.Result[DraftReview], error) {
	stored, err := loadDraft(ctx, provider, id, in.DraftID)
	if err != nil {
		return mcpcontract.Result[DraftReview]{}, err
	}

	content := stored.content

	return mcpcontract.NewResult(id, DraftReview{
		DraftID:       in.DraftID,
		MessageID:     stored.message.Id,
		ThreadID:      stored.message.ThreadId,
		ContentDigest: stored.digest,
		Subject:       content.subject,
		RawSize:       len(stored.mime),
		From:          content.addresses["From"],
		To:            content.addresses["To"],
		Cc:            content.addresses["Cc"],
		Bcc:           content.addresses["Bcc"],
		ReplyTo:       content.addresses["Reply-To"],
		OtherHeaders:  content.headers,
		Bodies:        content.bodies,
		Attachments:   content.attachments,
	}), nil
}

func sendStoredDraft(ctx context.Context, provider mcpcontract.ClientProvider, id mcpcontract.Identity, in DraftSendInput) (mcpcontract.Result[DraftSentData], error) {
	// Written before anything can go out, so a lost answer leaves a trace.
	record := slog.Group("", "approval_id", in.ApprovalID, "draft_id", in.DraftID, "content_digest", strings.ToLower(in.ExpectedContentDigest))
	mcpcontract.Audit(ctx, "mail draft send requested", record)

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

	client, err := mailClient(ctx, provider, id, draftSendOperation)
	if err != nil {
		return mcpcontract.Result[DraftSentData]{}, notSent(err)
	}

	api, err := gmailService(ctx, client)
	if err != nil {
		return mcpcontract.Result[DraftSentData]{}, notSent(err)
	}

	recipients := stored.content.addresses

	sender := id.Email
	if from := recipients["From"]; len(from) == 1 {
		sender = from[0].Email
	}

	covered, err := checkSent(ctx, client, id, sender, stored.content.subject, slices.Concat(recipients["To"], recipients["Cc"], recipients["Bcc"]),
		func() (replySource, error) { return draftReplySource(ctx, api, stored) }, in.SentApproval)
	if err != nil {
		return mcpcontract.Result[DraftSentData]{}, err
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

	mcpcontract.Audit(ctx, "mail draft sent", record, slog.String("message_id", sent.Id))

	return mcpcontract.NewResult(id, DraftSentData{
		DraftID:       in.DraftID,
		MessageID:     sent.Id,
		ThreadID:      sent.ThreadId,
		ContentDigest: stored.digest,
		ApprovalID:    in.ApprovalID,
		SentApproval:  in.SentApproval.receipt(covered),
	}), nil
}

// The stored MIME uses an RFC Message-ID, not the Gmail ID used by compose.
// Only a unique match in the actual draft thread grants the reply exception.
func draftReplySource(ctx context.Context, api *gmailapi.Service, stored storedDraft) (replySource, error) {
	threadID := stored.message.ThreadId
	var parent string

	for _, h := range stored.content.headers {
		if strings.EqualFold(h.Name, "In-Reply-To") {
			if parent != "" || !messageIDPattern.MatchString(h.Value) {
				return replySource{}, nil
			}
			parent = h.Value
		}
	}

	if parent == "" || blank(threadID) {
		return replySource{}, nil
	}

	if requireBudget(ctx, 2) != nil {
		return replySource{}, sentBudgetExceeded()
	}

	thread, err := api.Users.Threads.Get("me", threadID).Format("metadata").MetadataHeaders("Message-ID").
		Fields("id,messages(threadId,internalDate,payload(headers))").Context(ctx).Do()
	if err != nil || thread == nil || thread.Id != threadID || len(thread.Messages) == 0 {
		return replySource{}, checkFailed()
	}
	var source replySource

	for _, msg := range thread.Messages {
		if msg == nil || msg.ThreadId != threadID || msg.Payload == nil {
			return replySource{}, checkFailed()
		}

		for _, h := range msg.Payload.Headers {
			if h == nil {
				return replySource{}, checkFailed()
			}

			if strings.EqualFold(h.Name, "Message-ID") && strings.TrimSpace(h.Value) == parent {
				if source.threadID != "" || msg.InternalDate <= 0 {
					return replySource{}, checkFailed()
				}
				source = replySource{threadID: threadID, received: msg.InternalDate}
			}
		}
	}

	return source, nil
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

	content, err := parseDraft(mimeBytes)
	if err != nil {
		return storedDraft{}, err
	}

	return storedDraft{message: draft.Message, mime: mimeBytes, content: content, digest: draftDigest(draft.Message.ThreadId, mimeBytes)}, nil
}

func draftDigest(threadID string, content []byte) string {
	hash := sha256.New()
	writeHash(hash, "draft", threadID, string(content))

	return hex.EncodeToString(hash.Sum(nil))
}

func validateDraftReview(in DraftReviewInput) error {
	return validateDraftID(in.DraftID)
}

func validateDraftID(id string) error {
	if !draftIDPattern.MatchString(id) {
		return invalid("draft_id is required: at most 128 letters, digits, _ or -")
	}

	return nil
}

func validateDraftSend(in DraftSendInput) error {
	if err := validateDraftID(in.DraftID); err != nil {
		return err
	}

	if !approvalIDPattern.MatchString(in.ApprovalID) {
		return invalid("approval_id is required: 8 to 200 letters, digits or : . _ - without spaces")
	}

	if in.ExpectedContentDigest == "" {
		return invalid("expected_content_digest is required")
	}

	if err := validateSentApproval(in.SentApproval); err != nil {
		return err
	}

	return validateExpectedDigest(in.ExpectedContentDigest)
}
