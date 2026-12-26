package apiexec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/steipete/gogcli/internal/mcpcontract"
)

const keyEventDeleteID = "analyticsadmin.properties.keyEvents.delete"

type deletedKeyEvent struct {
	Deleted  bool            `json:"deleted"`
	KeyEvent json.RawMessage `json:"key_event"`
}

// deleteKeyEvent reads the key event first. Google answers a delete with an empty
// object, and without the event's settings nobody could create it again.
func (op *apiOperation) deleteKeyEvent(ctx context.Context, id mcpcontract.Identity, prepared preparedCall) (any, error) {
	event, err := op.readKeyEvent(ctx, id, prepared.path)
	if err != nil {
		failure := publicFailure(err)
		if failure.Category == mcpcontract.NotFound {
			return nil, &mcpcontract.Error{Category: failure.Category, Message: "key event not found; this call deleted nothing, but the event may already have been deleted"}
		}

		return nil, &mcpcontract.Error{Category: failure.Category, Message: "nothing was deleted: " + failure.Message, Retryable: failure.Retryable}
	}

	if _, err = op.execute(ctx, id, prepared); err != nil {
		failure := publicFailure(err)
		if failure.Category != mcpcontract.OutcomeUnknown {
			return nil, err
		}

		return nil, &mcpcontract.Error{Category: failure.Category, Message: failure.Message + "; key event before the delete: " + string(event)}
	}

	data, err := json.Marshal(deletedKeyEvent{Deleted: true, KeyEvent: event})
	if err != nil {
		return nil, writeUnknown()
	}

	return mcpcontract.NewResult(id, json.RawMessage(data)), nil
}

func (op *apiOperation) readKeyEvent(ctx context.Context, id mcpcontract.Identity, path map[string]string) (json.RawMessage, error) {
	def, ok := mcpcontract.Lookup(strings.TrimSuffix(op.def.Name, "_delete") + "_get")
	if !ok {
		return nil, invalid("key event read is not available")
	}

	reader := *op
	reader.def = def
	reader.method.HTTPMethod = http.MethodGet

	result, err := reader.execute(ctx, id, preparedCall{path: path, query: url.Values{}})
	if err != nil {
		return nil, err
	}

	var event struct {
		Name      string `json:"name"`
		EventName string `json:"eventName"` //nolint:tagliatelle // Google's field name.
	}
	if err := json.Unmarshal(result.Data, &event); err != nil || event.Name != path["name"] || event.EventName == "" {
		return nil, &mcpcontract.Error{Category: mcpcontract.UpstreamFailure, Message: "Google did not return the key event"}
	}

	var compact bytes.Buffer
	if err := json.Compact(&compact, result.Data); err != nil {
		return nil, &mcpcontract.Error{Category: mcpcontract.UpstreamFailure, Message: "Google did not return the key event"}
	}

	return compact.Bytes(), nil
}

func publicFailure(err error) *mcpcontract.Error {
	var failure *mcpcontract.Error
	if errors.As(publicError(err), &failure) {
		return failure
	}

	return &mcpcontract.Error{Category: mcpcontract.UpstreamFailure, Message: "Google request failed"}
}
