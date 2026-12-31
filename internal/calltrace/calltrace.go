// Package calltrace reads the calls.jsonl that internal/calllog writes into a
// review folder and totals it per agent and per stage.
//
// It is a package of its own because calllog implements hookobs.Observer and so
// reaches net/http. Reading the log back must not: nothing below this package
// imports net, which its tests check over the whole dependency graph.
package calltrace

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// FileName is the log's name inside a review folder. It is calllog.FileName,
// repeated here for the reason above; a test keeps the two equal.
const FileName = "calls.jsonl"

// The check types, in the order Trace.Checks lists them.
const (
	CheckTruncated = "truncated"
	CheckError     = "error"
	CheckRetried   = "retried"
	CheckDuplicate = "duplicate"
)

// Metrics are the totals of a set of calls. TotalDurationMS adds up calls that
// ran side by side, so it can exceed the time the run took.
type Metrics struct {
	Calls             int     `json:"calls"`
	PromptTokens      int     `json:"prompt_tokens"`
	CompletionTokens  int     `json:"completion_tokens"`
	CostUSD           float64 `json:"cost_usd"`
	TotalDurationMS   int64   `json:"total_duration_ms"`
	LongestDurationMS int64   `json:"longest_duration_ms"`
	RetriedCalls      int     `json:"retried_calls"`
	ErroredCalls      int     `json:"errored_calls"`
}

// Agent is one agent's totals over every stage.
type Agent struct {
	Agent string `json:"agent"`
	Metrics
}

// Stage is one agent's totals in one stage.
type Stage struct {
	Agent string `json:"agent"`
	Stage string `json:"stage"`
	Metrics
}

// Check is a call worth a look, or for CheckDuplicate the group of calls in
// which one agent sent one model the same prompt.
//
// A duplicate's Attempts is the total over its calls, and its Stage,
// FinishReason and Error are empty unless every call has the same value.
type Check struct {
	Type               string  `json:"type"`
	Seqs               []int64 `json:"seqs"`
	Occurrences        int     `json:"occurrences"`
	Agent              string  `json:"agent"`
	Stage              string  `json:"stage"`
	Model              string  `json:"model"`
	Attempts           int     `json:"attempts"`
	FinishReason       string  `json:"finish_reason"`
	Error              string  `json:"error"`
	PromptSHA256       string  `json:"prompt_sha256"`
	WastedPromptTokens int     `json:"wasted_prompt_tokens"`
}

// Trace is a review's call log, totaled.
type Trace struct {
	ReviewID string `json:"review_id"`
	RunID    string `json:"run_id"`
	Metrics
	// SkippedLines counts the lines that hold no readable record, such as the
	// partial one a killed run leaves, or one with a value out of range. The
	// totals do not include them.
	SkippedLines int `json:"skipped_lines"`
	// Agents is sorted by agent, Stages by agent then stage, and Checks by type
	// (in the order of the constants above) then first call. None is ever nil.
	Agents []Agent `json:"agents"`
	Stages []Stage `json:"stages"`
	Checks []Check `json:"checks"`
}

// maxLineBytes bounds one line. It is over the writer's bound for a record, so a
// longer line is not one the writer wrote.
const maxLineBytes = 1 << 20

// The largest values a call can have. They are far above any real call, so a
// larger one is a damaged or edited line, which would swamp the totals.
const (
	maxTokens     = 100_000_000
	maxCostUSD    = 100_000
	maxDurationMS = 7 * 24 * 60 * 60 * 1000 // a week
)

