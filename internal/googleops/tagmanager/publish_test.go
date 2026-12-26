package tagmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	native "github.com/steipete/gogcli/internal/googleapi"
	"github.com/steipete/gogcli/internal/mcpcontract"
)

const versionsPath = "/tagmanager/v2/accounts/1/containers/2/versions"

// container answers like Tag Manager: a publish that arrives changes what is
// live, even when its answer is lost.
type container struct {
	live          string
	liveStatus    int
	publishStatus int
	publishBody   string
	rejects       bool
	publishes     []string
	audit         *slog.Logger
}

func versionJSON(id string) string {
	return `{"path":"accounts/1/containers/2/versions/` + id + `","containerVersionId":"` + id + `","name":"Version ` + id + `","fingerprint":"` + id + `0"}`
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
		status, body = http.StatusOK, versionJSON(c.live)
		if c.liveStatus != 0 {
			status, body = c.liveStatus, `{}`
		}
	case request.Method == http.MethodPost && request.URL.Path == versionsPath+"/8:publish":
		c.publishes = append(c.publishes, request.URL.Query().Get("fingerprint"))
		if !c.rejects {
			c.live = "8"
		}

		status, body = http.StatusOK, `{"containerVersion":`+versionJSON("8")+`}`
		if c.publishStatus != 0 {
			status = c.publishStatus
		}

		if c.publishBody != "" {
			body = c.publishBody
		}
	}

	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

func newContainer() *container { return &container{live: "7"} }

func publish(t *testing.T, c *container, raw string) (PublishData, error) {
	t.Helper()

	call, err := Operations(c)[0].Decode(json.RawMessage(raw))
	if err != nil {
		return PublishData{}, err //nolint:wrapcheck // Test helper returns the decoder error unchanged.
	}

	out, err := call.Run(mcpcontract.WithAudit(native.WithUpstreamBudget(t.Context(), 8), c.audit), mcpcontract.Identity{AccountID: "acct"})
	if err != nil {
		return PublishData{}, err //nolint:wrapcheck // Test helper returns the operation error unchanged.
	}

	return out.(mcpcontract.Result[PublishData]).Data, nil
}

const (
	livePath     = "accounts/1/containers/2/versions/7"
	targetPath   = "accounts/1/containers/2/versions/8"
	validPublish = `{"account_id":"acct","version_path":"` + targetPath + `","expected_fingerprint":"80","expected_live_version":"` + livePath + `"}`
)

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

	if data.Outcome != "published" || data.LiveVersion.Path != targetPath || data.CompilerError ||
		data.PreviousLiveVersion == nil || data.PreviousLiveVersion.Path != livePath || data.PreviousLiveVersion.Name != "Version 7" {
		t.Fatalf("data = %#v, previous = %#v", data, data.PreviousLiveVersion)
	}

	if len(c.publishes) != 1 || c.publishes[0] != "80" {
		t.Fatalf("publishes = %q", c.publishes)
	}
}

func TestRepeatAfterALostAnswerDoesNotRenameTheWayBack(t *testing.T) {
	t.Parallel()

	c := newContainer()
	c.publishStatus, c.publishBody = http.StatusBadGateway, `{}`

	_, err := publish(t, c, validPublish)
	requireCategory(t, err, mcpcontract.OutcomeUnknown)

	if !strings.Contains(err.Error(), livePath) {
		t.Fatalf("lost answer does not name the way back: %v", err)
	}

	data, err := publish(t, c, validPublish)
	if err != nil {
		t.Fatal(err)
	}

	if data.Outcome != "already_live" || data.LiveVersion.Path != targetPath || data.PreviousLiveVersion != nil || len(c.publishes) != 1 {
		t.Fatalf("repeat = %#v, publishes = %d", data, len(c.publishes))
	}
}

func TestPublishRefusesWhenTheReviewNoLongerHolds(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		live, request, message string
	}{
		"somebody else published":   {"9", validPublish, "another version is live: accounts/1/containers/2/versions/9"},
		"live version edited since": {"8", strings.Replace(validPublish, `"80"`, `"81"`, 1), "already live, but with another fingerprint"},
	} {
		c := newContainer()
		c.live = tc.live
		_, err := publish(t, c, tc.request)
		requireCategory(t, err, mcpcontract.PreconditionFailed)

		if len(c.publishes) != 0 || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("%s: publishes = %d, err = %v", name, len(c.publishes), err)
		}
	}
}

