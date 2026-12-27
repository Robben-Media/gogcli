package mailworkflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steipete/gogcli/internal/mcpcontract"
)

// Exercise the wire contract, including the strict input decoder and the
// operation's audit logger, for both ways to send.
func runReviewedSend(t *testing.T, mode string, f *fixture, audit *bytes.Buffer, review map[string]any) (any, error) {
	t.Helper()

	logger := slog.New(slog.NewJSONHandler(audit, nil))

	if mode == "draft" {
		m := newDraftMailbox()
		m.sentReads = *f.transport
		m.audit = logger
		args := map[string]any{
			"account_id": "account-1", "draft_id": "draft-1", "approval_id": "approval-1",
			"expected_content_digest": reviewDraft(t, m).ContentDigest, "sent_approval": review,
		}

		out, err := runDraftOperation(t, m, "mail_draft_send", args)
		if (err != nil && len(m.sent) != 0) || (err == nil && len(m.sent) != 1) {
			t.Fatalf("draft writes=%d err=%v", len(m.sent), err)
		}

		return out, err
	}

	args := map[string]any{
		"account_id": "account-1", "to": []string{"bob@example.com"}, "subject": "Project update",
		"content": map[string]string{"format": "plain", "plain": "Test"}, "sent_approval": review,
	}

	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}

	call, err := Operations(f)[2].Decode(raw)
	if err != nil {
		return nil, err //nolint:wrapcheck // Preserve the decoder error for the test.
	}

	out, err := call.Run(mcpcontract.WithAudit(testContext(t, 32), logger), identity())
	if (err != nil && len(f.transport.requests) != 0) || (err == nil && len(f.transport.requests) != 1) {
		t.Fatalf("compose writes=%d err=%v", len(f.transport.requests), err)
	}

	return out, err //nolint:wrapcheck // Preserve the operation error for the test.
}

func TestSentReviewInput(t *testing.T) {
	for _, mode := range []string{"compose", "draft"} {
		for _, tc := range []struct {
			name   string
			fields map[string]any
			pass   bool
		}{
			{"reason only", map[string]any{"reason": "different request"}, true},
			{"both", map[string]any{"reason": "different request", "approval_ref": "D-0123"}, true},
			{"no reason", map[string]any{"approval_ref": "D-0123"}, false},
			{"empty", map[string]any{"reason": ""}, false},
			{"blank", map[string]any{"reason": "   ", "approval_ref": "D-0123"}, false},
			{"long", map[string]any{"reason": strings.Repeat("x", 257)}, false},
			{"blank reference", map[string]any{"reason": "different request", "approval_ref": " "}, false},
			{"invalid ID", map[string]any{"reason": "different request", "message_ids": []string{"bad@example.org"}}, false},
			{"no IDs", map[string]any{"reason": "different request", "message_ids": []string{}}, false},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := sentFixture(t, time.Hour, "To", "bob@example.com", "Prior")

				if tc.fields["message_ids"] == nil {
					tc.fields["message_ids"] = []string{"m1"}
				}

				var audit bytes.Buffer

				out, err := runReviewedSend(t, mode, f, &audit, tc.fields)
				if !tc.pass {
					requireSafeError(t, err, mcpcontract.InvalidInput)

					if audit.Len() != 0 || len(f.transport.requests) != 0 {
						t.Fatal("invalid input reached the send operation")
					}

					return
				}

				receipt, marshalErr := json.Marshal(out)
				if err != nil || marshalErr != nil || !bytes.Contains(receipt, []byte(`"message_ids":["m1"]`)) ||
					!bytes.Contains(receipt, []byte(`"reason":"different request"`)) ||
					bytes.Contains(receipt, []byte(`"approval_ref":"D-0123"`)) != (tc.name == "both") {
					t.Fatalf("receipt=%s err=%v", receipt, err)
				}
			})
		}
	}
}

