package access

import (
	"errors"
	"testing"

	"github.com/steipete/gogcli/internal/mcpcontract"
)

func TestKeyEventChangesNeedTheirOwnRightAndScope(t *testing.T) {
	t.Parallel()

	const (
		readOnly  = "https://www.googleapis.com/auth/analytics.readonly"
		edit      = "https://www.googleapis.com/auth/analytics.edit"
		listEvent = "google_analytics_admin_beta_properties_keyevents_list"
	)

	for _, change := range []string{"create", "patch", "delete"} {
		operation := "google_analytics_admin_beta_properties_keyevents_" + change
		action := "analytics_admin_beta:analyticsadmin.properties.keyevents." + change
		granted := testSnapshot(operation, listEvent)
		granted.Grants[0].AccountIDs = []string{"acct-work"}

		for name, tc := range map[string]struct {
			snapshot Snapshot
			account  string
			scopes   []string
			want     mcpcontract.ErrorCategory
		}{
			"read right does not include it": {testSnapshot(listEvent), "acct-work", []string{readOnly, edit}, mcpcontract.Forbidden},
			"account without the grant":      {granted, "acct-personal", []string{readOnly, edit}, mcpcontract.Forbidden},
			"sign-in without edit scope":     {granted, "acct-work", []string{readOnly}, mcpcontract.InsufficientScope},
			"named caller and account":       {granted, "acct-work", []string{readOnly, edit}, ""},
		} {
			work := testIdentity("acct-work", "work@example.com", "workspace")
			personal := testIdentity("acct-personal", "me@example.com", "personal")
			work.Scopes, personal.Scopes = tc.scopes, tc.scopes

			authorizer, err := NewAuthorizer(tc.snapshot, NewMemoryAccounts(work, personal))
			if err != nil {
				t.Fatal(err)
			}

			_, err = authorizer.Authorize(t.Context(), mcpcontract.Principal{ID: "local"}, tc.account, operation, []string{action})

			var typed *mcpcontract.Error

			got := mcpcontract.ErrorCategory("")
			if errors.As(err, &typed) {
				got = typed.Category
			}

			if got != tc.want || (err == nil) != (tc.want == "") {
				t.Errorf("%s, %s: err = %v, want %q", change, name, err, tc.want)
			}
		}
	}
}
