// Package tagmanager holds the Tag Manager publish that keeps a way back. All
// other Tag Manager methods run through the pinned API catalog.
package tagmanager

import (
	"context"
	"errors"
	"net/http"
	"regexp"

	gapi "google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	tagmanagerapi "google.golang.org/api/tagmanager/v2"

	native "github.com/steipete/gogcli/internal/googleapi"
	"github.com/steipete/gogcli/internal/mcpcontract"
)

const (
	publishOperation = "tagmanager_publish_version"
	liveOperation    = "google_tagmanager_accounts_containers_versions_live"
)

var versionPathPattern = regexp.MustCompile(`^(accounts/[0-9]+/containers/[0-9]+)/versions/[0-9]+$`)

type PublishInput struct {
	mcpcontract.Selection
	VersionPath         string `json:"version_path" jsonschema:"Exact version to publish: accounts/{account}/containers/{container}/versions/{version}"`
	ExpectedFingerprint string `json:"expected_fingerprint,omitempty" jsonschema:"Fingerprint of the reviewed version; Google refuses the publish if the version changed since"`
}

type Version struct {
	Path        string `json:"path"`
	VersionID   string `json:"version_id"`
	Name        string `json:"name,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

type PublishData struct {
	PreviousLiveVersion *Version `json:"previous_live_version" jsonschema:"Version that was live before; publish its path to go back. Null when nothing was live"`
	PublishedVersion    Version  `json:"published_version"`
	CompilerError       bool     `json:"compiler_error" jsonschema:"True when Tag Manager reported a compiler error; check which version is live"`
}

// Operations returns the Tag Manager publish. It is opt-in (extended catalog)
// and still requires --enable-writes plus an explicit grant.
func Operations(provider mcpcontract.ClientProvider) []mcpcontract.Operation {
	return []mcpcontract.Operation{
		mcpcontract.NewOperation(publishOperation, validatePublish, func(ctx context.Context, id mcpcontract.Identity, in PublishInput) (mcpcontract.Result[PublishData], error) {
			return publishVersion(ctx, provider, id, in)
		}),
	}
}

func publishVersion(ctx context.Context, provider mcpcontract.ClientProvider, id mcpcontract.Identity, in PublishInput) (mcpcontract.Result[PublishData], error) {
	previous, err := liveVersion(ctx, provider, id, versionPathPattern.FindStringSubmatch(in.VersionPath)[1])
	if err != nil {
		return mcpcontract.Result[PublishData]{}, err
	}

	api, err := service(ctx, provider, id, publishOperation, mcpcontract.NonReplayableWrite)
	if err != nil {
		return mcpcontract.Result[PublishData]{}, err
	}

	call := api.Accounts.Containers.Versions.Publish(in.VersionPath).
		Fields("compilerError,containerVersion(path,containerVersionId,name,fingerprint)").
		Context(ctx)
	if in.ExpectedFingerprint != "" {
		call = call.Fingerprint(in.ExpectedFingerprint)
	}

	response, err := call.Do()
	if err != nil {
		return mcpcontract.Result[PublishData]{}, withWayBack(native.NativeWritePublicError(err), previous)
	}

	published := toVersion(response.ContainerVersion)
	if published == nil {
		return mcpcontract.Result[PublishData]{}, withWayBack(&mcpcontract.Error{Category: mcpcontract.OutcomeUnknown, Message: "Google returned no published version"}, previous)
	}

	return mcpcontract.NewResult(id, PublishData{
		PreviousLiveVersion: previous,
		PublishedVersion:    *published,
		CompilerError:       response.CompilerError,
	}), nil
}

// liveVersion returns nil when the container has never been published. Any other
// failure stops the publish, because the way back would be unknown.
func liveVersion(ctx context.Context, provider mcpcontract.ClientProvider, id mcpcontract.Identity, containerPath string) (*Version, error) {
	api, err := service(ctx, provider, id, liveOperation, mcpcontract.SafeRead)
	if err != nil {
		return nil, err
	}

	live, err := api.Accounts.Containers.Versions.Live(containerPath).
		Fields("path,containerVersionId,name,fingerprint").
		Context(ctx).
		Do()

	var apiErr *gapi.Error
	if errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound {
		return nil, nil //nolint:nilnil // No live version is a valid answer, not a failure.
	}

	if err != nil {
		return nil, native.NativePublicError(err)
	}

	version := toVersion(live)
	if version == nil {
		return nil, &mcpcontract.Error{Category: mcpcontract.UpstreamFailure, Message: "Google did not name the live version; nothing was published"}
	}

	return version, nil
}

func toVersion(version *tagmanagerapi.ContainerVersion) *Version {
	if version == nil || version.Path == "" || version.ContainerVersionId == "" {
		return nil
	}

	return &Version{Path: version.Path, VersionID: version.ContainerVersionId, Name: version.Name, Fingerprint: version.Fingerprint}
}

func withWayBack(failure *mcpcontract.Error, previous *Version) error {
	if failure.Category != mcpcontract.OutcomeUnknown {
		return failure
	}

	message := failure.Message + "; nothing was live before"
	if previous != nil {
		message = failure.Message + "; live before: " + previous.Path
	}

	return &mcpcontract.Error{Category: failure.Category, Message: message, Retryable: false}
}

func service(ctx context.Context, provider mcpcontract.ClientProvider, id mcpcontract.Identity, operation string, retry mcpcontract.RetryClass) (*tagmanagerapi.Service, error) {
	client, err := provider.HTTPClient(ctx, id, mcpcontract.CallOptions{Operation: operation, Retry: retry})
	if err != nil {
		return nil, native.NativePublicError(err)
	}

	api, err := tagmanagerapi.NewService(ctx, option.WithHTTPClient(client))
	if err != nil {
		return nil, native.NativePublicError(err)
	}

	return api, nil
}

func validatePublish(in PublishInput) error {
	if !versionPathPattern.MatchString(in.VersionPath) {
		return mcpcontract.Invalid("version_path must be accounts/{account}/containers/{container}/versions/{version}") //nolint:wrapcheck // Typed public contract error.
	}

	return nil
}
