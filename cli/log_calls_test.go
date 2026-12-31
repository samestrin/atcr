package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/samestrin/atcr/internal/registry"
)

// execWithCallLog runs the command tree the way Main does, with the call log
// attached and dir as the folder it writes to.
func execWithCallLog(t *testing.T, dir string, hooks Hooks, args ...string) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	root := NewRootCmd()
	root.SetArgs(args)
	root.SetOut(&buf)
	root.SetErr(&buf)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = hookobs.WithCall(withHooks(ctx, hooks, &buf), hookobs.Call{ReviewDir: dir})
	err := root.ExecuteContext(ctx)
	out := buf.String()
	if err != nil {
		out += err.Error()
	}
	return exitCode(err), out
}

// logCallsEntry is a command that takes --log-calls.
type logCallsEntry struct {
	// setup prepares a run against the provider at url and returns its arguments.
	setup func(t *testing.T, url string) []string
	calls int // model calls the run makes
	// dir is the folder the command itself stamps on its calls. Empty when the
	// test has to stamp one.
	dir string
}

// logCallsEntryPoints are the commands that take --log-calls.
var logCallsEntryPoints = map[string]logCallsEntry{
	"review": {calls: 1, setup: func(t *testing.T, url string) []string {
		liveReviewConfig(t, url, "bruce")
		return []string{"review", "--base", "HEAD^"}
	}},
	"resume": {calls: 1, setup: func(t *testing.T, url string) []string {
		liveReviewConfig(t, url, "bruce")
		writeResumeReviewFixture(t, "2026-06-18_demo", gitRevParse(t, "HEAD^"), gitRevParse(t, "HEAD"), []string{"bruce"}, nil)
		return []string{"review", "--resume", "latest", "--base", "HEAD^"}
	}},
	"verify": {calls: 1, dir: filepath.Join(".atcr", "reviews", "r"), setup: func(t *testing.T, url string) []string {
		disputedReview(t, url)
		return []string{"verify", "r"}
	}},
	// One call each for the proposer, the challenger and the judge.
	"debate": {calls: 3, dir: filepath.Join(".atcr", "reviews", "r"), setup: func(t *testing.T, url string) []string {
		disputedReview(t, url)
		return []string{"debate", "r"}
	}},
}

// run executes args and returns the folder its call log belongs in.
func (e logCallsEntry) run(t *testing.T, args ...string) (dir string, code int, out string) {
	t.Helper()
	stamp := ""
	if dir = e.dir; dir == "" {
		dir = t.TempDir()
		stamp = dir
	}
	code, out = execWithCallLog(t, stamp, Hooks{}, args...)
	return dir, code, out
}

// appendRegistry adds extra to the user registry liveReviewConfig wrote.
func appendRegistry(t *testing.T, extra string) {
	t.Helper()
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	f, err := os.OpenFile(filepath.Join(home, ".config", "atcr", "registry.yaml"), os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(extra)
	require.NoError(t, errors.Join(err, f.Close()))
}

// disputedReview writes review "r" with one finding that both verify and debate
// take up, and a registry that fills every role from the provider at url.
func disputedReview(t *testing.T, url string) {
	t.Helper()
	liveReviewConfig(t, url, "bruce")
	appendRegistry(t, "  sam:\n    provider: p\n    model: m-sam\n    role: skeptic\n"+
		"  judy:\n    provider: p\n    model: m-judy\n    role: judge\n")
	verifyFixture(t, "r", []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.txt", Line: 1, Problem: "x", Confidence: "HIGH",
		Reviewers: []string{"bruce"}, Disagreement: "MEDIUM vs HIGH",
	}})
	// Both commands read the code at the manifest's head, which has to be a SHA.
	require.NoError(t, os.WriteFile(filepath.Join(".atcr", "reviews", "r", "manifest.json"),
		[]byte(`{"base":"`+gitRevParse(t, "HEAD^")+`","head":"`+gitRevParse(t, "HEAD")+`","roster":["bruce"],"partial":false,"stages":["review"]}`), 0o644))
}