func TestPublishStopsWhenTheLiveVersionCannotBeRead(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
		c := newContainer()
		c.liveStatus = status

		if _, err := publish(t, c, validPublish); err == nil || !strings.Contains(err.Error(), "nothing was published") {
			t.Errorf("HTTP %d: err = %v", status, err)
		}

		if len(c.publishes) != 0 {
			t.Errorf("HTTP %d: published without a way back", status)
		}
	}
}

func TestCompilerErrorSaysWhatIsLive(t *testing.T) {
	t.Parallel()

	const compilerError = `{"compilerError":true}`

	c := newContainer()
	c.publishBody, c.rejects = compilerError, true
	_, err := publish(t, c, validPublish)
	requireCategory(t, err, mcpcontract.UpstreamFailure)

	if !strings.Contains(err.Error(), "still live: "+livePath) {
		t.Errorf("rejected version: err = %v", err)
	}

	c = newContainer()
	c.publishBody = compilerError

	data, err := publish(t, c, validPublish)
	if err != nil || !data.CompilerError || data.LiveVersion.Path != targetPath || data.PreviousLiveVersion == nil {
		t.Errorf("published with compiler error: data = %#v, err = %v", data, err)
	}
}

func TestRefusedPublishSaysNothingWasPublished(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusPreconditionFailed} {
		c := newContainer()
		c.publishStatus, c.publishBody, c.rejects = status, `{}`, true
		_, err := publish(t, c, validPublish)

		var typed *mcpcontract.Error
		if !errors.As(err, &typed) || typed.Category == mcpcontract.OutcomeUnknown || !strings.Contains(typed.Message, "nothing was published") || len(c.publishes) != 1 {
			t.Errorf("HTTP %d: err = %v, publishes = %d", status, err, len(c.publishes))
		}
	}
}

func TestPublishLeavesATraceBeforeAndAfter(t *testing.T) {
	t.Parallel()

	const requested, published = "tag manager publish requested", "tag manager version published"

	for name, tc := range map[string]struct {
		change func(*container)
		want   []string
	}{
		"published":   {func(*container) {}, []string{requested, published}},
		"lost answer": {func(c *container) { c.publishStatus, c.publishBody = http.StatusBadGateway, `{}` }, []string{requested}},
		"not tried":   {func(c *container) { c.live = "9" }, nil},
	} {
		c := newContainer()
		tc.change(c)

		var output bytes.Buffer

		c.audit = slog.New(slog.NewJSONHandler(&output, nil))
		_, _ = publish(t, c, validPublish)

		var messages []string

		for line := range strings.Lines(output.String()) {
			var entry map[string]string
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatal(err)
			}

			messages = append(messages, entry["msg"])

			if entry["version_path"] != targetPath || entry["previous_live_version"] != livePath || strings.Contains(line, "Version 7") {
				t.Errorf("%s: %s", name, line)
			}
		}

		if !slices.Equal(messages, tc.want) {
			t.Errorf("%s: messages = %q", name, messages)
		}
	}
}

func TestUnconfirmedPublishIsUnclear(t *testing.T) {
	t.Parallel()

	for _, body := range []string{`{}`, `{"containerVersion":` + versionJSON("9") + `}`} {
		c := newContainer()
		c.publishBody = body
		_, err := publish(t, c, validPublish)
		requireCategory(t, err, mcpcontract.OutcomeUnknown)

		if !strings.Contains(err.Error(), livePath) || len(c.publishes) != 1 {
			t.Errorf("%s: err = %v, publishes = %d", body, err, len(c.publishes))
		}
	}
}

func TestPublishNeedsExactPathsAndFingerprint(t *testing.T) {
	t.Parallel()

	for _, change := range [][2]string{
		{`"80"`, `""`},
		{livePath, ""},
		{livePath, "accounts/1/containers/3/versions/7"},
		{livePath, targetPath},
		{targetPath, ""},
		{targetPath, "accounts/1/containers/2"},
		{targetPath, "accounts/1/containers/2/workspaces/8"},
		{targetPath, targetPath + "/x"},
		{targetPath, targetPath + "?x=1"},
		{targetPath, "accounts/1/containers/../versions/8"},
	} {
		request := strings.Replace(validPublish, change[0], change[1], 1)
		c := newContainer()
		_, err := publish(t, c, request)
		requireCategory(t, err, mcpcontract.InvalidInput)

		if len(c.publishes) != 0 {
			t.Errorf("%s was published", request)
		}
	}
}
