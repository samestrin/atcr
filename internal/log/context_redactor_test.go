package log

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestContextRedactor_UsesEveryRedactorOnTheLogger: a command stacks its own
// redactor (configured secrets, review root) on the process's base one, and
// binds correlation attributes on top. All of them must still apply.
func TestContextRedactor_UsesEveryRedactorOnTheLogger(t *testing.T) {
	base := WithRedactor(slog.New(slog.NewTextHandler(io.Discard, nil)), NewRedactor("", "base-secret"))
	logger := WithAgent(WithReviewID(WithRedactor(base, NewRedactor("/work/repo", "opaque-key")), "r1"), "a1")

	redact := ContextRedactor(NewContext(context.Background(), logger))

	assert.Equal(t, "[redacted] [redacted] [redacted] a/b.go",
		redact("opaque-key base-secret sk-abc123 /work/repo/a/b.go"))
	assert.Equal(t, "plain text", redact("plain text"))
}

// TestContextRedactor_FallsBackToTokenShapes: with no redactor to use, the
// always-on token scrub still runs, so a caller never gets a pass-through.
func TestContextRedactor_FallsBackToTokenShapes(t *testing.T) {
	plain := slog.New(slog.NewTextHandler(io.Discard, nil))
	for name, ctx := range map[string]context.Context{
		"nil context":       nil,
		"no logger":         context.Background(),
		"logger without it": NewContext(context.Background(), plain),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, "key [redacted] /work/repo/a.go", ContextRedactor(ctx)("key sk-abc123 /work/repo/a.go"))
		})
	}
}
