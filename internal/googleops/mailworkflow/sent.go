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
	"slices"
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
	sentID        = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,256}$`)
)

func topic(subject string) string {
	return subjectPrefix.ReplaceAllString(strings.Join(strings.Fields(subject), " "), "")
}

func checkFailed() error {
	return &mcpcontract.Error{Category: mcpcontract.PreconditionFailed, Message: "Sent check failed or incomplete. Nothing sent. Safe to retry the check before sending."}
}

func sentBudgetExceeded() error {
	return &mcpcontract.Error{Category: mcpcontract.BudgetExhausted, Message: "Sent search exceeds the read budget. Nothing sent. Safe to retry with enough budget."}
}

// Only words go inside Gmail's quoted phrase. Compare the original decoded
// subjects locally so that losing punctuation cannot turn a hit into a match.
func searchableTopic(subject string) string {
	return strings.Join(strings.FieldsFunc(topic(subject), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
	}), " ")
}

func sentCandidates(ctx context.Context, client *http.Client, recipients, phrase string, cutoff time.Time) ([]string, error) {
	// Gmail's after: is exclusive and expressed in whole seconds. Overlap
	// the cutoff and apply the exact test to each message's internalDate.
	queries := []string{recipients + " after:" + strconv.FormatInt(cutoff.Add(-time.Hour).Unix(), 10)}
	if phrase != "" {
		queries = append(queries, recipients+` subject:"`+phrase+`"`)
	}

	if requireBudget(ctx, int64(len(queries))+1) != nil {
		return nil, sentBudgetExceeded()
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
			return nil, sentBudgetExceeded()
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
	// Reserve the final write as well as a metadata read per unique ID.
	if requireBudget(ctx, int64(len(ids))+1) != nil {
		return nil, sentBudgetExceeded()
	}

	return ids, nil
}

// Only a verified source can exempt older messages in its own thread.
// A missing date or thread ID grants no exception.
type replySource struct {
	threadID string
	received int64
}

func mailDomain(address string) string {
	if i := strings.LastIndexByte(address, '@'); i > 0 {
		return strings.ToLower(address[i+1:])
	}

	return ""
}

// A shared suffix alone does not establish an organization. The existing
// OpenID connection identifies Workspace accounts by their hosted domain.
// A public mailbox or unrelated sendAs alias gets no domain exemption.
func internalDomain(ctx context.Context, client *http.Client, account mcpcontract.Identity, sender string, recipients []mailcompose.Address) (string, error) {
	domain := mailDomain(sender)
	if domain == "" || account.Subject == "" || domain == "gmail.com" || domain == "googlemail.com" {
		return "", nil
	}

	for _, addr := range recipients {
		if strings.EqualFold(addr.Email, account.Email) || mailDomain(addr.Email) != domain {
			continue
		}

		if requireBudget(ctx, 2) != nil {
			return "", sentBudgetExceeded()
		}

		var info struct {
			Subject      string `json:"sub"`
			HostedDomain string `json:"hd"`
		}
		if !readMetadata(ctx, client, "https://openidconnect.googleapis.com/v1/userinfo", &info) || info.Subject != account.Subject {
			return "", checkFailed()
		}

		if strings.EqualFold(info.HostedDomain, domain) {
			return domain, nil
		}

		break
	}

	return "", nil
}

// checkSent takes parsed envelope recipients, independent of how the MIME was
// produced. Use the selected account's non-replaying client for every request.
func checkSent(ctx context.Context, client *http.Client, account mcpcontract.Identity, sender, subject string, recipients []mailcompose.Address, reply func() (replySource, error), approval *SentApproval) ([]string, error) {
	domain, err := internalDomain(ctx, client, account, sender, recipients)
	if err != nil {
		return nil, err
	}
	wanted := make(map[string]bool)

	for _, addr := range recipients {
		email := strings.ToLower(addr.Email)
		if strings.EqualFold(email, account.Email) {
			continue
		}

		if blank(email) || strings.ContainsAny(email, "\"\\\r\n") {
			return nil, checkFailed()
		}

		if domain == "" || mailDomain(email) != domain {
			wanted[email] = true
		}
	}

	if len(wanted) == 0 {
		return nil, nil
	}

	// An internal-only draft also needs no thread read for the Sent check.
	source, err := reply()
	if err != nil {
		return nil, err
	}
	cutoff := now().Add(-48 * time.Hour)

	terms := make([]string, 0, 3*len(wanted))
	for email := range wanted {
		for _, field := range []string{"to", "cc", "bcc"} {
			terms = append(terms, field+`:"`+email+`"`)
		}
	}
	phrase := searchableTopic(subject)

	ids, err := sentCandidates(ctx, client, "{"+strings.Join(terms, " ")+"}", phrase, cutoff)
	if err != nil {
		return nil, err
	}

	if phrase == "" {
		subject = ""
	}

	var matches, uncovered, covered []string
	fields := url.Values{
		"format": {"metadata"}, "metadataHeaders": {"To", "Cc", "Bcc", "Subject"},
		"fields": {"id,threadId,internalDate,payload/headers"},
	}

	for _, id := range ids {
		var msg gmailapi.Message

		if !readMetadata(ctx, client, messagesURL+"/"+id+"?"+fields.Encode(), &msg) || msg.Id != id {
			return nil, checkFailed()
		}

		match, err := sentMatch(&msg, wanted, subject, cutoff, source)
		if err != nil {
			return nil, err
		}

		if match != "" && approval != nil && slices.Contains(approval.MessageIDs, id) {
			covered = append(covered, id)
		} else if match != "" {
			uncovered = append(uncovered, id)
			matches = append(matches, match)
		}
	}

	if len(matches) == 0 {
		return covered, nil
	}

	if len(matches) > maxReportedMatches {
		matches = append(matches[:maxReportedMatches], fmt.Sprintf("%d more matches omitted from the summary", len(matches)-maxReportedMatches))
	}

	return nil, &mcpcontract.Error{Category: mcpcontract.PreconditionFailed, SentMatchIDs: uncovered, Message: "Nothing sent. Review these uncovered Sent matches before using sent_approval: " + strings.Join(matches, "; ")}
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

func sentMatch(msg *gmailapi.Message, wanted map[string]bool, subject string, cutoff time.Time, source replySource) (string, error) {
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

	earlierReply := source.threadID != "" && msg.ThreadId == source.threadID && msg.InternalDate < source.received
	if !earlierReply && subject != "" && strings.EqualFold(topic(prior), topic(subject)) {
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
