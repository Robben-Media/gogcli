// Package tagmanager holds the Tag Manager publish that keeps a way back. All
// other Tag Manager methods run through the pinned API catalog.
package tagmanager

import (
	"context"
	"log/slog"
	"regexp"
	"strings"

	"google.golang.org/api/option"
	tagmanagerapi "google.golang.org/api/tagmanager/v2"

	native "github.com/steipete/gogcli/internal/googleapi"
	"github.com/steipete/gogcli/internal/mcpcontract"
)

const (
	publishOperation = "tagmanager_publish_version"
	liveOperation    = "google_tagmanager_accounts_containers_versions_live"
)

var versionPathPattern = regexp.MustCompile(`^accounts/[0-9]+/containers/[0-9]+/versions/[0-9]+$`)

type PublishInput struct {
	mcpcontract.Selection
	VersionPath         string `json:"version_path" jsonschema:"Exact version to publish: accounts/{account}/containers/{container}/versions/{version}"`
	ExpectedFingerprint string `json:"expected_fingerprint" jsonschema:"Fingerprint of the reviewed version; the publish is refused if the version changed since"`
	ExpectedLiveVersion string `json:"expected_live_version" jsonschema:"Path of the version that is live now, read before the approval. Keep it: it is the way back. The publish is refused if another version is live"`
}

