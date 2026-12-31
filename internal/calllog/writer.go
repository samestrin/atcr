// Package calllog writes one JSON line per model call to calls.jsonl in the
// review's own folder, so a finished run can be inspected call by call.
//
// The log stays on this machine: the package has no network code, and
// imports_test.go holds it to that.
package calllog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/log"
)

// FileName is the log's name inside a review folder.
const FileName = "calls.jsonl"

// Mode selects what a record holds.
type Mode string

const (
	// ModeOff writes no file.
	ModeOff Mode = "off"
	// ModeMeta writes sizes, counts, names and a prompt digest, but no prompt,
	// message, response or code text.
	ModeMeta Mode = "meta"
	// ModeFull adds the prompt, the new messages and the response, redacted and
	// capped.
	ModeFull Mode = "full"
)

// ParseMode reads a configured mode. An empty value is the default, ModeMeta.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case "":
		return ModeMeta, nil
	case ModeOff, ModeMeta, ModeFull:
		return m, nil
	}
	return "", fmt.Errorf("invalid call log mode %q (want off, meta or full)", s)
}

type modeKey struct{}

// WithMode sets the mode for every call made under ctx, over the Writer's own.
// It is how one run picks its mode: the Writer is made once per process, before
// any flag or config is read.
func WithMode(ctx context.Context, mode Mode) context.Context {
	return context.WithValue(ctx, modeKey{}, mode)
}

const (
	// maxRecordBytes bounds one encoded line, newline included.
	maxRecordBytes = 1 << 20
	// maxFieldBytes bounds each of prompt, messages (all of them together) and
	// response, counted before JSON escaping.
	maxFieldBytes = 256 << 10
	// minFieldBytes is where shrinking the bodies stops and they are left out.
	minFieldBytes = 1 << 10
	// maxMetaBytes bounds each metadata string. It is small enough that all of
	// them fit in a record even when every byte is escaped to six.
	maxMetaBytes = 8 << 10
)

// Record is one line of the log.
//
// Lines are in the order calls finished writing, which can differ from Seq
// order. Seq is unique within one process only: a later resume, verify or
// debate of the same review appends to the same file and counts from 1 again.
type Record struct {
	Seq              int64          `json:"seq"`
	RunID            string         `json:"run_id"`
	Agent            string         `json:"agent"`
	Stage            string         `json:"stage"`
	Model            string         `json:"model"`
	Provider         string         `json:"provider"`
	BaseURL          string         `json:"base_url"`
	StartedAt        time.Time      `json:"started_at"`
	DurationMS       int64          `json:"duration_ms"`
	Attempts         int            `json:"attempts"`
	PromptTokens     int            `json:"prompt_tokens"`
	CompletionTokens int            `json:"completion_tokens"`
	CostUSD          float64        `json:"cost_usd"`
	MaxTokens        *int           `json:"max_tokens,omitempty"`
	ThinkingLevel    string         `json:"thinking_level,omitempty"`
	FinishReason     string         `json:"finish_reason"`
	Truncated        bool           `json:"truncated"`
	ToolCalls        []ToolCallSize `json:"tool_calls,omitempty"`
	Error            string         `json:"error,omitempty"`
	PromptSHA256     string         `json:"prompt_sha256"`
	PromptBytes      int            `json:"prompt_bytes"`
	ContextPaths     []string       `json:"context_paths,omitempty"`

	// The rest is written in ModeFull only. Messages holds the turns from
	// MessagesOffset on; an earlier record of the same tool loop has the others.
	// The parts of a visual call are not carried here, only counted in
	// PromptBytes.
	Prompt         string    `json:"prompt,omitempty"`
	Messages       []Message `json:"messages,omitempty"`
	MessagesOffset int       `json:"messages_offset,omitempty"`
	Response       string    `json:"response,omitempty"`

	// TruncatedBody is set when anything in the record was cut or left out to
	// keep it within its caps. In ModeMeta that can only be metadata.
	TruncatedBody bool `json:"truncated_body,omitempty"`
}

// ToolCallSize is a tool call the model asked for, without its arguments.
type ToolCallSize struct {
	Name          string `json:"name"`
	ArgumentBytes int    `json:"argument_bytes"`
}

// Message is one chat message of a ModeFull record.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

// ToolCall is a tool call inside a Message.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Writer appends a record for every model call that has a review folder. It is
// safe for concurrent use, and one Writer serves any number of reviews.
//
// Logging never affects the call: an append is tried once, and a failure is
// reported on stderr once and ends the log for that review folder.
type Writer struct {
	mode   Mode
	stderr io.Writer
	// open is openLog, replaced in tests that count writes.
	open func(path string) (f io.WriteCloser, torn bool, err error)

	mu sync.Mutex
	// off holds the review folders whose log has failed. It is per folder, not
	// one flag, because `atcr serve` shares a Writer between reviews.
	off map[string]bool
	// full holds the review folders that got a ModeFull record, for ReportSizes.
	full map[string]bool
}

