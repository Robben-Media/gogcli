package tagmanager

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	native "github.com/steipete/gogcli/internal/googleapi"
	"github.com/steipete/gogcli/internal/mcpcontract"
)

const versionsPath = "/tagmanager/v2/accounts/1/containers/2/versions"

// container answers like Tag Manager for one container and records publishes.
type container struct {
	liveStatus    int
	live          string
	publishStatus int
	published     string
	publishes     []string
}

func (c *container) HTTPClient(_ context.Context, _ mcpcontract.Identity, opts mcpcontract.CallOptions) (*http.Client, error) {
	// The production provider refuses any other pairing.
	if def, ok := mcpcontract.Lookup(opts.Operation); !ok || def.Retry != opts.Retry {
		return nil, mcpcontract.Invalid("operation and retry class do not match the catalog") //nolint:wrapcheck // Same typed error as production.
	}

	return &http.Client{Transport: &native.NativeRetryTransport{Base: c, Class: opts.Retry}}, nil
}

func (c *container) RoundTrip(request *http.Request) (*http.Response, error) {
	status, body := http.StatusNotFound, `{"error":{"code":404}}`

	switch {
	case request.Method == http.MethodGet && request.URL.Path == versionsPath+":live":
		status, body = c.liveStatus, c.live
	case request.Method == http.MethodPost && request.URL.Path == versionsPath+"/8:publish":
		c.publishes = append(c.publishes, request.URL.Query().Get("fingerprint"))
		status, body = c.publishStatus, c.published
	}

	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

func newContainer() *container {
	return &container{
		liveStatus:    http.StatusOK,
		live:          `{"path":"accounts/1/containers/2/versions/7","containerVersionId":"7","name":"Before","fingerprint":"70"}`,
		publishStatus: http.StatusOK,
		published:     `{"containerVersion":{"path":"accounts/1/containers/2/versions/8","containerVersionId":"8","name":"After","fingerprint":"80"}}`,
	}
}

func publish(t *testing.T, c *container, raw string) (PublishData, error) {
	t.Helper()

	call, err := Operations(c)[0].Decode(json.RawMessage(raw))
	if err != nil {
		return PublishData{}, err //nolint:wrapcheck // Test helper returns the decoder error unchanged.
	}

	out, err := call.Run(native.WithUpstreamBudget(t.Context(), 8), mcpcontract.Identity{AccountID: "acct"})
	if err != nil {
		return PublishData{}, err //nolint:wrapcheck // Test helper returns the operation error unchanged.
	}

	return out.(mcpcontract.Result[PublishData]).Data, nil
}

const validPublish = `{"account_id":"acct","version_path":"accounts/1/containers/2/versions/8","expected_fingerprint":"80"}`

func requireCategory(t *testing.T, err error, want mcpcontract.ErrorCategory) {
	t.Helper()

	var typed *mcpcontract.Error
	if !errors.As(err, &typed) || typed.Category != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

func TestPublishNamesTheVersionItReplaced(t *testing.T) {
	t.Parallel()

	c := newContainer()

	data, err := publish(t, c, validPublish)
	if err != nil {
		t.Fatal(err)
	}

	if data.PreviousLiveVersion == nil || data.PreviousLiveVersion.Path != "accounts/1/containers/2/versions/7" || data.PreviousLiveVersion.Name != "Before" {
		t.Fatalf("previous = %#v", data.PreviousLiveVersion)
	}

	if data.PublishedVersion.VersionID != "8" || data.CompilerError || len(c.publishes) != 1 || c.publishes[0] != "80" {
		t.Fatalf("data = %#v, publishes = %q", data, c.publishes)
	}
}

func TestPublishStopsWhenTheLiveVersionCannotBeRead(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]*container{
		"denied":   {liveStatus: http.StatusForbidden, live: `{"error":{"code":403}}`},
		"unnamed":  {liveStatus: http.StatusOK, live: `{}`},
		"upstream": {liveStatus: http.StatusInternalServerError, live: `{}`},
	} {
		if _, err := publish(t, c, validPublish); err == nil {
			t.Errorf("%s: publish succeeded", name)
		}

		if len(c.publishes) != 0 {
			t.Errorf("%s: published without a way back", name)
		}
	}
}

func TestFirstPublishHasNoPreviousVersion(t *testing.T) {
	t.Parallel()

	c := newContainer()
	c.liveStatus, c.live = http.StatusNotFound, `{"error":{"code":404}}`

	data, err := publish(t, c, validPublish)
	if err != nil {
		t.Fatal(err)
	}

	if data.PreviousLiveVersion != nil || data.PublishedVersion.VersionID != "8" {
		t.Fatalf("data = %#v", data)
	}
}

func TestUnclearPublishStillNamesThePreviousVersionAndIsNotReplayed(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*container){
		"server error": func(c *container) { c.publishStatus, c.published = http.StatusBadGateway, `{}` },
		"no version":   func(c *container) { c.published = `{}` },
	} {
		c := newContainer()
		change(c)

		_, err := publish(t, c, validPublish)
		requireCategory(t, err, mcpcontract.OutcomeUnknown)

		if !strings.Contains(err.Error(), "accounts/1/containers/2/versions/7") || len(c.publishes) != 1 {
			t.Errorf("%s: err = %v, publishes = %d", name, err, len(c.publishes))
		}
	}
}

func TestPublishAcceptsOnlyOneExactVersion(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"", "accounts/1/containers/2", "accounts/1/containers/2/workspaces/8", "accounts/1/containers/2/versions/8/x", "accounts/1/containers/2/versions/8?x=1", "accounts/1/containers/../versions/8"} {
		c := newContainer()
		_, err := publish(t, c, `{"account_id":"acct","version_path":"`+path+`","expected_fingerprint":"80"}`)
		requireCategory(t, err, mcpcontract.InvalidInput)

		if len(c.publishes) != 0 {
			t.Errorf("%q was published", path)
		}
	}
}