// TestLogCalls_FlagAndConfig: --log-calls beats log_calls, which beats the
// default, and off writes no file. The provider is called in every case.
func TestLogCalls_FlagAndConfig(t *testing.T) {
	for cmdName, entry := range logCallsEntryPoints {
		for name, tc := range map[string]struct {
			config string
			flags  []string
			want   calllog.Mode
		}{
			"default is meta":       {want: calllog.ModeMeta},
			"config off":            {config: "off", want: calllog.ModeOff},
			"config full":           {config: "full", want: calllog.ModeFull},
			"flag off":              {flags: []string{"--log-calls=off"}, want: calllog.ModeOff},
			"flag off over config":  {config: "full", flags: []string{"--log-calls=off"}, want: calllog.ModeOff},
			"flag full over config": {config: "off", flags: []string{"--log-calls=full"}, want: calllog.ModeFull},
			"flag meta over config": {config: "off", flags: []string{"--log-calls=meta"}, want: calllog.ModeMeta},
		} {
			t.Run(cmdName+"/"+name, func(t *testing.T) {
				isolate(t)
				t.Setenv(testReviewKeyEnv, "secret")
				initGitRepoWithChange(t)
				srv, calls := countingMockProvider(t)
				args := append(entry.setup(t, srv.URL), tc.flags...)
				if tc.config != "" {
					appendProjectConfig(t, "\nlog_calls: "+tc.config+"\n")
				}

				dir, code, out := entry.run(t, args...)
				require.Equal(t, 0, code, out)
				require.EqualValues(t, entry.calls, atomic.LoadInt32(calls))

				if tc.want == calllog.ModeOff {
					require.NoFileExists(t, filepath.Join(dir, calllog.FileName))
					return
				}
				recs := readCallLog(t, dir)
				require.Len(t, recs, entry.calls)
				for _, rec := range recs {
					require.Equal(t, tc.want == calllog.ModeFull, rec.Prompt != "" || len(rec.Messages) > 0)
					require.Equal(t, tc.want == calllog.ModeFull, rec.Response != "")
				}
			})
		}
	}
}

// TestLogCalls_InvalidIsUsageError: a bad value from either source exits 2
// before any provider is called.
func TestLogCalls_InvalidIsUsageError(t *testing.T) {
	for cmdName, entry := range logCallsEntryPoints {
		for name, tc := range map[string]struct {
			config string
			flags  []string
			want   string
		}{
			"flag":                  {flags: []string{"--log-calls=verbose"}, want: "--log-calls"},
			"empty flag":            {flags: []string{"--log-calls="}, want: "--log-calls"},
			"flag over good config": {config: "off", flags: []string{"--log-calls=FULL"}, want: "--log-calls"},
			"config":                {config: "verbose", want: "log_calls"},
			"config under flag":     {config: "verbose", flags: []string{"--log-calls=off"}, want: "log_calls"},
		} {
			t.Run(cmdName+"/"+name, func(t *testing.T) {
				isolate(t)
				t.Setenv(testReviewKeyEnv, "secret")
				initGitRepoWithChange(t)
				srv, calls := countingMockProvider(t)
				args := append(entry.setup(t, srv.URL), tc.flags...)
				if tc.config != "" {
					appendProjectConfig(t, "\nlog_calls: "+tc.config+"\n")
				}

				dir, code, out := entry.run(t, args...)
				require.Equal(t, 2, code, out)
				require.Contains(t, out, tc.want)
				require.Contains(t, out, "off, meta")
				require.Zero(t, atomic.LoadInt32(calls))
				require.NoFileExists(t, filepath.Join(dir, calllog.FileName))
			})
		}
	}
}

