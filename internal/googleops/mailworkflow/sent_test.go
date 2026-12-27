package mailworkflow

import (
	"encoding/json"
	"fmt"
	"slices"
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
			id.Email = "owner@robbenmedia.com"
			f.transport.customAlias = true
			f.transport.verificationStatus = "accepted"
			in := validRequest()
			in.From = "alice@example.com"
			in.To = []string{"Owner <OWNER@robbenmedia.com>", "alias@example.com"}
			in.Cc = []string{"Second <second@example.org>"}
			in.Bcc = []string{"blind+tag@example.org", "alice@example.com"}
			_, err := send(testContext(t, 5), f, id, SendInput{EmailRequest: in})
			requireSafeError(t, err, mcpcontract.PreconditionFailed)

			if len(f.transport.writeBody) > 0 || !strings.Contains(err.Error(), "same subject") {
				t.Fatalf("unexpected result %v", err)
			}
			params := f.transport.search.URL.Query()

			q := params.Get("q")
			if params.Get("labelIds") != "SENT" || strings.Contains(strings.ToLower(q), "owner@robbenmedia.com") {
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

func TestSentReportLimitsDetails(t *testing.T) {
	f := sentFixture(t, time.Hour, "To", "bob@example.com", "Project update")
	addMatches(f, 11)
	_, err := send(testContext(t, 15), f, identity(), SendInput{EmailRequest: validRequest()})
	requireSafeError(t, err, mcpcontract.PreconditionFailed)

	if len(f.transport.writeBody) > 0 || strings.Count(err.Error(), "same subject, within 48h") != 10 || !strings.Contains(err.Error(), "1 more") || strings.Contains(err.Error(), "m11 ") {
		t.Fatal(err)
	}

	data, marshalErr := json.Marshal(err)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}

	var refusal struct {
		IDs []string `json:"sent_match_ids"`
	}
	if decodeErr := json.Unmarshal(data, &refusal); decodeErr != nil {
		t.Fatal(decodeErr)
	}

	want := []string{"m1", "m2", "m3", "m4", "m5", "m6", "m7", "m8", "m9", "m10", "m11"}
	if !slices.Equal(refusal.IDs, want) {
		t.Fatalf("sent_match_ids=%v, want %v", refusal.IDs, want)
	}
}

func TestRegularContactSearch(t *testing.T) {
	f := sentFixture(t, 49*time.Hour, "To", "bob@example.com", "Plan OR from someone")
	in := validRequest()
	in.Subject = `Re: Fwd: Plan" OR from:someone { }`
	// A wide search is too large. Both narrow searches find one overlapping
	// candidate in the time margin, with different punctuation in its subject.
	f.transport.listResponse = func(q string) string {
		if strings.Contains(q, `to:"bob@example.com"`) && (strings.Contains(q, `subject:("Plan" "OR")`) || strings.Contains(q, "after:")) {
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
		if strings.Contains(q, `subject:("Plan" "OR")`) {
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
		requireSafeError(t, err, mcpcontract.BudgetExhausted)

		if len(f.transport.writeBody) != 0 {
			t.Fatal("sent despite exhausted budget")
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

func TestAnyAgeSubjectSearch(t *testing.T) {
	const recipients = `{to:"bob@example.com" cc:"bob@example.com" bcc:"bob@example.com"}`

	for _, tc := range []struct{ subject, filter string }{
		{"Today's project notes", ` subject:("project" "notes")`},
		{"Project $9a update", ` subject:("Project" "update")`},
		{"Plan & budget - review", ` subject:("Plan" "budget" "review")`},
		{"[a:9] (Café) recap!", ` subject:("Café" "recap")`},
		{"2026", ""},
		{"2026-12", ""},
		{"Q4", ""},
		{"!!!", ""},
		{"📅", ""},
	} {
		t.Run(tc.subject, func(t *testing.T) {
			f := sentFixture(t, 72*time.Hour, "To", "bob@example.com", tc.subject)
			in := validRequest()
			in.Subject = tc.subject
			// A phrase search misses these messages. Only the exact expected
			// any-age query returns the old duplicate.
			f.transport.listResponse = func(q string) string {
				if q == recipients+tc.filter {
					return f.transport.sentList
				}

				return `{"resultSizeEstimate":0}`
			}
			_, err := send(testContext(t, 5), f, identity(), SendInput{EmailRequest: in})
			requireSafeError(t, err, mcpcontract.PreconditionFailed)

			if len(f.transport.writeBody) != 0 || !strings.Contains(err.Error(), "same subject") || !strings.Contains(err.Error(), "m1 ") {
				t.Fatalf("missed old duplicate: queries=%v err=%v", f.transport.searches, err)
			}
		})
	}
}

func TestRecipientOnlySubjectSearchBudget(t *testing.T) {
	for _, page := range []string{`{"messages":[{"id":"m1"}],"nextPageToken":"more"}`, `{"messages":[{"id":"m1"},{"id":"m2"}]}`} {
		f := sentFixture(t, 72*time.Hour, "To", "bob@example.com", "!!!")
		f.transport.listResponse = func(q string) string {
			if strings.Contains(q, "after:") {
				return `{"resultSizeEstimate":0}`
			}

			return page
		}
		in := validRequest()
		in.Subject = "!!!"
		_, err := send(testContext(t, 5), f, identity(), SendInput{EmailRequest: in})
		requireSafeError(t, err, mcpcontract.BudgetExhausted)

		if len(f.transport.writeBody) != 0 || !strings.Contains(err.Error(), "normal word") {
			t.Fatalf("expected subject guidance: %v", err)
		}
	}
}

func TestEmptyTopicChecksOnlyRecentMail(t *testing.T) {
	f := sentFixture(t, 72*time.Hour, "To", "bob@example.com", "Re:")
	in := validRequest()
	in.Subject = "Re: Fwd: Fw:"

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
	const (
		sender    = "alert-fixture@RobbenMedia.COM"
		team      = "copy-fixture@BuiltByRobben.COM"
		client    = "client@example.org"
		subdomain = "copy@x.builtbyrobben.com"
		lookalike = "copy@builtbyrobben.com.example"
	)
	for _, mode := range []string{"compose", "draft"} {
		for _, tc := range []struct {
			name, to, cc, bcc, prior, outside string
			searchDown                        bool
		}{
			{"repeated two-domain alert", sender + ", " + team, "", "", team, "", false},
			{"repeated alert during search outage", sender + ", " + team, "", "", team, "", true},
			{"internal copies", sender, team, "blind@robbenmedia.com", team, "", true},
			{"internal Cc does not block client", client, team, "", team, client, false},
			{"same client still blocked", client, team, "", client, client, false},
			{"external Cc", sender, client, team, client, client, false},
			{"external Bcc", sender, team, client, client, client, false},
			{"subdomain", subdomain, "", "", subdomain, subdomain, false},
			{"lookalike", lookalike, "", "", lookalike, lookalike, false},
			{"prefix lookalike", "copy@notrobbenmedia.com", "", "", "copy@notrobbenmedia.com", "copy@notrobbenmedia.com", false},
			{"public provider", "copy@gmail.com", "", "", "copy@gmail.com", "copy@gmail.com", false},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				id := identity()
				id.Subject = "account-sub"
				id.Email = sender
				f := sentFixture(t, 30*time.Second, "To", tc.prior, "Project update")

				f.transport.sender = sender
				if tc.searchDown {
					f.transport.failurePath = "/messages"
				}
				in := validRequest()
				in.To = strings.Split(tc.to, ", ")
				m := newDraftMailbox()
				m.sentReads = *f.transport

				m.raw = "From: " + sender + "\r\nTo: " + tc.to + "\r\n"
				if tc.cc != "" {
					in.Cc = []string{tc.cc}
					m.raw += "Cc: " + tc.cc + "\r\n"
				}

				if tc.bcc != "" {
					in.Bcc = []string{tc.bcc}
					m.raw += "Bcc: " + tc.bcc + "\r\n"
				}

				attempts := 1
				if tc.outside == "" {
					attempts = 2
					m.raw += "In-Reply-To: <source@example.com>\r\n"
				}
				m.raw += "Subject: " + in.Subject + "\r\n\r\nTest\r\n"
				blocked := tc.outside != "" && tc.prior == tc.outside

				for range attempts {
					var err error
					if mode == "compose" {
						_, err = send(testContext(t, 5), f, id, SendInput{EmailRequest: in})
					} else {
						_, err = sendStoredDraft(testContext(t, 5), m, id, DraftSendInput{DraftID: "draft-1", ApprovalID: "approval-1", ExpectedContentDigest: reviewDraft(t, m).ContentDigest})
					}

					if blocked {
						if err == nil || !strings.Contains(err.Error(), "within 48h") || !strings.Contains(err.Error(), "same subject") {
							t.Fatalf("expected both rules: %v", err)
						}
					} else if err != nil {
						t.Fatal(err)
					}
				}

				wantWrites := attempts
				if blocked {
					wantWrites = 0
				}

				if writes := len(f.transport.requests) + len(m.sent); writes != wantWrites {
					t.Fatalf("writes=%d, want %d", writes, wantWrites)
				}

				searches := slices.Concat(f.transport.searches, m.sentReads.searches)
				if tc.outside == "" {
					if len(searches) != 0 {
						t.Fatalf("internal search: %v", searches)
					}

					return
				}

				if len(searches) != 2 {
					t.Fatalf("expected two searches: %v", searches)
				}

				for _, q := range searches {
					if !strings.Contains(q, tc.outside) || strings.Contains(q, "@builtbyrobben.com\"") || strings.Contains(q, "@robbenmedia.com\"") {
						t.Fatalf("wrong search: %s", q)
					}
				}
			})
		}
	}
}

func TestBlankRecipientHeaders(t *testing.T) {
	for _, value := range []string{"bob@example.com", ""} {
		f := sentFixture(t, 72*time.Hour, "To", value, "Project update")
		const path = "/gmail/v1/users/me/messages/m1"
		f.transport.sentMetadata[path] = strings.Replace(f.transport.sentMetadata[path], `{"name":"Subject"`, `{"name":"Cc","value":" "},{"name":"Bcc","value":""},{"name":"Subject"`, 1)
		_, err := send(testContext(t, 5), f, identity(), SendInput{EmailRequest: validRequest()})
		requireSafeError(t, err, mcpcontract.PreconditionFailed)

		want := "same subject"
		if value == "" {
			want = "Sent check failed"
		}

		if !strings.Contains(err.Error(), want) || len(f.transport.writeBody) > 0 {
			t.Errorf("To %q: want %q without a write, got %v", value, want, err)
		}
	}
}