func TestSentReviewAudit(t *testing.T) {
	for _, mode := range []string{"compose", "draft"} {
		for _, outcome := range []string{"sent", "refused", "multiline reason", "multiline reference"} {
			t.Run(mode+"/"+outcome, func(t *testing.T) {
				f := sentFixture(t, time.Hour, "To", "bob@example.com", "Secret subject")
				if outcome == "refused" {
					addMatches(f, 2)
				}

				review := map[string]any{
					"message_ids": []string{"m1"}, "reason": "private-reason@example.org", "approval_ref": "private-ref@example.org",
				}
				if outcome == "multiline reason" {
					review["reason"] = "private-reason@example.org\nforged"
				}

				if outcome == "multiline reference" {
					review["approval_ref"] = "private-ref@example.org\r\nforged"
				}

				var audit bytes.Buffer

				out, err := runReviewedSend(t, mode, f, &audit, review)
				for _, secret := range []string{"@", "private-", "forged", "Secret subject", "Project update", "approval_ref"} {
					if strings.Contains(audit.String(), secret) {
						t.Fatalf("free text leaked: %s", audit.String())
					}
				}

				switch outcome {
				case "sent":
					data, _ := json.Marshal(out)
					if err != nil || !bytes.Contains(data, []byte(`"reason":"private-reason@example.org"`)) {
						t.Fatalf("missing reason in receipt: %s %v", data, err)
					}
				case "refused":
					requireSafeError(t, err, mcpcontract.PreconditionFailed)
				default:
					requireSafeError(t, err, mcpcontract.InvalidInput)
					return
				}

				if audit.Len() == 0 {
					t.Fatal("missing audit line")
				}

				for line := range strings.Lines(audit.String()) {
					var entry struct {
						IDs     []string `json:"sent_message_ids"`
						Count   int      `json:"sent_message_count"`
						Present bool     `json:"sent_reason_present"`
					}
					if json.Unmarshal([]byte(line), &entry) != nil || !slices.Equal(entry.IDs, []string{"m1"}) || entry.Count != 1 || !entry.Present {
						t.Fatalf("missing safe audit fields: %s", line)
					}
				}
			})
		}
	}
}

func TestSentReviewReply(t *testing.T) {
	const (
		incoming = `{"id":"source-message","threadId":"thread-1","internalDate":"200","labelIds":["INBOX"],"payload":{"headers":[{"name":"From","value":"Bob <bob@example.com>"},{"name":"Cc","value":"carol@example.com"},{"name":"Message-ID","value":"<original@mail.example>"}]}}`
		draft    = `{"id":"unsent","threadId":"thread-1","internalDate":"400","labelIds":["DRAFT"]}`
		answer   = `{"id":"answer","threadId":"thread-1","internalDate":"300","labelIds":["SENT"],"payload":{"headers":[{"name":"From","value":"alice@example.com"}]}}`
		coworker = `{"id":"coworker","threadId":"thread-1","internalDate":"300","labelIds":["INBOX"],"payload":{"headers":[{"name":"From","value":"someone@robbenmedia.com"},{"name":"To","value":"bob@example.com"}]}}`
		tied     = `{"id":"other","threadId":"thread-1","internalDate":"200","labelIds":["INBOX"],"payload":{"headers":[{"name":"From","value":"bob@example.com"}]}}`
	)
	for _, mode := range []string{"compose", "draft"} {
		for _, tc := range []struct {
			name, messages, recipient string
			pass                      bool
		}{
			{"outside last", incoming, "bob@example.com", true},
			{"copied participant", draft + "," + incoming, "carol@example.com", true},
			{"new recipient", incoming, "dave@example.com", false},
			{"already answered", answer + "," + incoming, "bob@example.com", false},
			{"colleague answered", coworker + "," + incoming, "bob@example.com", false},
			{"same timestamp", incoming + "," + tied, "bob@example.com", false},
			{"incomplete", incoming + ",null", "bob@example.com", false},
			{"unreadable", "", "bob@example.com", false},
			{"missing source", strings.ReplaceAll(incoming, "source-message", "different"), "bob@example.com", false},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				thread := `{"id":"thread-1","messages":[` + tc.messages + `]}`
				if tc.name == "missing source" {
					thread = strings.ReplaceAll(thread, "original@mail.example", "different@mail.example")
				}
				f := sentFixture(t, time.Hour, "To", tc.recipient, "Project update")
				m := newDraftMailbox()

				var (
					err      error
					searches []string
				)

				if mode == "compose" {
					f.transport.sentMetadata["/gmail/v1/users/me/threads/thread-1"] = thread
					in := validRequest()
					in.Cc = []string{"carol@example.com"}
					in.Bcc = []string{"dave@example.com"}
					in.Reply = &ReplyContext{SourceMessageID: "source-message", ThreadID: "thread-1", ExpectedSubject: in.Subject}
					_, err = send(testContext(t, 8), f, identity(), SendInput{EmailRequest: in})
					searches = f.transport.searches
				} else {
					m.raw = "In-Reply-To: <original@mail.example>\r\n" + strings.Replace(approvedDraft, "=?UTF-8?Q?Caf=C3=A9_plan?=", "Project update", 1)
					m.thread = thread
					m.sentReads = *f.transport
					_, err = runDraftOperation(t, m, "mail_draft_send", sendDraftArgs(reviewDraft(t, m).ContentDigest))
					searches = m.sentReads.searches
				}

				if tc.pass {
					if err != nil || len(m.sent)+len(f.transport.requests) != 1 {
						t.Fatalf("reply failed: %v", err)
					}
				} else {
					requireSafeError(t, err, mcpcontract.PreconditionFailed)

					if len(m.sent)+len(f.transport.requests) != 0 || !strings.Contains(err.Error(), "same subject, within 48h") {
						t.Fatalf("both checks must apply: %v", err)
					}
				}

				if len(searches) != 2 {
					t.Fatalf("missing search for added recipient: %v", searches)
				}

				for _, q := range searches {
					if !strings.Contains(q, "dave@example.com") || tc.pass && (strings.Contains(q, "bob@example.com") || strings.Contains(q, "carol@example.com")) {
						t.Fatalf("incorrect reply participants: %s", q)
					}
				}
			})
		}
	}
}

