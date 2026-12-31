package calllog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/log"
)

const (
	secret   = "sk-planted-secret"
	codeLine = "func plantedCodeLine() int { return 42 }"
)

// planted is an invocation with a secret and a code line in every body field.
func planted(dir string) hookobs.Invocation {
	body := codeLine + "\nkey " + secret
	maxTokens := 4096
	return hookobs.Invocation{
		Seq:       7,
		RunID:     "2026-12-28_feat-x",
		AgentName: "security-reviewer",
		Stage:     "review",
		ReviewDir: dir,
		CodeContext: []hookobs.CodeRef{
			{Path: "", Body: body},
			{Path: "internal/disk-cache.go", Body: body},
		},
		Model:    "test/model-a",
		Provider: "openrouter",
		BaseURL:  "https://gateway.example/v1",
		Prompt:   "prompt " + body,
		Messages: []hookobs.Message{
			{Role: "user", Content: "old turn " + body},
			{Role: "assistant", ToolCalls: []hookobs.ToolCall{{ID: "c1", Name: "read_file", Arguments: `{"q":"` + body + `"}`}}},
			{Role: "tool", Content: "tool result " + body, ToolCallID: "c1"},
		},
		MessagesOffset:    1,
		PromptSHA256:      "abc123",
		PromptBytes:       321,
		Response:          "response " + body,
		ThinkingLevel:     "low",
		ResponseToolCalls: []hookobs.ToolCall{{ID: "c2", Name: "run_tests", Arguments: body}},
		FinishReason:      "length",
		Truncated:         true,
		PromptTokens:      11,
		CompletionTokens:  5,
		CostUSD:           0.25,
		MaxTokens:         &maxTokens,
		Attempts:          2,
		StartedAt:         time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC),
		Duration:          1500 * time.Millisecond,
		Err:               "request failed: token " + secret,
	}
}

func readFile(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	require.NoError(t, err)
	return string(b)
}

// readRecords decodes the log in dir, failing on any line that is not one whole
// record.
func readRecords(t *testing.T, dir string) []Record {
	t.Helper()
	raw := readFile(t, dir)
	require.True(t, strings.HasSuffix(raw, "\n"))
	var out []Record
	for _, line := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		assert.Less(t, len(line)+1, 1<<20, "a record must stay under 1 MiB")
		var r Record
		require.NoError(t, json.Unmarshal([]byte(line), &r))
		out = append(out, r)
	}
	return out
}

func write(t *testing.T, mode Mode, mi hookobs.Invocation) Record {
	t.Helper()
	var stderr bytes.Buffer
	New(mode, &stderr).OnModelInvocation(context.Background(), mi)
	require.Empty(t, stderr.String())
	recs := readRecords(t, mi.ReviewDir)
	require.Len(t, recs, 1)
	return recs[0]
}

// --- modes -----------------------------------------------------------------

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeMeta, "off": ModeOff, "meta": ModeMeta, "full": ModeFull} {
		got, err := ParseMode(in)
		require.NoError(t, err)
		assert.Equal(t, want, got, "%q", in)
	}
	for _, in := range []string{"FULL", "on", " meta"} {
		_, err := ParseMode(in)
		assert.ErrorContains(t, err, "off, meta or full", "%q", in)
	}
}

