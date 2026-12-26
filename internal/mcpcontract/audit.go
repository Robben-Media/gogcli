package mcpcontract

import (
	"context"
	"log/slog"
)

type auditKey struct{}

// WithAudit gives an operation a logger that already names the call: its caller,
// operation and trace ID.
func WithAudit(ctx context.Context, logger *slog.Logger) context.Context {
	return context.WithValue(ctx, auditKey{}, logger)
}

// Audit writes one line about the running call. Pass IDs and digests only, never
// addresses or message content.
func Audit(ctx context.Context, message string, attrs ...slog.Attr) {
	if logger, ok := ctx.Value(auditKey{}).(*slog.Logger); ok && logger != nil {
		logger.LogAttrs(ctx, slog.LevelInfo, message, attrs...)
	}
}
