package access

import (
	"testing"

	"github.com/steipete/gogcli/internal/mcpcontract"
)

func TestDraftSendNeedsItsOwnRightPerCallerAndAccount(t *testing.T) {
	t.Parallel()

	const (
		send   = "mail_draft_send"
		action = "gmail:workflow.draft.send"
	)

	work := testIdentity("acct-work", "work@example.com", "workspace")
	work.Scopes = []string{mcpcontract.GmailModifyScope}
	personal := testIdentity("acct-personal", "me@example.com", "personal")
	personal.Scopes = []string{mcpcontract.GmailModifyScope}

	otherMailRights := []string{"mail_compose_send", "mail_compose_draft", "mail_draft_review", "google_gmail_users_drafts_send"}
	granted := testSnapshot(append([]string{send}, otherMailRights...)...)
	granted.Grants[0].AccountIDs = []string{"acct-work"}

	for name, tc := range map[string]struct {
		snapshot Snapshot
		account  string
		allowed  bool
	}{
		"other mail rights do not include it": {testSnapshot(otherMailRights...), "acct-work", false},
		"account without the grant":           {granted, "acct-personal", false},
		"named caller and account":            {granted, "acct-work", true},
	} {
		authorizer, err := NewAuthorizer(tc.snapshot, NewMemoryAccounts(work, personal))
		if err != nil {
			t.Fatal(err)
		}

		_, err = authorizer.Authorize(t.Context(), mcpcontract.Principal{ID: "local"}, tc.account, send, []string{action})
		if tc.allowed && err != nil || !tc.allowed && !isForbidden(err) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
