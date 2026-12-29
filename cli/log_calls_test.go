package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/hookobs"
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

// logCallsEntryPoints are the two commands that take --log-calls. Each sets up
// a one-agent run and returns its arguments.
var logCallsEntryPoints = map[string]func(t *testing.T, url string) []string{
	"review": func(t *testing.T, url string) []string {
		liveReviewConfig(t, url, "bruce")
		return []string{"review", "--base", "HEAD^"}
	},
	"resume": func(t *testing.T, url string) []string {
		liveReviewConfig(t, url, "bruce")
		writeResumeReviewFixture(t, "2026-06-18_demo", gitRevParse(t, "HEAD^"), gitRevParse(t, "HEAD"), []string{"bruce"}, nil)
		return []string{"review", "--resume", "latest", "--base", "HEAD^"}
	},
}

// TestLogCalls_FlagAndConfig: --log-calls beats log_calls, which beats the
// default, and off writes no file. The provider is called in every case.
func TestLogCalls_FlagAndConfig(t *testing.T) {
	for cmdName, setup := range logCallsEntryPoints {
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
				args := append(setup(t, srv.URL), tc.flags...)
				if tc.config != "" {
					appendProjectConfig(t, "\nlog_calls: "+tc.config+"\n")
				}
				dir := t.TempDir()

				code, out := execWithCallLog(t, dir, Hooks{}, args...)
				require.Equal(t, 0, code, out)
				require.EqualValues(t, 1, atomic.LoadInt32(calls))

				if tc.want == calllog.ModeOff {
					require.NoFileExists(t, filepath.Join(dir, calllog.FileName))
					return
				}
				recs := readCallLog(t, dir)
				require.Len(t, recs, 1)
				require.Equal(t, tc.want == calllog.ModeFull, recs[0].Prompt != "")
				require.Equal(t, tc.want == calllog.ModeFull, recs[0].Response != "")
			})
		}
	}
}

// TestLogCalls_InvalidIsUsageError: a bad value from either source exits 2
// before any provider is called.
func TestLogCalls_InvalidIsUsageError(t *testing.T) {
	for cmdName, setup := range logCallsEntryPoints {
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
				args := append(setup(t, srv.URL), tc.flags...)
				if tc.config != "" {
					appendProjectConfig(t, "\nlog_calls: "+tc.config+"\n")
				}
				dir := t.TempDir()

				code, out := execWithCallLog(t, dir, Hooks{}, args...)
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

// TestLogCalls_OffKeepsTheWrapper: the setting covers the local file only, so an
// embedding binary's observer still sees every call.
func TestLogCalls_OffKeepsTheWrapper(t *testing.T) {
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	initGitRepoWithChange(t)
	args := logCallsEntryPoints["review"](t, liveMockProvider(t).URL)
	dir := t.TempDir()
	var seen int32
	hooks := Hooks{ModelInvocation: observerFunc(func(context.Context, ModelInvocation) { atomic.AddInt32(&seen, 1) })}

	code, out := execWithCallLog(t, dir, hooks, append(args, "--log-calls=off")...)
	require.Equal(t, 0, code, out)
	require.EqualValues(t, 1, atomic.LoadInt32(&seen))
	require.NoFileExists(t, filepath.Join(dir, calllog.FileName))
}

// TestLogCalls_ConfigAndFlagAcceptTheSameValues holds the registry's own list to
// calllog's: registry cannot import calllog, so the two are spelled out apart.
func TestLogCalls_ConfigAndFlagAcceptTheSameValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	for _, v := range []string{"", "off", "meta", "full", "OFF", "on", "none", "verbose", " off", " "} {
		require.NoError(t, os.WriteFile(path, []byte("agents: [bruce]\nlog_calls: \""+v+"\"\n"), 0o644))
		_, configErr := registry.LoadProjectConfig(path)
		_, flagErr := calllog.ParseMode(v)
		require.Equal(t, flagErr == nil, configErr == nil, "%q: config %v, flag %v", v, configErr, flagErr)
	}
}