// A dry run calls no model, but a typo in the flag is still refused there, as
// --fields is.
func TestLogCalls_InvalidIsUsageErrorOnDryRun(t *testing.T) {
	isolate(t)
	code, out := execWithCallLog(t, t.TempDir(), Hooks{}, "review", "--dry-run", "--log-calls=verbose")
	require.Equal(t, 2, code, out)
	require.Contains(t, out, "--log-calls: invalid call log mode")
}

// The flag is checked before the review is looked up, so a typo is what the
// error names.
func TestLogCalls_InvalidIsReportedBeforeAMissingReview(t *testing.T) {
	for _, cmdName := range []string{"verify", "debate"} {
		t.Run(cmdName, func(t *testing.T) {
			isolate(t)
			code, out := execWithCallLog(t, "", Hooks{}, cmdName, "nosuch", "--log-calls=verbose")
			require.Equal(t, 2, code, out)
			require.Contains(t, out, "--log-calls: invalid call log mode")
		})
	}
}

// TestLogCalls_FullScrubsTheProviderKey: a full log holds the response, and a
// configured key with no recognizable shape is scrubbed from it by value.
func TestLogCalls_FullScrubsTheProviderKey(t *testing.T) {
	const key = "plain-provider-key-value"
	for cmdName, entry := range logCallsEntryPoints {
		t.Run(cmdName, func(t *testing.T) {
			isolate(t)
			t.Setenv(testReviewKeyEnv, key)
			initGitRepoWithChange(t)
			srv := chatServer(t, http.StatusOK, `{"choices":[{"message":{"role":"assistant","content":"echo `+key+` end"}}]}`)
			args := append(entry.setup(t, srv.URL), "--log-calls=full")

			dir, _, out := entry.run(t, args...)
			recs := readCallLog(t, dir)
			require.Len(t, recs, entry.calls, out)
			for _, rec := range recs {
				require.Contains(t, rec.Response, "echo ")
				require.NotContains(t, rec.Response, key)
			}
		})
	}
}

// TestLogCalls_OffKeepsTheWrapper: the setting covers the local file only, so an
// embedding binary's observer still sees every call.
func TestLogCalls_OffKeepsTheWrapper(t *testing.T) {
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	initGitRepoWithChange(t)
	args := logCallsEntryPoints["review"].setup(t, liveMockProvider(t).URL)
	dir := t.TempDir()
	var seen int32
	hooks := Hooks{ModelInvocation: observerFunc(func(context.Context, ModelInvocation) { atomic.AddInt32(&seen, 1) })}

	code, out := execWithCallLog(t, dir, hooks, append(args, "--log-calls=off")...)
	require.Equal(t, 0, code, out)
	require.EqualValues(t, 1, atomic.LoadInt32(&seen))
	require.NoFileExists(t, filepath.Join(dir, calllog.FileName))
}

// TestLogCalls_ConfigLoadsOnlyWhatTheFlagTakes holds the registry's own list to
// calllog's: registry cannot import calllog, so the two are spelled out apart.
// The config forgives case and outer spaces and the flag does not, so they are
// compared on the plain value.
func TestLogCalls_ConfigLoadsOnlyWhatTheFlagTakes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	for _, v := range []string{"", "off", "meta", "full", "OFF", "on", "none", "verbose", " off", " Full ", " "} {
		require.NoError(t, os.WriteFile(path, []byte("agents: [bruce]\nlog_calls: \""+v+"\"\n"), 0o644))
		plain := strings.ToLower(strings.TrimSpace(v))
		cfg, configErr := registry.LoadProjectConfig(path)
		_, flagErr := calllog.ParseMode(plain)
		require.Equal(t, flagErr == nil, configErr == nil, "%q: config %v, flag %v", v, configErr, flagErr)
		if configErr == nil {
			require.Equal(t, plain, cfg.LogCalls, "%q", v)
		}
		if v != plain {
			_, err := calllog.ParseMode(v)
			require.Error(t, err, "the flag takes %q", v)
		}
	}
}
