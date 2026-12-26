package mailworkflow

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/steipete/gogcli/internal/mcpcontract"
)

func sentFixture(t *testing.T, age time.Duration, field, recipient, subject string) *fixture {
	t.Helper()
	prior := now

	t.Cleanup(func() { now = prior })
	now = func() time.Time { return time.Date(2026, 10, 22, 16, 21, 0, 0, time.UTC) }
	f := newFixture("Signature")
	f.transport.sentList = `{"messages":[{"id":"m1"}],"resultSizeEstimate":1}`
	f.transport.sentMetadata = map[string]string{
		"/gmail/v1/users/me/messages/m1": fmt.Sprintf(`{"id":"m1","internalDate":"%d","payload":{"headers":[{"name":%q,"value":%q},{"name":"Subject","value":%q}]}}`, now().Add(-age).UnixMilli(), field, recipient, subject),
	}

	return f
}

func TestSentGuard(t *testing.T) {
	for _, tc := range []struct {
		name, field, recipient, subject, rule string
		age                                   time.Duration
	}{
		{"old same topic", "To", "bob@example.com", "RE: Fw: Fwd:  PROJECT    update", "same subject", 365 * 24 * time.Hour},
		{"other recipient", "Cc", "notbob@example.com", "Project update", "", time.Hour},
		{"recent different subject", "To", "BOB@example.com", "Different", "within 48h", 47 * time.Hour},
		{"older different subject", "Bcc", "bob@example.com", "Different", "", 48*time.Hour + time.Millisecond},
		{"October 22 rejected rewrite", "Cc", "A <other@example.org>, B <bob@example.com>", "Short version", "within 48h", 64 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := sentFixture(t, tc.age, tc.field, tc.recipient, tc.subject)

			in := validRequest()
			if tc.name == "October 22 rejected rewrite" {
				in.Subject = "Long version"
				in.Content = Content{Format: "plain", Plain: "Rejected rewrite"}
			}

			out, err := send(testContext(t, 4), f, identity(), SendInput{EmailRequest: in})
			if tc.rule != "" {
				if len(f.transport.writeBody) > 0 {
					t.Fatal("unexpected Gmail write")
				}

				requireSafeError(t, err, mcpcontract.PreconditionFailed)

				for _, part := range []string{"m1", now().Add(-tc.age).Format(time.RFC3339Nano), tc.subject, tc.rule} {
					if !strings.Contains(err.Error(), part) {
						t.Fatalf("missing %q in %v", part, err)
					}
				}
			} else if err != nil || out.Data.MessageID != "message-1" || len(f.transport.writeBody) == 0 {
				t.Fatalf("send: %v %v", out, err)
			}

			if f.transport.search == nil || !strings.Contains(f.transport.search.URL.Query().Get("q"), "bob@example.com") {
				t.Fatal("recipient missing from Sent search")
			}
		})
	}
}

func TestSentApprovalRechecksEveryMatch(t *testing.T) {
	for _, tc := range []struct {
		name, ids, ref string
		pass           bool
	}{
		{"covered", `["m1","m2"]`, "D-0123", true},
		{"new match", `["m1"]`, "D-0123", false},
		{"missing reference", `["m1","m2"]`, "  ", false},
		{"no IDs", `[]`, "D-0123", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := sentFixture(t, time.Hour, "Bcc", "bob@example.com", "Project update")
			addMatches(f, 2)
			raw := fmt.Sprintf(`{"account_id":"account-1","to":["bob@example.com"],"subject":"Project update","content":{"format":"plain","plain":"Test"},"sent_approval":{"message_ids":%s,"approval_ref":%q}}`, tc.ids, tc.ref)

			call, err := Operations(f)[2].Decode([]byte(raw))
			if tc.name == "missing reference" || tc.name == "no IDs" {
				requireSafeError(t, err, mcpcontract.InvalidInput)
				return
			}

			if err != nil {
				t.Fatal(err)
			}

			result, err := call.Run(testContext(t, 5), identity())
			if !tc.pass {
				requireSafeError(t, err, mcpcontract.PreconditionFailed)

				if !strings.Contains(err.Error(), "m2") || len(f.transport.writeBody) > 0 {
					t.Fatalf("new match must block: %v", err)
				}

				return
			}

			if err != nil || len(f.transport.requests) != 1 || f.transport.search == nil {
				t.Fatalf("expected a fresh check and one send: %v", err)
			}

			data, err := json.Marshal(result)
			if err != nil || !strings.Contains(string(data), `"approval_ref":"D-0123"`) || !strings.Contains(string(data), `"message_ids":["m1","m2"]`) {
				t.Fatalf("receipt: %s %v", data, err)
			}
		})
	}
}