func TestWriter_WritesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		w         *Writer
		noDirName bool
	}{
		"mode off":         {w: New(ModeOff, io.Discard)},
		"unknown mode":     {w: New(Mode("verbose"), io.Discard)},
		"nil writer":       {},
		"empty review dir": {w: New(ModeFull, io.Discard), noDirName: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir) // an empty folder must not mean the working directory
			mi := planted(dir)
			if tc.noDirName {
				mi.ReviewDir = ""
			}
			tc.w.OnModelInvocation(context.Background(), mi)

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestWriter_MetaRecord(t *testing.T) {
	dir := t.TempDir()
	got := write(t, ModeMeta, planted(dir))

	maxTokens := 4096
	assert.Equal(t, Record{
		Seq:              7,
		RunID:            "2026-12-28_feat-x",
		Agent:            "security-reviewer",
		Stage:            "review",
		Model:            "test/model-a",
		Provider:         "openrouter",
		BaseURL:          "https://gateway.example/v1",
		StartedAt:        time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC),
		DurationMS:       1500,
		Attempts:         2,
		PromptTokens:     11,
		CompletionTokens: 5,
		CostUSD:          0.25,
		MaxTokens:        &maxTokens,
		ThinkingLevel:    "low",
		FinishReason:     "length",
		Truncated:        true,
		ToolCalls:        []ToolCallSize{{Name: "run_tests", ArgumentBytes: len(codeLine + "\nkey " + secret)}},
		Error:            "request failed: token [redacted]",
		PromptSHA256:     "abc123",
		PromptBytes:      321,
		ContextPaths:     []string{"internal/disk-cache.go"},
	}, got)

	raw := readFile(t, dir)
	assert.NotContains(t, raw, secret)
	assert.NotContains(t, raw, "plantedCodeLine")
	for _, key := range []string{`"prompt"`, `"messages"`, `"messages_offset"`, `"response"`, `"truncated_body"`} {
		assert.NotContains(t, raw, key)
	}
}

// TestWriter_MetaDropsProviderErrorText: a provider often quotes the rejected
// request in its error body, so that text is a body and only `full` keeps it.
func TestWriter_MetaDropsProviderErrorText(t *testing.T) {
	status := &llmclient.HTTPStatusError{Status: 400, Snippet: "invalid input: " + codeLine}
	err := fmt.Errorf("exhausted retries: %w", status)

	mi := planted(t.TempDir())
	mi.Err = err.Error()
	assert.Equal(t, "exhausted retries: provider returned HTTP 400: [provider message omitted]", write(t, ModeMeta, mi).Error)

	mi = planted(t.TempDir())
	mi.Err = err.Error()
	assert.Equal(t, err.Error(), write(t, ModeFull, mi).Error)

	mi = planted(t.TempDir())
	mi.Err = (&llmclient.HTTPStatusError{Status: 503}).Error()
	assert.Equal(t, "provider returned HTTP 503", write(t, ModeMeta, mi).Error)
}

func TestWriter_FullRecord(t *testing.T) {
	dir := t.TempDir()
	got := write(t, ModeFull, planted(dir))

	clean := codeLine + "\nkey [redacted]"
	assert.Equal(t, "prompt "+clean, got.Prompt)
	assert.Equal(t, "response "+clean, got.Response)
	assert.Equal(t, 1, got.MessagesOffset)
	assert.Equal(t, []Message{
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "read_file", Arguments: `{"q":"` + clean + `"}`}}},
		{Role: "tool", Content: "tool result " + clean, ToolCallID: "c1"},
	}, got.Messages, "only the turns after the offset are kept")
	assert.False(t, got.TruncatedBody)
	assert.NotContains(t, readFile(t, dir), secret)
}

// TestWriter_FullClampsMessagesOffset: hookobs bounds the offset it reports, but
// an Invocation built elsewhere may not, and logging must never break the call.
func TestWriter_FullClampsMessagesOffset(t *testing.T) {
	for name, tc := range map[string]struct{ offset, wantOffset, wantMessages int }{
		"below zero":   {-1, 0, 3},
		"at the end":   {3, 3, 0},
		"past the end": {4, 3, 0},
	} {
		t.Run(name, func(t *testing.T) {
			mi := planted(t.TempDir())
			mi.MessagesOffset = tc.offset
			var got Record
			require.NotPanics(t, func() { got = write(t, ModeFull, mi) })
			assert.Equal(t, tc.wantOffset, got.MessagesOffset)
			assert.Len(t, got.Messages, tc.wantMessages)
			assert.False(t, got.TruncatedBody)
		})
	}
}

