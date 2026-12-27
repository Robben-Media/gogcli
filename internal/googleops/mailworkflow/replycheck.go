package mailworkflow

import (
	"context"
	"mime"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/html/charset"
	gmailapi "google.golang.org/api/gmail/v1"
)

// Compose identifies the parent by Gmail ID. Stored MIME has its RFC Message-ID.
type replySource struct {
	threadID  string
	messageID string
	parent    string
}

func draftReplySource(stored storedDraft) replySource {
	var parent string

	for _, h := range stored.content.headers {
		if strings.EqualFold(h.Name, "In-Reply-To") {
			if parent != "" || !messageIDPattern.MatchString(h.Value) {
				return replySource{}
			}
			parent = h.Value
		}
	}

	if parent == "" {
		return replySource{}
	}

	return replySource{threadID: stored.message.ThreadId, parent: parent}
}

// A thread lookup grants an exception only. If it fails, the ordinary Sent
// rules still apply to every outside recipient.
func replyParticipants(ctx context.Context, client *http.Client, source replySource) []string {
	if blank(source.threadID) || requireBudget(ctx, 2) != nil {
		return nil
	}

	query := url.Values{
		"format": {"metadata"}, "metadataHeaders": {"Message-ID", "From", "To", "Cc", "Bcc"},
		"fields": {"id,messages(id,threadId,internalDate,labelIds,payload(headers))"},
	}
	endpoint := "https://gmail.googleapis.com/gmail/v1/users/me/threads/" + url.PathEscape(source.threadID)
	var thread struct {
		ID            string
		Messages      []*gmailapi.Message
		NextPageToken string
	}

	if !readMetadata(ctx, client, endpoint+"?"+query.Encode(), &thread) || thread.ID != source.threadID || thread.NextPageToken != "" {
		return nil
	}

	latest := latestReplyMessage(thread.Messages, source)
	if latest == nil || slices.Contains(latest.LabelIds, "SENT") {
		return nil
	}

	return outsideParticipants(latest)
}

func latestReplyMessage(messages []*gmailapi.Message, source replySource) *gmailapi.Message {
	var latest *gmailapi.Message
	var tied bool
	parents := 0

	for _, msg := range messages {
		if msg == nil || msg.ThreadId != source.threadID {
			return nil
		}

		if slices.Contains(msg.LabelIds, "DRAFT") {
			continue
		}

		if blank(msg.Id) || msg.InternalDate <= 0 || msg.Payload == nil || len(msg.Payload.Headers) == 0 {
			return nil
		}

		if msg.Id == source.messageID {
			parents++
		}

		for _, h := range msg.Payload.Headers {
			if h == nil || blank(h.Name) {
				return nil
			}

			if source.parent != "" && strings.EqualFold(h.Name, "Message-ID") && strings.TrimSpace(h.Value) == source.parent {
				parents++
			}
		}

		switch {
		case latest == nil || msg.InternalDate > latest.InternalDate:
			latest, tied = msg, false
		case msg.InternalDate == latest.InternalDate:
			tied = true
		}
	}

	if parents != 1 || tied {
		return nil
	}

	return latest
}

func outsideParticipants(msg *gmailapi.Message) []string {
	parser := mail.AddressParser{WordDecoder: &mime.WordDecoder{CharsetReader: charset.NewReaderLabel}}
	var participants []string
	var sender bool

	for _, h := range msg.Payload.Headers {
		field := strings.ToLower(h.Name)
		if field != "from" && field != "to" && field != "cc" && field != "bcc" {
			continue
		}

		if field != "from" && blank(h.Value) {
			continue
		}

		addresses, err := parser.ParseList(h.Value)
		if err != nil {
			return nil
		}

		if field == "from" {
			if sender || len(addresses) != 1 || internalRecipient(strings.ToLower(addresses[0].Address)) {
				return nil
			}
			sender = true
		}

		for _, addr := range addresses {
			participants = append(participants, strings.ToLower(addr.Address))
		}
	}

	if !sender {
		return nil
	}

	return participants
}