func addMatches(f *fixture, n int) {
	const base = "/gmail/v1/users/me/messages/"
	var refs []string

	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("m%d", i)
		refs = append(refs, fmt.Sprintf(`{"id":%q}`, id))
		f.transport.sentMetadata[base+id] = strings.Replace(f.transport.sentMetadata[base+"m1"], "m1", id, 1)
	}
	f.transport.sentList = fmt.Sprintf(`{"messages":[%s],"resultSizeEstimate":%d}`, strings.Join(refs, ","), n)
}

func TestIncompleteSentReadNeverWrites(t *testing.T) {
	for _, tc := range []struct {
		name, list, metadata, failure string
		calls                         int64
	}{
		{"search failure", "", "", "/messages", 4},
		{"partial page", `{"messages":[{"id":"m1"}],"nextPageToken":"more"}`, "", "", 4},
		{"short page", `{"messages":[{"id":"m1"}],"resultSizeEstimate":2}`, "", "", 4},
		{"no result", `{}`, "", "", 4},
		{"bad list", `{"messages":[null]}`, "", "", 4},
		{"unreadable", "", `{"id":`, "", 4},
		{"get failure", "", "", "/messages/m1", 4},
		{"absent headers", "", `{"id":"m1","internalDate":"1234"}`, "", 4},
		{"partial header", "", `{"id":"m1","internalDate":"1234","payload":{"headers":[{"name":"To","value":"bob@example.com"},{"name":"Subject"}]}}`, "", 4},
		{"budget", "", "", "", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := sentFixture(t, 72*time.Hour, "To", "bob@example.com", "Different")

			f.transport.failurePath = tc.failure
			if tc.list != "" {
				f.transport.sentList = tc.list
			}

			if tc.metadata != "" {
				f.transport.sentMetadata["/gmail/v1/users/me/messages/m1"] = tc.metadata
			}
			_, err := send(testContext(t, tc.calls), f, identity(), SendInput{EmailRequest: validRequest()})
			requireSafeError(t, err, mcpcontract.PreconditionFailed)

			if len(f.transport.writeBody) > 0 || !strings.Contains(err.Error(), "Sent check failed") || !strings.Contains(err.Error(), "Safe to retry") {
				t.Fatalf("paths %v, error %v", f.transport.paths, err)
			}
		})
	}
}

func TestMixedRecipientsAndSenderAlias(t *testing.T) {
	for _, recipient := range []string{"alias@example.com", "second@example.org", "blind+tag@example.org"} {
		t.Run(recipient, func(t *testing.T) {
			f := sentFixture(t, 72*time.Hour, "Bcc", recipient, "=?utf-8?Q?Fwd=3A_Project_update?=")
			id := identity()
			id.Email = "owner@example.org"
			f.transport.customAlias = true
			f.transport.verificationStatus = "accepted"
			in := validRequest()
			in.From = "alice@example.com"
			in.To = []string{"Owner <OWNER@example.org>", "alias@example.com"}
			in.Cc = []string{"Second <second@example.org>"}
			in.Bcc = []string{"blind+tag@example.org", "alice@example.com"}
			_, err := send(testContext(t, 4), f, id, SendInput{EmailRequest: in})
			requireSafeError(t, err, mcpcontract.PreconditionFailed)

			if len(f.transport.writeBody) > 0 || !strings.Contains(err.Error(), "same subject") {
				t.Fatalf("unexpected result %v", err)
			}
			params := f.transport.search.URL.Query()

			q := params.Get("q")
			if params.Get("labelIds") != "SENT" || strings.Contains(strings.ToLower(q), "owner@example.org") {
				t.Fatalf("wrong search: %s", q)
			}

			for _, address := range []string{"alias@example.com", "second@example.org", "blind+tag@example.org", "alice@example.com"} {
				for _, field := range []string{"to", "cc", "bcc"} {
					if !strings.Contains(q, field+`:"`+address+`"`) {
						t.Fatalf("missing %s %s in %q", field, address, q)
					}
				}
			}
		})
	}
}

func TestSelfAlertsRemainRepeatable(t *testing.T) {
	f := newFixture("Signature")
	f.transport.failurePath = "/messages"
	in := validRequest()

	in.To = []string{"Me <ALICE@example.com>"}
	for range 2 {
		if _, err := send(testContext(t, 2), f, identity(), SendInput{EmailRequest: in}); err != nil {
			t.Fatal(err)
		}
	}

	if len(f.transport.requests) != 2 {
		t.Fatalf("alerts: %v", f.transport.paths)
	}
}

func TestSentReportLimitsDetails(t *testing.T) {
	f := sentFixture(t, time.Hour, "To", "bob@example.com", "Project update")
	addMatches(f, 11)
	_, err := send(testContext(t, 14), f, identity(), SendInput{EmailRequest: validRequest()})
	requireSafeError(t, err, mcpcontract.PreconditionFailed)

	if len(f.transport.writeBody) > 0 || strings.Count(err.Error(), "same subject, within 48h") != 10 || !strings.Contains(err.Error(), "1 more") || strings.Contains(err.Error(), "m11 ") {
		t.Fatal(err)
	}
}