// TestWriter_UsesTheRedactorOnTheContext: a configured key has no token shape,
// so only the redactor the command installed on its logger knows it.
func TestWriter_UsesTheRedactorOnTheContext(t *testing.T) {
	dir := t.TempDir()
	mi := planted(dir)
	mi.Prompt = "opaque-configured-key"
	mi.Provider, mi.BaseURL = "https://h.example/v1?key=opaque-configured-key", "https://h.example/v1?key=opaque-configured-key"
	logger := log.WithRedactor(slog.New(slog.NewTextHandler(io.Discard, nil)), log.NewRedactor("", "opaque-configured-key"))

	New(ModeFull, io.Discard).OnModelInvocation(log.NewContext(context.Background(), logger), mi)

	assert.NotContains(t, readFile(t, dir), "opaque-configured-key")
	assert.Equal(t, "https://h.example/v1?key=[redacted]", readRecords(t, dir)[0].Provider)
}

// --- caps ------------------------------------------------------------------

func TestWriter_FullCapsEachField(t *testing.T) {
	big := strings.Repeat("a", 300<<10)
	mi := planted(t.TempDir())
	mi.Prompt, mi.Response = big, "short"
	mi.Messages = []hookobs.Message{{Role: "user", Content: "first"}, {Role: "tool", Content: big}, {Role: "tool", Content: "last"}}
	mi.MessagesOffset = 0
	got := write(t, ModeFull, mi)

	assert.True(t, got.TruncatedBody)
	assert.Equal(t, big[:256<<10], got.Prompt)
	assert.Equal(t, "short", got.Response, "a field within its cap is untouched")
	require.Len(t, got.Messages, 2, "messages share one cap, spent in order")
	assert.Equal(t, "first", got.Messages[0].Content)
	assert.Len(t, got.Messages[1].Content, 256<<10-len("first"))
}

// TestWriter_CapAppliesAfterRedaction: cutting first could leave half a secret
// that no longer has a shape the redactor knows.
func TestWriter_CapAppliesAfterRedaction(t *testing.T) {
	mi := planted(t.TempDir())
	mi.Prompt = strings.Repeat("a", 256<<10-5) + " " + secret
	assert.NotContains(t, write(t, ModeFull, mi).Prompt, "sk-")
}

func TestWriter_CutKeepsWholeRunes(t *testing.T) {
	mi := planted(t.TempDir())
	mi.Prompt = "a" + strings.Repeat("é", 200<<10)
	got := write(t, ModeFull, mi)
	assert.True(t, got.TruncatedBody)
	assert.True(t, strings.HasSuffix(got.Prompt, "é"), "the cut must not split a rune")
}

// TestWriter_RecordStaysUnderCap uses text that JSON escapes to six bytes per
// byte, and lists long enough that no body cap alone brings the record down.
func TestWriter_RecordStaysUnderCap(t *testing.T) {
	escaped := strings.Repeat("\x01", 400<<10)
	many := make([]hookobs.Message, 60_000)
	for i := range many {
		many[i] = hookobs.Message{Role: "assistant"}
	}
	paths := make([]hookobs.CodeRef, 50_000)
	calls := make([]hookobs.ToolCall, 50_000)
	for i := range paths {
		paths[i] = hookobs.CodeRef{Path: fmt.Sprintf("internal/some/long/package/path/file_%d.go", i)}
		calls[i] = hookobs.ToolCall{Name: "read_file"}
	}

	t.Run("escaped bodies shrink", func(t *testing.T) {
		mi := planted(t.TempDir())
		mi.Prompt, mi.Response = escaped, escaped
		got := write(t, ModeFull, mi)
		assert.True(t, got.TruncatedBody)
		assert.NotEmpty(t, got.Prompt)
		assert.NotEmpty(t, got.Response)
	})
	t.Run("bodies that cannot shrink are omitted", func(t *testing.T) {
		mi := planted(t.TempDir())
		mi.Messages, mi.MessagesOffset = many, 0
		got := write(t, ModeFull, mi)
		assert.True(t, got.TruncatedBody)
		assert.Empty(t, got.Messages)
		assert.Equal(t, []string{"internal/disk-cache.go"}, got.ContextPaths)
	})
	t.Run("metadata", func(t *testing.T) {
		for _, mode := range []Mode{ModeMeta, ModeFull} {
			mi := planted(t.TempDir())
			mi.CodeContext, mi.ResponseToolCalls = paths, calls
			mi.Err, mi.Model, mi.FinishReason, mi.RunID = escaped, escaped, escaped, escaped
			got := write(t, mode, mi)
			assert.True(t, got.TruncatedBody)
			assert.NotEmpty(t, got.ContextPaths)
			assert.NotEmpty(t, got.Error)
			assert.Equal(t, int64(7), got.Seq)
		}
	})
}

