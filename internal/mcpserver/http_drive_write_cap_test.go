package mcpserver_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/steipete/gogcli/internal/access"
	"github.com/steipete/gogcli/internal/googleops/media"
	"github.com/steipete/gogcli/internal/mcpcontract"
	"github.com/steipete/gogcli/internal/mcpserver"
)

type driveWriteFixtureProvider struct{ calls atomic.Int64 }

func (p *driveWriteFixtureProvider) HTTPClient(_ context.Context, _ mcpcontract.Identity, _ mcpcontract.CallOptions) (*http.Client, error) {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		p.calls.Add(1)
		_, _ = io.Copy(io.Discard, req.Body)

		body := `{"id":"created-1","name":"big.bin","mimeType":"application/octet-stream","size":"1"}`

		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}, nil
}

// fleet#1106: with the default 8 MiB body cap, a full tools/call carrying the
// base64 of a 5 MiB file reaches Drive, and one byte more is a budget_exhausted
// tool error, never HTTP 413. Bodies over 8 MiB still get 413 at the transport.
func TestHTTPDriveCreateWriteCapAgreesWithBodyCap(t *testing.T) {
	t.Parallel()

	const writeCap = 5 << 20

	token := strings.Repeat("w", 32)
	accounts := access.NewMemoryAccounts(mcpcontract.Identity{
		AccountID: "work", Subject: "subject-work", Email: "work@example.test", Label: "Work", PrincipalID: "jeremy",
		ClientName: "native-mcp", AuthMode: "oauth", Scopes: []string{"https://www.googleapis.com/auth/drive"}, Generation: 1,
	})
	provider := &driveWriteFixtureProvider{}

	gateway, err := mcpserver.NewHTTPGateway(mcpserver.HTTPHandlerConfig{
		HTTP: mcpserver.HTTPConfig{Host: httpTestHost, Callers: []mcpserver.HTTPCaller{{
			ID: "writer", TokenSHA256: sha256.Sum256([]byte(token)), PrincipalID: "jeremy",
			AllowOperations: []string{"drive_create_file"},
			Grants: []mcpcontract.Grant{{
				PrincipalID: "jeremy", AccountIDs: []string{"work"}, ClientNames: []string{"native-mcp"}, Operations: []string{"drive:upload"},
			}},
		}}},
		Accounts:     accounts,
		Operations:   media.Operations(provider),
		EnableWrites: true,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	fixture := &httpFixture{handler: gateway, host: httpTestHost}

	for _, tc := range []struct {
		name      string
		size      int
		wantError mcpcontract.ErrorCategory
		wantCalls int64
	}{
		{name: "at cap", size: writeCap, wantCalls: 1},
		{name: "over cap", size: writeCap + 1, wantError: mcpcontract.BudgetExhausted},
	} {
		before := provider.calls.Load()

		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 9, "method": "tools/call",
			"params": map[string]any{"name": "drive_create_file", "arguments": map[string]any{
				"account_id": "work", "name": "big.bin", "mime_type": "application/octet-stream", "encoding": "base64",
				"data": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", tc.size))),
			}},
		})
		if err != nil {
			t.Fatal(err)
		}

		resp := doRaw(t, gateway, fixture.raw(t, http.MethodPost, "/mcp", token, httpTestHost, "", nil, body))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d-byte body got HTTP %d %.200q", tc.name, len(body), resp.StatusCode, resp.Body)
		}

		var envelope struct {
			ID     int             `json:"id"`
			Error  json.RawMessage `json:"error"`
			Result struct {
				IsError           bool              `json:"isError"`
				StructuredContent mcpcontract.Error `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(resp.Body), &envelope); err != nil || envelope.ID != 9 || envelope.Error != nil {
			t.Fatalf("%s: envelope %v %.300q", tc.name, err, resp.Body)
		}

		if envelope.Result.IsError != (tc.wantError != "") || envelope.Result.StructuredContent.Category != tc.wantError {
			t.Fatalf("%s: tool result %.300q", tc.name, resp.Body)
		}

		if calls := provider.calls.Load() - before; calls != tc.wantCalls {
			t.Fatalf("%s: provider calls %d, want %d", tc.name, calls, tc.wantCalls)
		}
	}
}