// call is what the trace needs of a calllog.Record. The prompts and responses a
// full log holds are not read.
type call struct {
	Seq              int64     `json:"seq"`
	RunID            string    `json:"run_id"`
	Agent            string    `json:"agent"`
	Stage            string    `json:"stage"`
	Model            string    `json:"model"`
	StartedAt        time.Time `json:"started_at"`
	DurationMS       int64     `json:"duration_ms"`
	Attempts         int       `json:"attempts"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	CostUSD          float64   `json:"cost_usd"`
	FinishReason     string    `json:"finish_reason"`
	Truncated        bool      `json:"truncated"`
	Error            string    `json:"error"`
	PromptSHA256     string    `json:"prompt_sha256"`
}

// Read totals the call log in dir. A folder with no log is a Trace with no
// calls, not an error.
func Read(dir, reviewID string) (Trace, error) {
	calls, skipped, err := readCalls(filepath.Join(dir, FileName))
	if err != nil {
		return Trace{}, err
	}
	t := build(calls)
	t.ReviewID, t.SkippedLines = reviewID, skipped
	return t, nil
}

// openLog opens the log at path for reading. Like the writer it refuses anything
// but a regular file. It checks the file it opened, not the path, so nothing can
// be swapped in between.
func openLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|openGuard, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("%s is not a regular file: %w", path, err)
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", path)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// readCalls returns the calls logged at path and the number of lines that hold
// none, or none in range. A file that is not there holds no calls.
func readCalls(path string) (calls []call, skipped int, err error) {
	f, err := openLog(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = f.Close() }()

	r := bufio.NewReaderSize(f, maxLineBytes)
	for {
		line, err := r.ReadSlice('\n')
		tooLong := errors.Is(err, bufio.ErrBufferFull)
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = r.ReadSlice('\n')
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, fmt.Errorf("reading %s: %w", path, err)
		}
		if tooLong {
			skipped++
		} else if line = bytes.TrimSpace(line); len(line) > 0 {
			// Seq starts at 1, so a line without one is some other JSON.
			var c call
			if json.Unmarshal(line, &c) != nil || c.Seq < 1 || !c.inRange() {
				skipped++
			} else {
				calls = append(calls, c)
			}
		}
		if err != nil {
			return calls, skipped, nil
		}
	}
}

// build totals calls. It sorts them into the order they were made: by Seq, then,
// since every process counts from 1 and a resume appends to the same log, by
// start time.
func build(calls []call) Trace {
	slices.SortStableFunc(calls, func(a, b call) int {
		return cmp.Or(cmp.Compare(a.Seq, b.Seq), a.StartedAt.Compare(b.StartedAt))
	})

	type stageKey struct{ agent, stage string }
	type promptKey struct{ agent, model, digest string }
	t := Trace{Agents: []Agent{}, Stages: []Stage{}, Checks: []Check{}}
	agents := map[string]*Metrics{}
	stages := map[stageKey]*Metrics{}
	prompts := map[promptKey][]call{}
	var order []promptKey
	perType := map[string][]Check{}
	for _, c := range calls {
		if t.RunID == "" {
			t.RunID = c.RunID
		}
		sk := stageKey{c.Agent, c.Stage}
		if agents[c.Agent] == nil {
			agents[c.Agent] = &Metrics{}
		}
		if stages[sk] == nil {
			stages[sk] = &Metrics{}
		}
		t.add(c)
		agents[c.Agent].add(c)
		stages[sk].add(c)

		if c.Truncated {
			perType[CheckTruncated] = append(perType[CheckTruncated], newCheck(CheckTruncated, c))
		}
		if c.errored() {
			perType[CheckError] = append(perType[CheckError], newCheck(CheckError, c))
		}
		if c.retried() {
			perType[CheckRetried] = append(perType[CheckRetried], newCheck(CheckRetried, c))
		}
		if c.PromptSHA256 != "" {
			pk := promptKey{c.Agent, c.Model, c.PromptSHA256}
			if prompts[pk] == nil {
				order = append(order, pk)
			}
			prompts[pk] = append(prompts[pk], c)
		}
	}
	for _, pk := range order {
		if group := prompts[pk]; len(group) > 1 {
			perType[CheckDuplicate] = append(perType[CheckDuplicate], duplicateCheck(group))
		}
	}

	t.CostUSD = roundCost(t.CostUSD)
	for _, name := range slices.Sorted(maps.Keys(agents)) {
		m := *agents[name]
		m.CostUSD = roundCost(m.CostUSD)
		t.Agents = append(t.Agents, Agent{Agent: name, Metrics: m})
	}
	keys := slices.SortedFunc(maps.Keys(stages), func(a, b stageKey) int {
		return cmp.Or(cmp.Compare(a.agent, b.agent), cmp.Compare(a.stage, b.stage))
	})
	for _, k := range keys {
		m := *stages[k]
		m.CostUSD = roundCost(m.CostUSD)
		t.Stages = append(t.Stages, Stage{Stage: k.stage, Agent: k.agent, Metrics: m})
	}
	for _, typ := range []string{CheckTruncated, CheckError, CheckRetried, CheckDuplicate} {
		t.Checks = append(t.Checks, perType[typ]...)
	}
	return t
}

func (c call) retried() bool { return c.Attempts > 1 }
func (c call) errored() bool { return c.Error != "" }

// inRange reports whether every value Metrics.add sums is one a call can have.
func (c call) inRange() bool {
	return c.PromptTokens >= 0 && c.PromptTokens <= maxTokens &&
		c.CompletionTokens >= 0 && c.CompletionTokens <= maxTokens &&
		c.CostUSD >= 0 && c.CostUSD <= maxCostUSD &&
		c.DurationMS >= 0 && c.DurationMS <= maxDurationMS
}

func (m *Metrics) add(c call) {
	m.Calls++
	m.PromptTokens += c.PromptTokens
	m.CompletionTokens += c.CompletionTokens
	m.CostUSD += c.CostUSD
	m.TotalDurationMS += c.DurationMS
	m.LongestDurationMS = max(m.LongestDurationMS, c.DurationMS)
	if c.retried() {
		m.RetriedCalls++
	}
	if c.errored() {
		m.ErroredCalls++
	}
}

// roundCost drops the noise of adding floats, far below any price.
func roundCost(usd float64) float64 { return math.Round(usd*1e9) / 1e9 }

func newCheck(typ string, c call) Check {
	return Check{
		Type: typ, Seqs: []int64{c.Seq}, Occurrences: 1,
		Agent: c.Agent, Stage: c.Stage, Model: c.Model, Attempts: c.Attempts,
		FinishReason: c.FinishReason, Error: c.Error, PromptSHA256: c.PromptSHA256,
	}
}

// duplicateCheck is the check for group, two or more calls in order.
func duplicateCheck(group []call) Check {
	d := newCheck(CheckDuplicate, group[0])
	for _, c := range group[1:] {
		d.Seqs = append(d.Seqs, c.Seq)
		d.Occurrences++
		d.Attempts += c.Attempts
		d.WastedPromptTokens += c.PromptTokens
		if c.Stage != group[0].Stage {
			d.Stage = ""
		}
		if c.FinishReason != group[0].FinishReason {
			d.FinishReason = ""
		}
		if c.Error != group[0].Error {
			d.Error = ""
		}
	}
	return d
}
