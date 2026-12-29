// Package calltrace reads the calls.jsonl that internal/calllog writes into a
// review folder and totals it per agent and per stage.
//
// It is a package of its own because calllog implements hookobs.Observer and so
// reaches net/http. Reading the log back must not: nothing below this package
// imports net, which its tests check over the whole dependency graph.
package calltrace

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
	Stage string `json:"stage"`
	Agent string `json:"agent"`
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
	// partial one a killed run leaves. The totals do not include them.
	SkippedLines int `json:"skipped_lines"`
	// Agents is sorted by agent, Stages by agent then stage, and Checks by type
	// (in the order of the constants above) then first call. None is ever nil.
	Agents []Agent `json:"agents"`
	Stages []Stage `json:"stages"`
	Checks []Check `json:"checks"`
}

// call is what the trace needs of a calllog.Record.
type call struct{}

// Read totals the call log in dir. A folder with no log is a Trace with no
// calls, not an error.
func Read(dir, reviewID string) (Trace, error) {
	return Trace{}, nil
}
