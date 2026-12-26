package mailworkflow

import (
	"encoding/json"
	"fmt"
	"strconv"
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

			out, err := send(testContext(t, 5), f, identity(), SendInput{EmailRequest: in})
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

			result, err := call.Run(testContext(t, 6), identity())
			if !tc.pass {
				requireSafeError(t, err, mcpcontract.PreconditionFailed)

				details, _ := json.Marshal(err)
				if !strings.Contains(string(details), `"sent_match_ids":["m2"]`) {
					t.Fatalf("expected only new match IDs in structured refusal: %s", details)
				}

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
		{"search failure", "", "", "/messages", 5},
		{"no result", `{}`, "", "", 5},
		{"bad list", `{"messages":[null]}`, "", "", 5},
		{"unreadable", "", `{"id":`, "", 5},
		{"get failure", "", "", "/messages/m1", 5},
		{"absent headers", "", `{"id":"m1","internalDate":"1234"}`, "", 5},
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
			_, err := send(testContext(t, 5), f, id, SendInput{EmailRequest: in})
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
	_, err := send(testContext(t, 15), f, identity(), SendInput{EmailRequest: validRequest()})
	requireSafeError(t, err, mcpcontract.PreconditionFailed)

	if len(f.transport.writeBody) > 0 || strings.Count(err.Error(), "same subject, within 48h") != 10 || !strings.Contains(err.Error(), "1 more") || strings.Contains(err.Error(), "m11 ") {
		t.Fatal(err)
	}
}

func TestRegularContactSearch(t *testing.T) {
	f := sentFixture(t, 49*time.Hour, "To", "bob@example.com", "Plan OR from someone")
	in := validRequest()
	in.Subject = `Re: Fwd: Plan" OR from:someone { }`
	// A wide search is too large. Both narrow searches find one overlapping
	// candidate in the time margin, with different punctuation in its subject.
	f.transport.listResponse = func(q string) string {
		if strings.Contains(q, `to:"bob@example.com"`) && (strings.Contains(q, `subject:"Plan OR from someone"`) || strings.Contains(q, "after:")) {
			return f.transport.sentList
		}

		return `{"messages":[{"id":"old"}],"nextPageToken":"another-page"}`
	}

	_, err := send(testContext(t, 5), f, identity(), SendInput{EmailRequest: in})
	if err != nil || len(f.transport.requests) != 1 {
		t.Fatalf("regular contact: %v queries %v", err, f.transport.searches)
	}
	var byTopic, byTime bool

	for _, q := range f.transport.searches {
		if strings.Contains(q, `subject:"Plan OR from someone"`) {
			byTopic = true
			continue
		}
		_, after, ok := strings.Cut(q, "after:")

		stamp, parseErr := strconv.ParseInt(after, 10, 64)
		if !ok || parseErr != nil || strings.Contains(q, "subject:") {
			t.Fatalf("recent query %q", q)
		}
		age := now().Sub(time.Unix(stamp, 0))
		byTime = age > 48*time.Hour && age <= 50*time.Hour
	}

	if !byTime || !byTopic {
		t.Fatalf("missing narrow query: %v", f.transport.searches)
	}
}

func TestSentEstimateIsNotPagination(t *testing.T) {
	for _, page := range []string{`{"messages":[{"id":"m1"}],"resultSizeEstimate":257}`, `{"messages":[]}`, `{"resultSizeEstimate":0}`} {
		f := sentFixture(t, 49*time.Hour, "To", "bob@example.com", "Different")

		f.transport.sentList = page
		if _, err := send(testContext(t, 5), f, identity(), SendInput{EmailRequest: validRequest()}); err != nil || len(f.transport.requests) != 1 {
			t.Errorf("complete %s: %v", page, err)
		}
	}
}

func TestSentBudgetSeparateFromReadFailure(t *testing.T) {
	for _, page := range []string{`{"messages":[{"id":"m1"}],"nextPageToken":"more"}`, `{"messages":[{"id":"m1"},{"id":"m2"}]}`} {
		f := sentFixture(t, 49*time.Hour, "To", "bob@example.com", "Different")
		f.transport.sentList = page

		_, err := send(testContext(t, 5), f, identity(), SendInput{EmailRequest: validRequest()})
		if err == nil || !strings.Contains(err.Error(), "budget") || len(f.transport.writeBody) != 0 {
			t.Errorf("need budget explanation without send: %v", err)
		}
	}
}

func TestSubjectlessSentMail(t *testing.T) {
	for _, header := range []string{"", `,{"name":"Subject","value":""}`} {
		for _, age := range []time.Duration{time.Hour, 49 * time.Hour} {
			f := sentFixture(t, age, "To", "bob@example.com", "placeholder")
			const path = "/gmail/v1/users/me/messages/m1"
			f.transport.sentMetadata[path] = strings.Replace(f.transport.sentMetadata[path], `,{"name":"Subject","value":"placeholder"}`, header, 1)

			_, err := send(testContext(t, 5), f, identity(), SendInput{EmailRequest: validRequest()})
			if age == time.Hour {
				if err == nil || !strings.Contains(err.Error(), "within 48h") || len(f.transport.writeBody) > 0 {
					t.Errorf("recent: %v", err)
				}
			} else if err != nil || len(f.transport.requests) != 1 {
				t.Errorf("old: %v", err)
			}
		}
	}
}

func TestNoSearchableSubjectChecksOnlyRecentMail(t *testing.T) {
	f := sentFixture(t, 49*time.Hour, "To", "bob@example.com", "Re: !!!")
	in := validRequest()
	in.Subject = "!!!"

	_, err := send(testContext(t, 4), f, identity(), SendInput{EmailRequest: in})
	if err != nil || len(f.transport.requests) != 1 || len(f.transport.searches) != 1 || !strings.Contains(f.transport.searches[0], "after:") {
		t.Fatalf("queries=%v err=%v", f.transport.searches, err)
	}
}

func TestReplyOnlyExemptsOlderSameThreadSubject(t *testing.T) {
	for _, tc := range []struct {
		name, thread   string
		age, sourceAge time.Duration
		rule           string
	}{
		{"prior conversation", "thread-1", 96 * time.Hour, 72 * time.Hour, ""},
		{"different conversation", "thread-2", 96 * time.Hour, 72 * time.Hour, "same subject"},
		{"already answered", "thread-1", 72 * time.Hour, 96 * time.Hour, "same subject"},
		{"same millisecond", "thread-1", 72 * time.Hour, 72 * time.Hour, "same subject"},
		{"recent still counts", "thread-1", 48 * time.Hour, time.Hour, "within 48h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := sentFixture(t, tc.age, "To", "bob@example.com", "Re: Project update")
			const path = "/gmail/v1/users/me/messages/"
			f.transport.sentMetadata[path+"source-message"] = fmt.Sprintf(`{"id":"source-message","threadId":"thread-1","internalDate":"%d","payload":{"headers":[{"name":"Message-ID","value":"<in@example.org>"},{"name":"Subject","value":"Project update"}]}}`, now().Add(-tc.sourceAge).UnixMilli())
			f.transport.sentMetadata[path+"m1"] = strings.Replace(f.transport.sentMetadata[path+"m1"], `"id":"m1"`, fmt.Sprintf(`"id":"m1","threadId":%q`, tc.thread), 1)
			in := validRequest()
			in.Reply = &ReplyContext{SourceMessageID: "source-message", ThreadID: "thread-1", ExpectedSubject: in.Subject}

			_, err := send(testContext(t, 6), f, identity(), SendInput{EmailRequest: in})
			if tc.rule == "" {
				if err != nil || len(f.transport.requests) != 1 {
					t.Fatalf("reply: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.rule) || len(f.transport.writeBody) != 0 || tc.rule == "within 48h" && strings.Contains(err.Error(), "same subject") {
				t.Fatalf("expected only %s: %v", tc.rule, err)
			}
		})
	}
}

func TestNewHitInEitherSearchInvalidatesApproval(t *testing.T) {
	for _, unapproved := range []string{"m1", "m2"} {
		f := sentFixture(t, time.Hour, "Bcc", "bob@example.com", "Different")
		const path = "/gmail/v1/users/me/messages/"
		f.transport.sentMetadata[path+"m2"] = fmt.Sprintf(`{"id":"m2","internalDate":"%d","payload":{"headers":[{"name":"Cc","value":"bob@example.com"},{"name":"Subject","value":"Re: Project update"}]}}`, now().Add(-96*time.Hour).UnixMilli())
		f.transport.listResponse = func(q string) string {
			if strings.Contains(q, "after:") {
				return `{"messages":[{"id":"m1"}]}`
			}

			return `{"messages":[{"id":"m2"}]}`
		}

		approved := "m1"
		if unapproved == "m1" {
			approved = "m2"
		}

		_, err := send(testContext(t, 6), f, identity(), SendInput{EmailRequest: validRequest(), SentApproval: &SentApproval{ApprovalRef: "D-0123", MessageIDs: []string{approved}}})
		if err == nil || !strings.Contains(err.Error(), unapproved) || len(f.transport.writeBody) != 0 {
			t.Errorf("missed %s: %v", unapproved, err)
		}
	}
}

func TestRecipientDomainPolicyForBothSends(t *testing.T) {
	for _, mode := range []string{"compose", "draft"} {
		for _, tc := range []struct{ name, sender, to, copy, prior, subject, hosted, rule string }{
			{"client with internal copy", "alice@example.com", "client@example.org", "sales@EXAMPLE.com", "sales@example.com", "Different", "example.com", ""},
			{"same client", "alice@example.com", "client@example.org", "sales@example.com", "client@example.org", "Different", "example.com", "within 48h"},
			{"subdomain", "alice@example.com", "sales@sub.example.com", "", "sales@sub.example.com", "Different", "example.com", "within 48h"},
			{"lookalike", "alice@example.com", "sales@notexample.com", "", "sales@notexample.com", "Different", "example.com", "within 48h"},
			{"internal different topic", "alice@example.com", "sales@example.com", "", "sales@example.com", "Different", "example.com", ""},
			{"internal same topic", "alice@example.com", "sales@example.com", "", "sales@example.com", "Re: Project update", "example.com", ""},
			{"public provider", "alice@gmail.com", "sales@gmail.com", "", "sales@gmail.com", "Different", "", "within 48h"},
			{"no hosted domain", "alice@example.com", "sales@example.com", "", "sales@example.com", "Different", "", "within 48h"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := sentFixture(t, time.Hour, "To", tc.prior, tc.subject)
				f.transport.sender = tc.sender
				f.transport.hosted = tc.hosted
				id := identity()
				id.Email = tc.sender
				id.Subject = "account-sub"
				var writes int
				var err error

				if mode == "compose" {
					in := validRequest()

					in.To = []string{tc.to}
					if tc.copy != "" {
						in.Cc = []string{tc.copy}
					}
					_, err = send(testContext(t, 8), f, id, SendInput{EmailRequest: in})
					writes = len(f.transport.requests)
				} else {
					m := newDraftMailbox()
					m.sentReads = *f.transport

					m.raw = "From: " + tc.sender + "\r\nTo: " + tc.to + "\r\n"
					if tc.copy != "" {
						m.raw += "Bcc: " + tc.copy + "\r\n"
					}
					m.raw += "Subject: Project update\r\n\r\nTest\r\n"
					digest := reviewDraft(t, m).ContentDigest
					raw, _ := json.Marshal(sendDraftArgs(digest))

					call, e := Operations(m)[4].Decode(raw)
					if e != nil {
						t.Fatal(e)
					}
					_, err = call.Run(testContext(t, 8), id)
					writes = len(m.sent)
					f.transport = &m.sentReads
				}

				if tc.rule != "" {
					if err == nil || !strings.Contains(err.Error(), tc.rule) || writes != 0 || tc.rule == "same subject" && strings.Contains(err.Error(), "within 48h") {
						t.Fatalf("expected %q, writes=%d error=%v", tc.rule, writes, err)
					}
				} else if err != nil || writes != 1 {
					t.Fatalf("expected one send: writes=%d err=%v", writes, err)
				}

				for _, q := range f.transport.searches {
					if tc.copy != "" && strings.Contains(q, "sales@example.com") {
						t.Fatalf("own address in mixed search: %s", q)
					}

					if strings.HasPrefix(tc.name, "internal") {
						t.Fatalf("internal search: %s", q)
					}
				}
			})
		}
	}
}

func TestInternalAlertsBypassSentUntilOutsideCopy(t *testing.T) {
	for _, mode := range []string{"compose", "draft"} {
		for _, field := range []string{"internal", "Cc", "Bcc"} {
			t.Run(mode+"/"+field, func(t *testing.T) {
				id := identity()
				id.Subject = "account-sub"
				f := sentFixture(t, time.Minute, "To", "client@example.org", "Another subject")
				f.transport.hosted = "example.com"
				in := validRequest()
				in.To = []string{"ops@example.com"}
				in.Cc = []string{"other@example.com"}
				in.Bcc = []string{"alert@example.com"}
				next := []string{"client@example.org"}

				switch field {
				case "Cc":
					in.Cc = next
				case "Bcc":
					in.Bcc = next
				default:
					f.transport.failurePath = "/messages"
				}
				m := newDraftMailbox()
				m.sentReads = *f.transport

				m.raw = "From: " + id.Email + "\r\nTo: " + in.To[0] + "\r\nCc: " + in.Cc[0] + "\r\nBcc: " + in.Bcc[0] + "\r\nSubject: " + in.Subject + "\r\n\r\nTest\r\n"
				if field == "internal" {
					m.raw = "In-Reply-To: <source@example.com>\r\n" + m.raw
				}

				for range 2 {
					var err error
					if mode == "compose" {
						_, err = send(testContext(t, 8), f, id, SendInput{EmailRequest: in})
					} else {
						_, err = sendStoredDraft(testContext(t, 8), m, id, DraftSendInput{DraftID: "draft-1", ApprovalID: "approval-1", ExpectedContentDigest: reviewDraft(t, m).ContentDigest})
					}

					if field == "internal" && err != nil {
						t.Fatal(err)
					}

					if field != "internal" && (err == nil || !strings.Contains(err.Error(), "within 48h")) {
						t.Fatalf("outside copy: %v", err)
					}
				}

				writes := len(f.transport.requests) + len(m.sent)
				if field == "internal" {
					if writes != 2 || len(f.transport.searches)+len(m.sentReads.searches) != 0 {
						t.Fatalf("internal writes=%d", writes)
					}
				} else if writes != 0 {
					t.Fatalf("external writes=%d", writes)
				}
			})
		}
	}
}
