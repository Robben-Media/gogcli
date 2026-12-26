package apiexec

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/steipete/gogcli/internal/googlecatalog"
	"github.com/steipete/gogcli/internal/mcpcontract"
)

func TestKeyEventWritesNameWhatChanged(t *testing.T) {
	t.Parallel()

	const keyEvent = "properties/1/keyEvents/2"

	for tool, tc := range map[string]struct{ args, response, path string }{
		"google_analytics_admin_beta_properties_keyevents_create": {
			`"parent":"properties/1","body":{"eventName":"form_sent","countingMethod":"ONCE_PER_EVENT"}`,
			`{"name":"properties/1/keyEvents/2","eventName":"form_sent"}`, "/v1beta/properties/1/keyEvents",
		},
		"google_analytics_admin_beta_properties_keyevents_patch": {
			`"name":"properties/1/keyEvents/2","updateMask":"counting_method","body":{"countingMethod":"ONCE_PER_SESSION"}`,
			`{"name":"properties/1/keyEvents/2","countingMethod":"ONCE_PER_SESSION"}`, "/v1beta/" + keyEvent,
		},
		"google_analytics_admin_beta_properties_keyevents_delete": {
			`"name":"properties/1/keyEvents/2"`, `{}`, "/v1beta/" + keyEvent,
		},
	} {
		transport := &rewriteTransport{response: &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.response))}}

		call, err := catalogOperation(t, &recordingProvider{client: &http.Client{Transport: transport}}, tool).Decode(json.RawMessage(`{"account_id":"acct",` + tc.args + `}`))
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}

		out, err := call.Run(t.Context(), testIdentity())
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}

		var changed struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(out.(mcpcontract.Result[json.RawMessage]).Data, &changed); err != nil || changed.Name != keyEvent {
			t.Errorf("%s: name = %q, err = %v", tool, changed.Name, err)
		}

		if len(transport.saw) != 1 || transport.saw[0].URL.Path != tc.path {
			t.Errorf("%s: requests = %v", tool, transport.saw)
		}
	}
}

// The delete path is properties/{id}/keyEvents/{id}. A shorter name would
// address the property itself.
func TestKeyEventDeleteCannotAddressTheProperty(t *testing.T) {
	t.Parallel()

	operation := catalogOperation(t, nil, "google_analytics_admin_beta_properties_keyevents_delete")
	if _, err := operation.Decode(json.RawMessage(`{"account_id":"acct","name":"properties/1"}`)); err == nil {
		t.Fatal("accepted a property as a key event")
	}
}

func catalogOperation(t *testing.T, provider mcpcontract.ClientProvider, tool string) mcpcontract.Operation {
	t.Helper()

	for _, method := range googlecatalog.MustLoad().Methods {
		if method.ToolName == tool {
			return FromMethods(provider, []googlecatalog.Method{method})[0]
		}
	}

	t.Fatalf("%s is not in the catalog", tool)

	return mcpcontract.Operation{}
}