var _ hookobs.Observer = (*Writer)(nil)

// New returns a Writer for a mode from ParseMode; any other mode writes nothing.
// WithMode overrides it for one run.
func New(mode Mode, stderr io.Writer) *Writer {
	return &Writer{mode: mode, stderr: stderr, open: openLog, off: map[string]bool{}, full: map[string]bool{}}
}

// OnModelInvocation implements hookobs.Observer. It ignores ctx's cancellation:
// a call that ran into its deadline is still recorded.
func (w *Writer) OnModelInvocation(ctx context.Context, mi hookobs.Invocation) {
	if w == nil || mi.ReviewDir == "" {
		return
	}
	mode, ok := ctx.Value(modeKey{}).(Mode)
	if !ok {
		mode = w.mode
	}
	if mode != ModeMeta && mode != ModeFull {
		return
	}
	redact := log.ContextRedactor(ctx)
	rec := metaRecord(mi, redact)
	var line []byte
	var err error
	if mode == ModeFull {
		line, err = encodeFull(rec, mi, redact)
	} else {
		rec.Error = dropProviderText(rec.Error)
		line, err = encodeMeta(rec)
	}

	dir := filepath.Clean(mi.ReviewDir)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.off[dir] {
		return
	}
	if err == nil {
		err = w.append(filepath.Join(dir, FileName), line)
	}
	if err != nil {
		w.off[dir] = true
		if w.stderr != nil {
			_, _ = fmt.Fprintf(w.stderr, "atcr: call log off for this run: %s\n", redact(err.Error()))
		}
		return
	}
	if mode == ModeFull {
		w.full[dir] = true
	}
}

// ReportSizes prints one line on stderr for each log that got a ModeFull record
// since the last report, giving the size of the whole file or why it could not be
// read. A log that is gone gets no line. Call it when the run has ended: nothing
// deletes a review folder, and a full log is the part of one that grows large.
func (w *Writer) ReportSizes() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	dirs := slices.Sorted(maps.Keys(w.full))
	clear(w.full)
	if w.stderr == nil {
		return
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, FileName)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			// The error names the path.
			_, _ = fmt.Fprintf(w.stderr, "atcr: cannot read the size of a call log: %s\n", err)
			continue
		}
		_, _ = fmt.Fprintf(w.stderr, "atcr: call log %s is %s; it holds prompts and code, and is kept until you delete it\n", path, sizeText(info.Size()))
	}
}

// sizeText renders a file size for a person.
func sizeText(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d bytes", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// append makes the record's one write. The file is opened per record rather
// than held open, so a long-lived `atcr serve` does not collect a descriptor for
// every review it ever ran.
func (w *Writer) append(path string, line []byte) error {
	f, torn, err := w.open(path)
	if err != nil {
		return err
	}
	if torn {
		line = append([]byte{'\n'}, line...)
	}
	_, err = f.Write(line)
	return errors.Join(err, f.Close())
}

// openLog opens path for appending, creating it on first use. torn reports that
// the file ends in a partial line, left by a run that was killed mid-write.
//
// Anything but a regular file is refused: a review folder can be part of a
// checked-out repo, where a planted link would send the log elsewhere and a
// FIFO would block the call.
func openLog(path string) (io.WriteCloser, bool, error) {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := openAppend(path)
	if err != nil {
		return nil, false, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, false, errors.Join(err, f.Close())
	}
	if info.Size() == 0 {
		return f, false, nil
	}
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, info.Size()-1); err != nil {
		return nil, false, errors.Join(err, f.Close())
	}
	return f, last[0] != '\n', nil
}

// openAppend is openLog's open, without its check of what is at path. The file
// is opened again for every record, so it refuses a link by itself: one could
// be swapped in after the check.
func openAppend(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND|openNoFollow, 0o600)
}

