package access

import (
	"errors"
	"testing"

	"github.com/steipete/gogcli/internal/mcpcontract"
)

func TestTagManagerPublishNeedsItsOwnRightAndScope(t *testing.T) {
	t.Parallel()

	const publish = "tagmanager_publish_version"

	editRights := []string{"google_tagmanager_accounts_containers_workspaces_tags_update", "google_tagmanager_accounts_containers_workspaces_create_version"}
	granted := testSnapshot(append([]string{publish}, editRights...)...)
	granted.Grants[0].AccountIDs = []string{"acct-work"}

	byPattern := func(pattern string) Snapshot {
		snapshot := testSnapshot(append([]string{publish}, editRights...)...)
		snapshot.Grants[0].Operations = []string{pattern}

		return snapshot
	}

	definition, ok := mcpcontract.Lookup(publish)
	if !ok {
		t.Fatal("publish is not in the catalog")
	}

	publishScopes := []string{mcpcontract.TagManagerEditScope, mcpcontract.TagManagerPublishScope}
	withoutGrant := granted
	withoutGrant.Grants = []mcpcontract.Grant{granted.Grants[0]}
	withoutGrant.Grants[0].Operations = editRights

	for name, tc := range map[string]struct {
		snapshot Snapshot
		account  string
		scopes   []string
		want     mcpcontract.ErrorCategory
	}{
		"edit rights do not include it":      {testSnapshot(editRights...), "acct-work", publishScopes, mcpcontract.Forbidden},
		"account without the grant":          {granted, "acct-personal", publishScopes, mcpcontract.Forbidden},
		"sign-in without publish scope":      {granted, "acct-work", publishScopes[:1], mcpcontract.InsufficientScope},
		"publish enabled, only edit granted": {withoutGrant, "acct-work", publishScopes, mcpcontract.Forbidden},
		"publish scope without read":         {granted, "acct-work", publishScopes[1:], mcpcontract.InsufficientScope},
		"read and publish scope":             {granted, "acct-work", []string{mcpcontract.TagManagerReadScope, mcpcontract.TagManagerPublishScope}, ""},
		"named caller and account":           {granted, "acct-work", publishScopes, ""},
		// Patterns that covered other Tag Manager operations before this one existed.
		"old publish pattern": {byPattern("tagmanager:publish"), "acct-work", publishScopes, mcpcontract.Forbidden},
		"old method pattern":  {byPattern("tagmanager:tagmanager.accounts.*"), "acct-work", publishScopes, mcpcontract.Forbidden},
	} {
		work := testIdentity("acct-work", "work@example.com", "workspace")
		personal := testIdentity("acct-personal", "me@example.com", "personal")
		work.Scopes, personal.Scopes = tc.scopes, tc.scopes

		authorizer, err := NewAuthorizer(tc.snapshot, NewMemoryAccounts(work, personal))
		if err != nil {
			t.Fatal(err)
		}

		_, err = authorizer.Authorize(t.Context(), mcpcontract.Principal{ID: "local"}, tc.account, publish, definition.Actions)

		var typed *mcpcontract.Error

		got := mcpcontract.ErrorCategory("")
		if errors.As(err, &typed) {
			got = typed.Category
		}

		if got != tc.want || (err == nil) != (tc.want == "") {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
