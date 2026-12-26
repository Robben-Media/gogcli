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

	const other = "other-caller"

	changes := []string{"create", "patch", "delete"}
	for _, change := range changes {
		operation := "google_analytics_admin_beta_properties_keyevents_" + change
		action := "analytics_admin_beta:analyticsadmin.properties.keyevents." + change
		granted := testSnapshot(operation, listEvent)
		granted.Grants[0].AccountIDs = []string{"acct-work"}

		siblings := testSnapshot(operation)
		siblings.Grants[0].Operations = nil

		for _, sibling := range changes {
			name := "google_analytics_admin_beta_properties_keyevents_" + sibling
			siblings.AllowOperations = append(siblings.AllowOperations, name)

			if sibling != change {
				siblings.Grants[0].Operations = append(siblings.Grants[0].Operations, name)
			}
		}

		withOther := granted
		withOther.Grants = append([]mcpcontract.Grant{}, granted.Grants...)
		withOther.Grants = append(withOther.Grants, mcpcontract.Grant{
			PrincipalID: other, AccountIDs: []string{"acct-other"}, ClientNames: []string{"workspace"}, Operations: []string{listEvent},
		})

		for name, tc := range map[string]struct {
			snapshot Snapshot
			account  string
			scopes   []string
			want     mcpcontract.ErrorCategory
			caller   string
		}{
			"read right does not include it":  {testSnapshot(listEvent), "acct-work", []string{readOnly, edit}, mcpcontract.Forbidden, "local"},
			"account without the grant":       {granted, "acct-personal", []string{readOnly, edit}, mcpcontract.Forbidden, "local"},
			"sign-in without edit scope":      {granted, "acct-work", []string{readOnly}, mcpcontract.InsufficientScope, "local"},
			"other changes do not include it": {siblings, "acct-work", []string{readOnly, edit}, mcpcontract.Forbidden, "local"},
			"caller without the right":        {withOther, "acct-other", []string{readOnly, edit}, mcpcontract.Forbidden, other},
			"named caller and account":        {granted, "acct-work", []string{readOnly, edit}, "", "local"},
		} {
			work := testIdentity("acct-work", "work@example.com", "workspace")
			personal := testIdentity("acct-personal", "me@example.com", "personal")
			second := testIdentity("acct-other", "other@example.com", "workspace")
			second.PrincipalID = other
			work.Scopes, personal.Scopes, second.Scopes = tc.scopes, tc.scopes, tc.scopes

			authorizer, err := NewAuthorizer(tc.snapshot, NewMemoryAccounts(work, personal, second))
			if err != nil {
				t.Fatal(err)
			}

			_, err = authorizer.Authorize(t.Context(), mcpcontract.Principal{ID: tc.caller}, tc.account, operation, []string{action})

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