// metaRecord fills everything but the bodies. Only the error and the endpoint
// can carry a secret; names and paths are left as they are, because the token
// scrub would also cut an ordinary name such as "disk-cache.go".
func metaRecord(mi hookobs.Invocation, redact func(string) string) Record {
	rec := Record{
		Seq:              mi.Seq,
		RunID:            mi.RunID,
		Agent:            mi.AgentName,
		Stage:            mi.Stage,
		Model:            mi.Model,
		Provider:         mi.Provider,
		BaseURL:          redact(mi.BaseURL),
		StartedAt:        mi.StartedAt,
		DurationMS:       mi.Duration.Milliseconds(),
		Attempts:         mi.Attempts,
		PromptTokens:     mi.PromptTokens,
		CompletionTokens: mi.CompletionTokens,
		CostUSD:          mi.CostUSD,
		MaxTokens:        mi.MaxTokens,
		ThinkingLevel:    mi.ThinkingLevel,
		FinishReason:     mi.FinishReason,
		Truncated:        mi.Truncated,
		Error:            redact(mi.Err),
		PromptSHA256:     mi.PromptSHA256,
		PromptBytes:      mi.PromptBytes,
	}
	// The provider falls back to the endpoint when the call has no name for it.
	if mi.Provider == mi.BaseURL {
		rec.Provider = rec.BaseURL
	}
	for _, c := range mi.ResponseToolCalls {
		rec.ToolCalls = append(rec.ToolCalls, ToolCallSize{
			Name: rec.clip(c.Name, maxMetaBytes), ArgumentBytes: len(c.Arguments),
		})
	}
	for _, c := range mi.CodeContext {
		// An empty path is the engine's own prefix, which belongs to no file.
		if c.Path != "" {
			rec.ContextPaths = append(rec.ContextPaths, rec.clip(c.Path, maxMetaBytes))
		}
	}
	for _, s := range []*string{
		&rec.RunID, &rec.Agent, &rec.Stage, &rec.Model, &rec.Provider, &rec.BaseURL,
		&rec.ThinkingLevel, &rec.FinishReason, &rec.Error, &rec.PromptSHA256,
	} {
		*s = rec.clip(*s, maxMetaBytes)
	}
	return rec
}

// providerText matches the provider's own words in an
// llmclient.HTTPStatusError, however the error was wrapped.
var providerText = regexp.MustCompile(`(?s)(provider returned HTTP \d+: ).*`)

// dropProviderText keeps the status of a provider error and drops its message,
// which can quote the request back.
func dropProviderText(s string) string {
	return providerText.ReplaceAllString(s, "${1}[provider message omitted]")
}

// encodeFull adds the bodies to rec, halving what each may take until the
// encoded record fits. JSON escaping can grow text sixfold, so the field cap
// alone does not bound the record.
func encodeFull(rec Record, mi hookobs.Invocation, redact func(string) string) ([]byte, error) {
	// Redacted before anything is cut: half a secret has no shape to match.
	prompt, response := redact(mi.Prompt), redact(mi.Response)
	// Out of bounds, the offset would panic the call this only logs.
	rec.MessagesOffset = min(max(mi.MessagesOffset, 0), len(mi.Messages))
	var messages []Message
	for _, m := range mi.Messages[rec.MessagesOffset:] {
		out := Message{Role: m.Role, Content: redact(m.Content), ToolCallID: m.ToolCallID}
		for _, c := range m.ToolCalls {
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: c.ID, Name: c.Name, Arguments: redact(c.Arguments)})
		}
		messages = append(messages, out)
	}

	for limit := maxFieldBytes; limit >= minFieldBytes; limit /= 2 {
		full := rec
		full.Prompt = full.clip(prompt, limit)
		full.Response = full.clip(response, limit)
		full.Messages = full.clipMessages(messages, limit)
		line, err := encode(full)
		if err != nil || len(line) < maxRecordBytes {
			return line, err
		}
	}
	rec.TruncatedBody = true
	return encodeMeta(rec)
}

// encodeMeta encodes a record with no bodies, halving its lists until it fits.
// The strings alone always do (see maxMetaBytes).
func encodeMeta(rec Record) ([]byte, error) {
	for {
		line, err := encode(rec)
		if err != nil || len(line) < maxRecordBytes || len(rec.ToolCalls)+len(rec.ContextPaths) == 0 {
			return line, err
		}
		rec.ToolCalls = rec.ToolCalls[:len(rec.ToolCalls)/2]
		rec.ContextPaths = rec.ContextPaths[:len(rec.ContextPaths)/2]
		rec.TruncatedBody = true
	}
}

// encode returns rec as one line. HTML escaping is off because the log is not
// HTML and source code is full of the characters it would grow.
func encode(rec Record) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rec); err != nil {
		return nil, fmt.Errorf("encoding call record: %w", err)
	}
	return buf.Bytes(), nil
}

// clip cuts s to at most limit bytes on a rune boundary, noting on rec when it
// did.
func (r *Record) clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	r.TruncatedBody = true
	for i := 0; i < utf8.UTFMax && limit > 0 && !utf8.RuneStart(s[limit]); i++ {
		limit--
	}
	return s[:limit]
}

// clipMessages keeps messages in order until their text reaches limit in total.
// The one that crosses it is cut and the ones after it are left out.
func (r *Record) clipMessages(messages []Message, limit int) []Message {
	var out []Message
	for _, m := range messages {
		if limit <= 0 {
			r.TruncatedBody = true
			break
		}
		m.Content = r.clip(m.Content, limit)
		limit -= len(m.Content)
		calls := m.ToolCalls
		m.ToolCalls = nil
		for _, c := range calls {
			c.Arguments = r.clip(c.Arguments, limit)
			limit -= len(c.Arguments)
			m.ToolCalls = append(m.ToolCalls, c)
		}
		out = append(out, m)
	}
	return out
}