// --- the file --------------------------------------------------------------

func TestWriter_RoutesEachRecordToItsReviewDir(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	w := New(ModeMeta, io.Discard)
	for i, dir := range []string{a, b, a} {
		mi := planted(dir)
		mi.Seq = int64(i + 1)
		w.OnModelInvocation(context.Background(), mi)
	}

	seqs := func(dir string) (out []int64) {
		for _, r := range readRecords(t, dir) {
			out = append(out, r.Seq)
		}
		return out
	}
	assert.Equal(t, []int64{1, 3}, seqs(a))
	assert.Equal(t, []int64{2}, seqs(b))
}

func TestWriter_FileIsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX modes")
	}
	dir := t.TempDir()
	write(t, ModeMeta, planted(dir))
	info, err := os.Stat(filepath.Join(dir, FileName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// TestWriter_StartsOnAFreshLineAfterATornRecord: a killed run can leave half a
// line, and a later resume or verify appends to the same file.
func TestWriter_StartsOnAFreshLineAfterATornRecord(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, FileName), []byte(`{"seq":1,"run`), 0o600))
	New(ModeMeta, io.Discard).OnModelInvocation(context.Background(), planted(dir))

	lines := strings.Split(readFile(t, dir), "\n")
	require.Len(t, lines, 3)
	assert.Equal(t, `{"seq":1,"run`, lines[0])
	assert.True(t, json.Valid([]byte(lines[1])))
}

// TestWriter_RefusesALinkedLog: review folders can sit in a checked-out repo,
// so a link planted there must not turn the log into a write elsewhere.
func TestWriter_RefusesALinkedLog(t *testing.T) {
	dir, target := t.TempDir(), filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(target, []byte("keep\n"), 0o600))
	if err := os.Symlink(target, filepath.Join(dir, FileName)); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	var stderr bytes.Buffer
	New(ModeMeta, &stderr).OnModelInvocation(context.Background(), planted(dir))

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "keep\n", string(got))
	assert.Contains(t, stderr.String(), "not a regular file")
}

// TestWriter_RecordsACancelledCall: a call cut off by the deadline is one the
// user most wants to see, so the append ignores the context's state.
func TestWriter_RecordsACancelledCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := t.TempDir()
	New(ModeMeta, io.Discard).OnModelInvocation(ctx, planted(dir))
	assert.Len(t, readRecords(t, dir), 1)
}

// --- through the observation seam ------------------------------------------

// server answers every chat call with status, and invocation calls it.
func server(t *testing.T, status int) llmclient.Invocation {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"a finding"},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":11,"completion_tokens":7}}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ATCR_CALLLOG_TEST_KEY", "not-a-real-key")
	return llmclient.Invocation{BaseURL: srv.URL, APIKeyEnv: "ATCR_CALLLOG_TEST_KEY", Model: "test/model-a", Prompt: "review this diff"}
}

func TestWriter_ParallelCallsWriteWholeLines(t *testing.T) {
	const n = 50
	inv := server(t, http.StatusOK)
	dir := t.TempDir()
	var stderr bytes.Buffer
	ctx := hookobs.NewContext(context.Background(), New(ModeFull, &stderr), &stderr)
	ctx = hookobs.WithCall(ctx, hookobs.Call{ReviewDir: dir})
	client := hookobs.Wrap(ctx, llmclient.New())

	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			_, err := client.CompleteWithMeta(ctx, inv)
			assert.NoError(t, err)
		})
	}
	wg.Wait()

	require.Empty(t, stderr.String())
	recs := readRecords(t, dir)
	require.Len(t, recs, n)
	seen := map[int64]bool{}
	for _, r := range recs {
		assert.False(t, seen[r.Seq], "seq %d written twice", r.Seq)
		seen[r.Seq] = true
		assert.Equal(t, "a finding", r.Response)
	}
}