func TestSentReviewCandidates(t *testing.T) {
	for _, tc := range []struct {
		name, marked, wantID string
		size                 int
	}{
		{"over budget", "sent_unread_ids", "m29", 35},
		{"broken header", "sent_unreadable_ids", "m1", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := sentFixture(t, 96*time.Hour, "To", "bob@example.com", "Project update")
			addMatches(f, tc.size)

			const path = "/gmail/v1/users/me/messages/m1"
			if tc.size == 1 {
				f.transport.sentMetadata[path] = strings.Replace(f.transport.sentMetadata[path], "bob@example.com", "bad <", 1)
			}
			_, err := send(testContext(t, 32), f, identity(), SendInput{EmailRequest: validRequest()})
			requireSafeError(t, err, mcpcontract.PreconditionFailed)

			if !strings.Contains(err.Error(), "Review these IDs in Sent, then name them in sent_approval.") {
				t.Fatalf("missing review instructions: %v", err)
			}

			data, _ := json.Marshal(err)

			var report map[string]json.RawMessage

			if json.Unmarshal(data, &report) != nil || len(f.transport.requests) != 0 {
				t.Fatalf("expected refusal: %s", data)
			}

			var ids, marked []string
			if json.Unmarshal(report["sent_match_ids"], &ids) != nil || json.Unmarshal(report[tc.marked], &marked) != nil ||
				len(ids) != tc.size || len(marked) == 0 || marked[0] != tc.wantID || len(f.transport.paths) > 31 {
				t.Fatalf("incomplete review list: %s", data)
			}

			for i, id := range ids {
				if id != fmt.Sprintf("m%d", i+1) {
					t.Fatalf("unexpected ID %q", id)
				}
			}

			review := map[string]any{"message_ids": ids, "reason": "different request"}
			f.transport.paths = nil
			f.transport.failurePath = "/messages/m1"

			_, err = runReviewedSend(t, "compose", f, new(bytes.Buffer), review)
			if err != nil || len(f.transport.paths) != 4 || len(f.transport.searches) != 4 {
				t.Fatalf("expected two fresh lists without re-reading named IDs: %v %v", f.transport.paths, err)
			}
		})
	}
}

func TestSentReviewNeverCoversIncompleteSearch(t *testing.T) {
	f := sentFixture(t, time.Hour, "To", "bob@example.com", "Project update")
	f.transport.sentList = `{"messages":[{"id":"m1"}],"nextPageToken":"another"}`
	review := map[string]any{"message_ids": []string{"m1"}, "reason": "different request"}
	_, err := runReviewedSend(t, "compose", f, new(bytes.Buffer), review)
	requireSafeError(t, err, mcpcontract.BudgetExhausted)

	data, _ := json.Marshal(err)
	if len(f.transport.requests) != 0 || bytes.Contains(data, []byte("sent_match_ids")) {
		t.Fatalf("a partial list cannot be acknowledged: %s", data)
	}
}
