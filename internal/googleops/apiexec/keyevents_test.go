package apiexec

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/steipete/gogcli/internal/googlecatalog"
	"github.com/steipete/gogcli/internal/mcpcontract"
)

func TestKeyEventCreateAndUpdateNameWhatChanged(t *testing.T) {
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

const storedKeyEvent = `{"name":"properties/1/keyEvents/2","eventName":"form_sent","countingMethod":"ONCE_PER_SESSION","defaultValue":{"numericValue":5,"currencyCode":"USD"}}`

// keyEventStore answers the read and the delete of one key event.
type keyEventStore struct {
	getStatus, deleteStatus int
	getBody, deleteBody     string
	version                 string
	deletes                 int
	getQuery                string
}

func (s *keyEventStore) RoundTrip(request *http.Request) (*http.Response, error) {
	status, body := http.StatusNotFound, `{}`

	if request.URL.Path == "/v1"+s.release()+"/properties/1/keyEvents/2" {
		switch request.Method {
		case http.MethodGet:
			status, body, s.getQuery = s.getStatus, s.getBody, request.URL.RawQuery
		case http.MethodDelete:
			s.deletes++
			status = s.deleteStatus

			if s.deleteBody != "" {
				body = s.deleteBody
			}
		}
	}

	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

func (s *keyEventStore) release() string {
	if s.version == "" {
		return "beta"
	}

	return s.version
}

func (s *keyEventStore) HTTPClient(_ context.Context, _ mcpcontract.Identity, opts mcpcontract.CallOptions) (*http.Client, error) {
	// The production provider refuses any other pairing.
	if def, ok := mcpcontract.Lookup(opts.Operation); !ok || def.Retry != opts.Retry {
		return nil, invalid("operation and retry class do not match the catalog")
	}

	return &http.Client{Transport: s}, nil
}

func deleteKeyEvent(t *testing.T, store *keyEventStore) (string, error) {
	t.Helper()

	call, err := catalogOperation(t, store, "google_analytics_admin_"+store.release()+"_properties_keyevents_delete").Decode(json.RawMessage(`{"account_id":"acct","name":"properties/1/keyEvents/2","fields":"name"}`))
	if err != nil {
		t.Fatal(err)
	}

	out, err := call.Run(t.Context(), testIdentity())
	if err != nil {
		return "", err //nolint:wrapcheck // Test helper returns the operation error unchanged.
	}

	return string(out.(mcpcontract.Result[json.RawMessage]).Data), nil
}

func TestKeyEventDeleteReturnsWhatItRemoved(t *testing.T) {
	t.Parallel()

	for name, store := range map[string]*keyEventStore{
		"beta":              {},
		"alpha":             {version: "alpha"},
		"empty with spaces": {deleteBody: "{ \n}"},
	} {
		store.getStatus, store.getBody, store.deleteStatus = http.StatusOK, storedKeyEvent, http.StatusOK

		got, err := deleteKeyEvent(t, store)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if want := `{"deleted":true,"key_event":` + storedKeyEvent + `}`; got != want || store.deletes != 1 || store.getQuery != "" {
			t.Errorf("%s: data = %s, deletes = %d, read query = %q", name, got, store.deletes, store.getQuery)
		}
	}
}

func TestRefusedKeyEventDeleteIsAnError(t *testing.T) {
	t.Parallel()

	for status, want := range map[int]mcpcontract.ErrorCategory{
		http.StatusForbidden: mcpcontract.Forbidden,
		http.StatusNotFound:  mcpcontract.NotFound,
	} {
		store := &keyEventStore{getStatus: http.StatusOK, getBody: storedKeyEvent, deleteStatus: status}
		got, err := deleteKeyEvent(t, store)

		var typed *mcpcontract.Error
		if !errors.As(err, &typed) || typed.Category != want || got != "" || store.deletes != 1 {
			t.Errorf("HTTP %d: data = %q, err = %v, deletes = %d", status, got, err, store.deletes)
		}
	}
}

func TestKeyEventDeleteStopsWhenTheEventCannotBeRead(t *testing.T) {
	t.Parallel()

	for name, store := range map[string]*keyEventStore{
		"denied":   {getStatus: http.StatusForbidden, getBody: `{}`},
		"empty":    {getStatus: http.StatusOK, getBody: `{}`},
		"nameless": {getStatus: http.StatusOK, getBody: `{"name":"properties/1/keyEvents/2"}`},
		"another":  {getStatus: http.StatusOK, getBody: `{"name":"properties/1/keyEvents/3","eventName":"x"}`},
		"unparsed": {getStatus: http.StatusOK, getBody: `oops`},
	} {
		if _, err := deleteKeyEvent(t, store); err == nil || !strings.Contains(err.Error(), "nothing was deleted") {
			t.Errorf("%s: err = %v", name, err)
		}

		if store.deletes != 0 {
			t.Errorf("%s: deleted without a record", name)
		}
	}
}

// Google finds nothing when an earlier delete worked but its answer was lost.
func TestRepeatedKeyEventDeleteSaysItMayAlreadyBeGone(t *testing.T) {
	t.Parallel()

	store := &keyEventStore{getStatus: http.StatusNotFound, getBody: `{}`}
	_, err := deleteKeyEvent(t, store)

	var typed *mcpcontract.Error
	if !errors.As(err, &typed) || typed.Category != mcpcontract.NotFound || !strings.Contains(typed.Message, "may already have been deleted") || store.deletes != 0 {
		t.Fatalf("err = %v, deletes = %d", err, store.deletes)
	}
}

func TestUnclearKeyEventDeleteNamesTheEvent(t *testing.T) {
	t.Parallel()

	store := &keyEventStore{getStatus: http.StatusOK, getBody: storedKeyEvent, deleteStatus: http.StatusBadGateway}
	_, err := deleteKeyEvent(t, store)

	var typed *mcpcontract.Error
	if !errors.As(err, &typed) || typed.Category != mcpcontract.OutcomeUnknown || !strings.Contains(typed.Message, storedKeyEvent) || store.deletes != 1 {
		t.Fatalf("err = %v, deletes = %d", err, store.deletes)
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