// failingFile counts writes and refuses each one after taking part of it.
type failingFile struct{ writes *int }

func (f failingFile) Write(p []byte) (int, error) {
	*f.writes++
	return len(p) / 2, errors.New("no space left on device")
}
func (failingFile) Close() error { return nil }

// TestWriter_FailureWarnsOnceAndStops drives parallel calls into a full disk:
// one write attempt, one warning, and the same results as with no log at all.
func TestWriter_FailureWarnsOnceAndStops(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			inv := server(t, status)
			want, wantErr := llmclient.New().CompleteWithMeta(context.Background(), inv)

			var stderr bytes.Buffer
			writes := 0
			w := New(ModeMeta, &stderr)
			w.open = func(string) (io.WriteCloser, bool, error) { return failingFile{&writes}, false, nil }
			ctx := hookobs.NewContext(context.Background(), w, &stderr)
			ctx = hookobs.WithCall(ctx, hookobs.Call{ReviewDir: t.TempDir()})
			client := hookobs.Wrap(ctx, llmclient.New())

			var wg sync.WaitGroup
			for range 10 {
				wg.Go(func() {
					got, err := client.CompleteWithMeta(ctx, inv)
					assert.Equal(t, want.Content, got.Content)
					assert.Equal(t, want.Usage, got.Usage)
					assert.Equal(t, want.Truncated, got.Truncated)
					assert.Equal(t, wantErr, err)
				})
			}
			wg.Wait()

			assert.Equal(t, 1, writes)
			assert.Equal(t, 1, strings.Count(stderr.String(), "\n"))
			assert.Contains(t, stderr.String(), "call log off for this run: no space left on device")
		})
	}
}

// TestWriter_FailureStopsOnlyItsOwnRun: `atcr serve` shares one writer between
// reviews, and one vanished folder must not end the log of the others.
func TestWriter_FailureStopsOnlyItsOwnRun(t *testing.T) {
	gone, ok := filepath.Join(t.TempDir(), "gone"), t.TempDir()
	var stderr bytes.Buffer
	w := New(ModeMeta, &stderr)
	for _, dir := range []string{gone, ok, gone + "/", ok} {
		w.OnModelInvocation(context.Background(), planted(dir))
	}

	assert.Len(t, readRecords(t, ok), 2)
	assert.NoDirExists(t, gone, "the log never creates a review folder")
	assert.Equal(t, 1, strings.Count(stderr.String(), "call log off"))
}

func TestWriter_FailureWithNoStderr(t *testing.T) {
	assert.NotPanics(t, func() {
		New(ModeMeta, nil).OnModelInvocation(context.Background(), planted(filepath.Join(t.TempDir(), "gone")))
	})
}

// --- size notice ------------------------------------------------------------

// TestWriter_ReportSizes: a full run gets one line, however many calls it made,
// and it gives the size of the finished file. No other mode gets one, even in a
// folder that holds an earlier full log.
func TestWriter_ReportSizes(t *testing.T) {
	for _, tc := range []struct {
		writer, run Mode
		want        bool
	}{
		{ModeFull, ModeFull, true},
		{ModeMeta, ModeFull, true},
		{ModeMeta, ModeMeta, false},
		{ModeFull, ModeMeta, false},
		{ModeFull, ModeOff, false},
	} {
		t.Run(string(tc.writer)+" writer, "+string(tc.run)+" run", func(t *testing.T) {
			dir := t.TempDir()
			write(t, ModeFull, planted(dir))
			var stderr bytes.Buffer
			w := New(tc.writer, &stderr)
			ctx := WithMode(context.Background(), tc.run)

			var wg sync.WaitGroup
			for range 10 {
				wg.Go(func() { w.OnModelInvocation(ctx, planted(dir)) })
			}
			wg.Wait()
			assert.Empty(t, stderr.String(), "the size is not known until the run ends")
			w.ReportSizes()
			w.ReportSizes()

			if !tc.want {
				assert.Empty(t, stderr.String())
				return
			}
			assert.Equal(t, 1, strings.Count(stderr.String(), "\n"))
			assert.Contains(t, stderr.String(), filepath.Join(dir, FileName)+" is "+sizeText(int64(len(readFile(t, dir)))))
		})
	}
}

