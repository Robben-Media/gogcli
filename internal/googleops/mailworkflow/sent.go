package mailworkflow

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
	gmailapi "google.golang.org/api/gmail/v1"

	"github.com/steipete/gogcli/internal/mailcompose"
	"github.com/steipete/gogcli/internal/mcpcontract"
)

const (
	maxReportedMatches = 10
	messagesURL        = "https://gmail.googleapis.com/gmail/v1/users/me/messages"
)

var (
	subjectPrefix = regexp.MustCompile(`(?i)^(?:(?:re|fw|fwd)\s*:\s*)+`)
	lettersOnly   = regexp.MustCompile(`^\p{L}+$`)
	sentID        = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,256}$`)
)

func topic(subject string) string {
	return subjectPrefix.ReplaceAllString(strings.Join(strings.Fields(subject), " "), "")
}

func checkFailed() error {
	return &mcpcontract.Error{Category: mcpcontract.PreconditionFailed, Message: "Sent check failed or incomplete. Nothing sent. Safe to retry the check before sending."}
}

func sentBudgetExceeded() *mcpcontract.Error {
	return &mcpcontract.Error{Category: mcpcontract.BudgetExhausted, Message: "Sent search exceeds the read budget. Nothing sent. Safe to retry with enough budget."}
}

// Gmail can miss a whole phrase when the original subject has punctuation.
// Search for individual words and compare the full decoded subject locally.
func subjectFilter(normalized string) string {
	var words []string

	for _, word := range strings.Fields(normalized) {
		word = strings.TrimFunc(word, unicode.IsPunct)
		if lettersOnly.MatchString(word) {
			words = append(words, `"`+word+`"`)
		}
	}

	if len(words) == 0 {
		return ""
	}

	return "subject:(" + strings.Join(words, " ") + ")"
}

func sentCandidates(ctx context.Context, client *http.Client, recipients, normalized string, cutoff time.Time) ([]string, error) {
	// Gmail's after: is exclusive and expressed in whole seconds. Overlap
	// the cutoff and apply the exact test to each message's internalDate.
	queries := []string{recipients + " after:" + strconv.FormatInt(cutoff.Add(-time.Hour).Unix(), 10)}
	budgetErr := sentBudgetExceeded()

	if normalized != "" {
		query := recipients
		if filter := subjectFilter(normalized); filter != "" {
			query += " " + filter
		} else {
			budgetErr.Message += " A normal word made of letters in the subject lets Gmail narrow the search."
		}

		queries = append(queries, query)
	}

	if requireBudget(ctx, int64(len(queries))+1) != nil {
		return nil, budgetErr
	}
	seen := make(map[string]bool)
	var ids []string

	for _, q := range queries {
		query := url.Values{"labelIds": {"SENT"}, "includeSpamTrash": {"true"}, "maxResults": {"256"}, "q": {q}}

		var page struct {
			Messages           []*gmailapi.Message
			NextPageToken      string
			ResultSizeEstimate *int64
		}
		if !readMetadata(ctx, client, messagesURL+"?"+query.Encode(), &page) {
			return nil, checkFailed()
		}

		if page.NextPageToken != "" || len(page.Messages) > 256 {
			return nil, budgetErr
		}

		if page.Messages == nil && (page.ResultSizeEstimate == nil || *page.ResultSizeEstimate != 0) {
			return nil, checkFailed()
		}

		for _, ref := range page.Messages {
			if ref == nil || !sentID.MatchString(ref.Id) {
				return nil, checkFailed()
			}

			if !seen[ref.Id] {
				seen[ref.Id] = true
				ids = append(ids, ref.Id)
			}
		}
	}

	return ids, nil
}

// Recipients are parsed mailboxes, lowercased by checkSent. A subdomain
// or a domain with a similar suffix is still an outside recipient.
func internalRecipient(email string) bool {
	i := strings.LastIndexByte(email, '@')
	if i <= 0 {
		return false
	}

	switch email[i+1:] {
	case "robbenmedia.com", "builtbyrobben.com":
		return true
	default:
		return false
	}
}

// checkSent takes parsed envelope recipients, independent of how the MIME was
// produced. Use the selected account's non-replaying client for every request.
func checkSent(ctx context.Context, client *http.Client, subject string, recipients []mailcompose.Address, source replySource, approval *SentApproval) error {
	wanted := make(map[string]bool)

	for _, addr := range recipients {
		email := strings.ToLower(addr.Email)
		if internalRecipient(email) {
			continue
		}

		if blank(email) || strings.ContainsAny(email, "\"\\\r\n") {
			return checkFailed()
		}

		wanted[email] = true
	}

	if len(wanted) == 0 {
		return nil
	}

	for _, participant := range replyParticipants(ctx, client, source) {
		delete(wanted, participant)
	}

	if len(wanted) == 0 {
		return nil
	}
	cutoff := now().Add(-48 * time.Hour)

	terms := make([]string, 0, 3*len(wanted))
	for email := range wanted {
		for _, field := range []string{"to", "cc", "bcc"} {
			terms = append(terms, field+`:"`+email+`"`)
		}
	}
	normalized := topic(subject)

	ids, err := sentCandidates(ctx, client, "{"+strings.Join(terms, " ")+"}", normalized, cutoff)
	if err != nil {
		return err
	}

	// Always repeat the searches. A reviewed ID covers that immutable Gmail
	// message only. Any newly returned candidate must be checked independently.
	reviewed := make(map[string]bool)

	if approval != nil {
		for _, id := range approval.MessageIDs {
			reviewed[id] = true
		}
	}

	var report sentReport
	fields := url.Values{
		"format": {"metadata"}, "metadataHeaders": {"To", "Cc", "Bcc", "Subject"},
		"fields": {"id,internalDate,payload/headers"},
	}

	for _, id := range ids {
		if reviewed[id] {
			continue
		}

		// Reserve the final write. IDs are available only after every list
		// completed, so even a large result can be reviewed in a second call.
		if requireBudget(ctx, 2) != nil {
			report.unread = append(report.unread, id)
			report.add(id, id+" (unread: metadata budget)")

			continue
		}

		var msg gmailapi.Message
		if !readMetadata(ctx, client, messagesURL+"/"+id+"?"+fields.Encode(), &msg) || msg.Id != id {
			return checkFailed()
		}

		match, err := sentMatch(&msg, wanted, normalized, cutoff)
		if err != nil {
			report.unreadable = append(report.unreadable, id)
			report.add(id, id+" (unreadable metadata)")
		} else if match != "" {
			report.add(id, match)
		}
	}

	return report.refusal()
}

type sentReport struct {
	ids, unread, unreadable []string
	details                 []string
}

func (r *sentReport) add(id, detail string) {
	r.ids = append(r.ids, id)
	if len(r.details) < maxReportedMatches {
		r.details = append(r.details, detail)
	}
}

func (r *sentReport) refusal() error {
	if len(r.ids) == 0 {
		return nil
	}

	if omitted := len(r.ids) - len(r.details); omitted > 0 {
		r.details = append(r.details, fmt.Sprintf("%d more matches omitted from the summary", omitted))
	}

	message := "Nothing sent. Review these Sent candidates before using sent_approval: " + strings.Join(r.details, "; ")
	if len(r.unread)+len(r.unreadable) > 0 {
		message += fmt.Sprintf(". Sent check failed for %d unread and %d unreadable candidates. Review these IDs in Sent, then name them in sent_approval.", len(r.unread), len(r.unreadable))
	}

	return &mcpcontract.Error{
		Category: mcpcontract.PreconditionFailed, Message: message,
		SentMatchIDs: r.ids, SentUnreadIDs: r.unread, SentUnreadableIDs: r.unreadable,
	}
}

// Decode a bounded, complete response. The generated list type cannot
// distinguish a missing resultSizeEstimate from a genuine empty mailbox.
func readMetadata(ctx context.Context, client *http.Client, endpoint string, dst any) bool {
	const maxBytes = 1 << 20

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}

	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))

	return err == nil && len(data) <= maxBytes && utf8.Valid(data) && json.Unmarshal(data, dst) == nil
}

func sentMatch(msg *gmailapi.Message, wanted map[string]bool, normalized string, cutoff time.Time) (string, error) {
	if msg.InternalDate <= 0 || msg.Payload == nil {
		return "", checkFailed()
	}
	decoder := mime.WordDecoder{CharsetReader: charset.NewReaderLabel}
	parser := mail.AddressParser{WordDecoder: &decoder}
	var prior string
	var hasSubject, hasRecipient, same bool

	for _, h := range msg.Payload.Headers {
		if h == nil || blank(h.Name) {
			return "", checkFailed()
		}

		switch strings.ToLower(h.Name) {
		case "subject":
			decoded, err := decoder.DecodeHeader(h.Value)
			if hasSubject || err != nil {
				return "", checkFailed()
			}
			prior, hasSubject = decoded, true
		case "to", "cc", "bcc":
			if blank(h.Value) {
				continue
			}

			addresses, err := parser.ParseList(h.Value)
			if err != nil {
				return "", checkFailed()
			}

			for _, addr := range addresses {
				hasRecipient = true
				same = same || wanted[strings.ToLower(addr.Address)]
			}
		}
	}

	if !hasRecipient {
		return "", checkFailed()
	}

	if !same {
		return "", nil
	}
	at := time.UnixMilli(msg.InternalDate).UTC()

	var rules []string

	if normalized != "" && strings.EqualFold(topic(prior), normalized) {
		rules = append(rules, "same subject")
	}

	if !at.Before(cutoff) {
		rules = append(rules, "within 48h")
	}

	if len(rules) == 0 {
		return "", nil
	}

	// Keep even an unusually large external header within the tool error budget.
	if runes := []rune(prior); len(runes) > 255 {
		prior = string(runes[:255]) + "…"
	}

	return fmt.Sprintf("%s %s %q (%s)", msg.Id, at.Format(time.RFC3339Nano), prior, strings.Join(rules, ", ")), nil
}