type Version struct {
	Path        string `json:"path"`
	VersionID   string `json:"version_id"`
	Name        string `json:"name,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

const (
	outcomePublished   = "published"
	outcomeAlreadyLive = "already_live"
)

type PublishData struct {
	Outcome             string   `json:"outcome" jsonschema:"published, or already_live when the requested version was live before this call and nothing was published"`
	LiveVersion         Version  `json:"live_version"`
	PreviousLiveVersion *Version `json:"previous_live_version,omitempty" jsonschema:"Version that was live when this call checked; publish it to go back. A publish by someone else after that check is not noticed"`
	CompilerError       bool     `json:"compiler_error,omitempty" jsonschema:"Tag Manager reported a compiler error although live_version is live"`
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
	previous, err := liveVersion(ctx, provider, id, in.VersionPath)
	if err != nil {
		return mcpcontract.Result[PublishData]{}, notPublished(err)
	}

	if previous.Path == in.VersionPath && previous.Fingerprint == in.ExpectedFingerprint {
		return mcpcontract.NewResult(id, PublishData{Outcome: outcomeAlreadyLive, LiveVersion: previous}), nil
	}

	if previous.Path == in.VersionPath {
		return mcpcontract.Result[PublishData]{}, &mcpcontract.Error{Category: mcpcontract.PreconditionFailed, Message: "nothing was published: this version is already live, but with another fingerprint than the reviewed one"}
	}

	if previous.Path != in.ExpectedLiveVersion {
		return mcpcontract.Result[PublishData]{}, &mcpcontract.Error{Category: mcpcontract.PreconditionFailed, Message: "nothing was published: another version is live: " + previous.Path}
	}

	api, err := service(ctx, provider, id, publishOperation, mcpcontract.NonReplayableWrite)
	if err != nil {
		return mcpcontract.Result[PublishData]{}, notPublished(err)
	}

	// Written before the publish, so a lost answer leaves a trace with the way back.
	record := slog.Group("", "version_path", in.VersionPath, "previous_live_version", previous.Path)
	mcpcontract.Audit(ctx, "tag manager publish requested", record)

	response, err := api.Accounts.Containers.Versions.Publish(in.VersionPath).
		Fingerprint(in.ExpectedFingerprint).
		Fields("compilerError,containerVersion(path,containerVersionId,name,fingerprint)").
		Context(ctx).
		Do()
	if err != nil {
		return mcpcontract.Result[PublishData]{}, withWayBack(native.NativeWritePublicError(err), previous)
	}

	if response.CompilerError {
		return afterCompilerError(ctx, provider, id, in, previous)
	}

	published, ok := toVersion(response.ContainerVersion)
	if !ok || published.Path != in.VersionPath {
		return mcpcontract.Result[PublishData]{}, withWayBack(&mcpcontract.Error{Category: mcpcontract.OutcomeUnknown, Message: "Google did not confirm the published version"}, previous)
	}

	mcpcontract.Audit(ctx, "tag manager version published", record)

	return mcpcontract.NewResult(id, PublishData{Outcome: outcomePublished, LiveVersion: published, PreviousLiveVersion: &previous}), nil
}

// afterCompilerError reads what is live, because Tag Manager's answer does not say.
func afterCompilerError(ctx context.Context, provider mcpcontract.ClientProvider, id mcpcontract.Identity, in PublishInput, previous Version) (mcpcontract.Result[PublishData], error) {
	live, err := liveVersion(ctx, provider, id, in.VersionPath)
	if err != nil {
		return mcpcontract.Result[PublishData]{}, withWayBack(&mcpcontract.Error{Category: mcpcontract.OutcomeUnknown, Message: "Tag Manager reported a compiler error and the live version could not be read"}, previous)
	}

	if live.Path != in.VersionPath {
		return mcpcontract.Result[PublishData]{}, &mcpcontract.Error{Category: mcpcontract.UpstreamFailure, Message: "Tag Manager reported a compiler error and did not publish the version; still live: " + live.Path}
	}

	mcpcontract.Audit(ctx, "tag manager version published", slog.String("version_path", in.VersionPath), slog.String("previous_live_version", previous.Path))

	return mcpcontract.NewResult(id, PublishData{Outcome: outcomePublished, LiveVersion: live, PreviousLiveVersion: &previous, CompilerError: true}), nil
}

// liveVersion fails when nothing is live. Google does not document whether a 404
// means that or missing access, so a first publish has to be made in Tag Manager.
func liveVersion(ctx context.Context, provider mcpcontract.ClientProvider, id mcpcontract.Identity, versionPath string) (Version, error) {
	api, err := service(ctx, provider, id, liveOperation, mcpcontract.SafeRead)
	if err != nil {
		return Version{}, err
	}

	live, err := api.Accounts.Containers.Versions.Live(containerPath(versionPath)).
		Fields("path,containerVersionId,name,fingerprint").
		Context(ctx).
		Do()
	if err != nil {
		return Version{}, native.NativePublicError(err)
	}

	version, ok := toVersion(live)
	if !ok {
		return Version{}, &mcpcontract.Error{Category: mcpcontract.UpstreamFailure, Message: "Google did not name the live version"}
	}

	return version, nil
}

func toVersion(version *tagmanagerapi.ContainerVersion) (Version, bool) {
	if version == nil || version.Path == "" || version.ContainerVersionId == "" {
		return Version{}, false
	}

	return Version{Path: version.Path, VersionID: version.ContainerVersionId, Name: version.Name, Fingerprint: version.Fingerprint}, true
}

func notPublished(err error) error {
	failure := native.NativePublicError(err)

	return &mcpcontract.Error{Category: failure.Category, Message: "nothing was published: " + failure.Message, Retryable: failure.Retryable}
}

func withWayBack(failure *mcpcontract.Error, previous Version) error {
	if failure.Category != mcpcontract.OutcomeUnknown {
		return notPublished(failure)
	}

	return &mcpcontract.Error{Category: failure.Category, Message: failure.Message + "; live before: " + previous.Path, Retryable: false}
}

// containerPath expects a path that versionPathPattern accepted.
func containerPath(versionPath string) string {
	container, _, _ := strings.Cut(versionPath, "/versions/")

	return container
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
	for _, path := range []string{in.VersionPath, in.ExpectedLiveVersion} {
		if !versionPathPattern.MatchString(path) {
			return mcpcontract.Invalid("version_path and expected_live_version must be accounts/{account}/containers/{container}/versions/{version}") //nolint:wrapcheck // Typed public contract error.
		}
	}

	if containerPath(in.VersionPath) != containerPath(in.ExpectedLiveVersion) {
		return mcpcontract.Invalid("both versions must belong to the same container") //nolint:wrapcheck // Typed public contract error.
	}

	if in.VersionPath == in.ExpectedLiveVersion {
		return mcpcontract.Invalid("version_path and expected_live_version are the same version, so there is nothing to publish") //nolint:wrapcheck // Typed public contract error.
	}

	if in.ExpectedFingerprint == "" {
		return mcpcontract.Invalid("expected_fingerprint is required") //nolint:wrapcheck // Typed public contract error.
	}

	return nil
}