// TestWriter_ReportSizesNamesEachLog: a Writer can serve several reviews.
func TestWriter_ReportSizesNamesEachLog(t *testing.T) {
	root := t.TempDir()
	var stderr bytes.Buffer
	w := New(ModeFull, &stderr)
	for _, name := range []string{"b", "a", "b"} {
		dir := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		w.OnModelInvocation(context.Background(), planted(dir))
	}
	w.ReportSizes()

	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], filepath.Join(root, "a", FileName))
	assert.Contains(t, lines[1], filepath.Join(root, "b", FileName))
}

// TestWriter_ReportSizesWithNoLog: nothing is said about a log that was never
// written or is gone, and a Writer with nowhere to say it does not panic.
func TestWriter_ReportSizesWithNoLog(t *testing.T) {
	var stderr bytes.Buffer
	w := New(ModeFull, &stderr)
	w.OnModelInvocation(context.Background(), planted(filepath.Join(t.TempDir(), "never")))
	stderr.Reset() // the failure's own warning
	removed := t.TempDir()
	w.OnModelInvocation(context.Background(), planted(removed))
	require.NoError(t, os.Remove(filepath.Join(removed, FileName)))
	w.ReportSizes()
	assert.Empty(t, stderr.String())

	quiet := New(ModeFull, nil)
	quiet.OnModelInvocation(context.Background(), planted(t.TempDir()))
	assert.NotPanics(t, quiet.ReportSizes)
	assert.NotPanics(t, (*Writer)(nil).ReportSizes)
}

// TestWriter_ReportSizesNamesAStatFailure: a log whose size cannot be read may
// still be on disk, so it is named once, and the logs after it are still reported.
func TestWriter_ReportSizesNamesAStatFailure(t *testing.T) {
	root := t.TempDir()
	// No system accepts a NUL in a path, so the stat fails on all of them with
	// an error that is not "does not exist".
	bad, ok := filepath.Join(root, "a\x00"), filepath.Join(root, "b")
	require.NoError(t, os.Mkdir(ok, 0o700))
	_, statErr := os.Lstat(filepath.Join(bad, FileName))
	require.Error(t, statErr)

	var stderr bytes.Buffer
	w := New(ModeFull, &stderr)
	w.open = func(path string) (io.WriteCloser, bool, error) {
		if filepath.Dir(path) == bad {
			return discardFile{}, false, nil
		}
		return openLog(path)
	}
	w.OnModelInvocation(context.Background(), planted(bad))
	w.OnModelInvocation(context.Background(), planted(ok))
	require.Empty(t, stderr.String())
	w.ReportSizes()
	w.ReportSizes()

	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], filepath.Join(bad, FileName))
	assert.Contains(t, lines[0], "cannot read the size of a call log: "+statErr.Error())
	assert.Contains(t, lines[1], filepath.Join(ok, FileName)+" is ")
}

// discardFile accepts every write and keeps none.
type discardFile struct{}

func (discardFile) Write(p []byte) (int, error) { return len(p), nil }
func (discardFile) Close() error                { return nil }

func TestSizeText(t *testing.T) {
	for n, want := range map[int64]string{
		0:             "0 bytes",
		1023:          "1023 bytes",
		1024:          "1.0 KiB",
		1536:          "1.5 KiB",
		1 << 20:       "1.0 MiB",
		5<<30 + 1<<29: "5632.0 MiB",
	} {
		assert.Equal(t, want, sizeText(n))
	}
}
