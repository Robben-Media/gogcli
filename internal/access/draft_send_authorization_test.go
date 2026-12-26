package access

import (
	"testing"

	"github.com/steipete/gogcli/internal/mcpcontract"
)

func TestDraftReviewAndSendNeedTheirOwnRightPerCallerAndAccount(t *testing.T) {
	t.Parallel()

	const other = "other-caller"

	work := testIdentity("acct-work", "work@example.com", "workspace")
	work.Scopes = []string{mcpcontract.GmailModifyScope}
	personal := testIdentity("acct-personal", "me@example.com", "personal")
	personal.Scopes = []string{mcpcontract.GmailModifyScope}
	otherWork := testIdentity("acct-other", "other@example.com", "workspace")
	otherWork.Scopes = []string{mcpcontract.GmailModifyScope}
	otherWork.PrincipalID = other

	accounts := NewMemoryAccounts(work, personal, otherWork)
	olderRights := []string{"mail_compose_send", "mail_compose_draft", "google_gmail_users_drafts_send"}

	for operation, sibling := range map[string]string{"mail_draft_review": "mail_draft_send", "mail_draft_send": "mail_draft_review"} {
		definition, ok := mcpcontract.Lookup(operation)
		if !ok {
			t.Fatalf("%s is not in the catalog", operation)
		}

		check := func(name string, allow []string, grants []string, principal, account string, allowed bool) {
			t.Helper()

			snapshot := testSnapshot(allow...)
			snapshot.Grants[0].AccountIDs = []string{"acct-work"}
			snapshot.Grants[0].Operations = grants
			snapshot.Grants = append(snapshot.Grants, mcpcontract.Grant{
				PrincipalID: other, AccountIDs: []string{"acct-other"}, ClientNames: []string{"workspace"}, Operations: olderRights,
			})

			authorizer, err := NewAuthorizer(snapshot, accounts)
			if err != nil {
				t.Fatalf("%s: %s: %v", operation, name, err)
			}

			_, err = authorizer.Authorize(t.Context(), mcpcontract.Principal{ID: principal}, account, operation, definition.Actions)
			if allowed && err != nil || !allowed && !isForbidden(err) {
				t.Errorf("%s: %s: err = %v", operation, name, err)
			}
		}

		others := append([]string{sibling}, olderRights...)
		all := append([]string{operation}, others...)

		check("named caller and account", all, all, "local", "acct-work", true)
		check("not enabled", others, all, "local", "acct-work", false)
		check("other mail rights", all, others, "local", "acct-work", false)
		check("account without the grant", all, all, "local", "acct-personal", false)
		check("caller without the grant", all, all, other, "acct-other", false)

		// These patterns covered older mail operations before this one existed.
		for _, pattern := range []string{"gmail:workflow.draft", "gmail:workflow.draft.*", "gmail:workflow.*", "gmail:send", "gmail:reply", "gmail:read"} {
			check(pattern, all, []string{pattern}, "local", "acct-work", false)
		}
	}
}
