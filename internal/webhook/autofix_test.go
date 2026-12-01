package webhook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// testPushToken is the push token's value; it must reach the child only
	// through its environment, never an argument or a log line.
	testPushToken = "atcr-test-push-token-7f3a9c41d2"
	// testPushTokenEnv is the daemon variable that holds it.
	testPushTokenEnv = "ATCR_TEST_AUTOFIX_PUSH_TOKEN"
)

// autoFixStub is a stand-in `atcr` binary: a shell script that records its
// arguments, working directory, GITHUB_TOKEN and the reviewed tree's own
// .atcr/config.yaml under rec, then runs body.
type autoFixStub struct {
	path string
	rec  string
}

func newAutoFixStub(t *testing.T, body string) autoFixStub {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub atcr binary is a POSIX shell script")
	}
	dir := t.TempDir()
	rec := filepath.Join(dir, "rec")
	require.NoError(t, os.MkdirAll(rec, 0o755))
	script := fmt.Sprintf(`#!/bin/sh
for a in "$@"; do printf '%%s\n' "$a"; done > %[1]q/args
pwd -P > %[1]q/pwd
printf '%%s' "$GITHUB_TOKEN" > %[1]q/token
cat .atcr/config.yaml > %[1]q/tree-config 2>/dev/null
%[2]s
`, rec, body)
	path := filepath.Join(dir, "atcr")
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return autoFixStub{path: path, rec: rec}
}

func (s autoFixStub) read(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(s.rec, name))
	require.NoError(t, err)
	return string(body)
}

func (s autoFixStub) ran() bool {
	_, err := os.Stat(filepath.Join(s.rec, "args"))
	return err == nil
}

// logLines collects Logf lines; the child's output arrives on another goroutine.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logLines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

const (
	prHeadConfig   = "auto_fix:\n  validate_command: \"pr-head-command\"\n"
	operatorConfig = "auto_fix:\n  validate_command: \"operator-command\"\n"
)

// newAutoFixFixture is a PR whose head carries its own .atcr/config.yaml, and
// an operator checkout whose .atcr/config.yaml sets a different command.
func newAutoFixFixture(t *testing.T) prFixture {
	t.Helper()
	f := newPRFixtureWith(t, map[string]string{".atcr/config.yaml": prHeadConfig})
	require.NoError(t, os.MkdirAll(filepath.Join(f.checkout, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(f.checkout, ".atcr", "config.yaml"), []byte(operatorConfig), 0o644))
	return f
}

func newAutoFixRunner(f prFixture, stub autoFixStub, logs *logLines) *AutoFixRunner {
	return &AutoFixRunner{
		Repos:        f.repos(),
		Scratch:      f.scratch,
		Binary:       stub.path,
		PushTokenEnv: testPushTokenEnv,
		Logf:         logs.logf,
	}
}

func assertNoToken(t *testing.T, logs *logLines, err error) {
	t.Helper()
	for _, line := range logs.all() {
		assert.NotContains(t, line, testPushToken, "push token in log line")
	}
	if err != nil {
		assert.NotContains(t, err.Error(), testPushToken, "push token in returned error")
	}
}

func TestAutoFixRunner_RunsAtcrWithOperatorConfigDir(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	// The daemon's own GITHUB_TOKEN (a review token) must not reach the child.
	t.Setenv("GITHUB_TOKEN", "ghp_ReviewTokenNotForPushing0123456789")
	stub := newAutoFixStub(t, `echo "pushing with $GITHUB_TOKEN"; echo "stderr $GITHUB_TOKEN" >&2; exit 0`)
	logs := &logLines{}

	err := newAutoFixRunner(f, stub, logs).Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"})
	require.NoError(t, err)

	args := strings.Split(strings.TrimSuffix(stub.read(t, "args"), "\n"), "\n")
	assert.Equal(t, []string{
		"review",
		"--auto-fix",
		"--auto-fix-base=feature/login",
		"--config-dir=" + f.checkout,
		"--repo=acme/widget",
	}, args)
	for _, a := range args {
		assert.NotContains(t, a, testPushToken, "push token in an argument")
	}

	// The child ran in the PR-head worktree, whose own config differs from the
	// operator's: only --config-dir points it at the operator's.
	scratch, err := filepath.EvalSymlinks(f.scratch)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(strings.TrimSpace(stub.read(t, "pwd")), scratch+string(filepath.Separator)), "child ran outside the worktree")
	assert.Equal(t, prHeadConfig, stub.read(t, "tree-config"))
	assert.NotEqual(t, prHeadConfig, operatorConfig)

	assert.Equal(t, testPushToken, stub.read(t, "token"), "the push token reaches the child as GITHUB_TOKEN")

	all := strings.Join(logs.all(), "\n")
	assert.Contains(t, all, "pushing with [redacted]")
	assert.Contains(t, all, "stderr [redacted]")
	assertNoToken(t, logs, nil)
	assertNothingLeft(t, f)
}

func TestAutoFixRunner_CancelledContextRemovesWorktreeAndBranch(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, `echo "token $GITHUB_TOKEN"; touch `+fmt.Sprintf("%q", "started")+`; exec sleep 30`)
	logs := &logLines{}
	r := newAutoFixRunner(f, stub, logs)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if stub.ran() && hasStarted(f) {
				return
			}
		}
	}()
	start := time.Now()
	err := r.Run(ctx, AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(start), 20*time.Second, "the child outlived the cancellation")
	assertNoToken(t, logs, err)
	assertNothingLeft(t, f)
}

// hasStarted reports whether a stub has touched "started" in its worktree.
func hasStarted(f prFixture) bool {
	matches, _ := filepath.Glob(filepath.Join(f.scratch, "*", "tree", "started"))
	return len(matches) > 0
}

func TestAutoFixRunner_TimeoutKillsChildIgnoringSIGTERM(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	old := autoFixKillGrace
	autoFixKillGrace = 200 * time.Millisecond
	t.Cleanup(func() { autoFixKillGrace = old })
	stub := newAutoFixStub(t, `trap '' TERM; exec sleep 30`)
	logs := &logLines{}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := newAutoFixRunner(f, stub, logs).Run(ctx, AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"})
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 20*time.Second, "a child ignoring SIGTERM was not killed")
	assertNothingLeft(t, f)
}

func TestAutoFixRunner_FailedRunReturnsErrorWithoutToken(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, `echo "auto-fix: refused, token $GITHUB_TOKEN" >&2; exit 3`)
	logs := &logLines{}

	err := newAutoFixRunner(f, stub, logs).Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "acme/widget#7")
	assert.Contains(t, strings.Join(logs.all(), "\n"), "auto-fix: refused, token [redacted]")
	assertNoToken(t, logs, err)
	assertNothingLeft(t, f)
}

func TestAutoFixRunner_RefusesBeforeCheckout(t *testing.T) {
	f := newAutoFixFixture(t)
	stub := newAutoFixStub(t, `exit 0`)
	target := AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"}

	cases := []struct {
		name   string
		env    string
		mutate func(*AutoFixRunner, *AutoFixTarget)
		want   error
	}{
		{name: "push token unset", want: ErrNoPushToken},
		{name: "push token blank", env: "  ", want: ErrNoPushToken},
		{name: "no push token env name", env: testPushToken, mutate: func(r *AutoFixRunner, _ *AutoFixTarget) { r.PushTokenEnv = "" }, want: ErrNoPushToken},
		{name: "no base", env: testPushToken, mutate: func(_ *AutoFixRunner, tg *AutoFixTarget) { tg.Base = " " }, want: ErrNoAutoFixBase},
		{name: "repo not allowlisted", env: testPushToken, mutate: func(_ *AutoFixRunner, tg *AutoFixTarget) { tg.Repo = "acme/other" }, want: ErrRepoNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env == "" {
				t.Setenv(testPushTokenEnv, "")
				require.NoError(t, os.Unsetenv(testPushTokenEnv))
			} else {
				t.Setenv(testPushTokenEnv, tc.env)
			}
			logs := &logLines{}
			r := newAutoFixRunner(f, stub, logs)
			tg := target
			if tc.mutate != nil {
				tc.mutate(r, &tg)
			}
			err := r.Run(context.Background(), tg)
			assert.True(t, errors.Is(err, tc.want), "got %v, want %v", err, tc.want)
			assert.False(t, stub.ran(), "atcr ran despite the refusal")
			assertNoToken(t, logs, err)
			assertNothingLeft(t, f)
		})
	}
}

func TestAutoFixLogWriter_SplitsRedactsAndCapsLines(t *testing.T) {
	logs := &logLines{}
	w := newAutoFixLogWriter("acme/widget#7", []string{testPushToken}, logs.logf)
	_, _ = w.Write([]byte("one " + testPushToken[:10]))
	_, _ = w.Write([]byte(testPushToken[10:] + " end\ntwo\n\nthree\n"))
	huge := strings.Repeat("x", autoFixLogChunk+10) + testPushToken + "\nafter\n"
	_, _ = w.Write([]byte(huge))
	w.Flush()

	lines := logs.all()
	require.Len(t, lines, 5, "%q", lines)
	assert.Equal(t, "webhook: auto-fix acme/widget#7: one [redacted] end", lines[0])
	assert.Equal(t, "webhook: auto-fix acme/widget#7: two", lines[1])
	assert.Equal(t, "webhook: auto-fix acme/widget#7: three", lines[2])
	assert.LessOrEqual(t, len([]rune(lines[3])), len("webhook: auto-fix acme/widget#7: ")+autoFixLogLineRunes)
	assert.True(t, strings.HasSuffix(lines[3], "…"), "a long line is marked truncated")
	assert.Equal(t, "webhook: auto-fix acme/widget#7: after", lines[4])
	assertNoToken(t, logs, nil)
}

// TestAutoFixLogWriter_OverLongLineWithoutNewlineIsCutOnce covers a child line
// longer than autoFixLogChunk that arrives with no newline: it is logged once,
// truncated, as soon as the chunk is full; the rest of that line is dropped
// across later writes; and the next line is logged again.
func TestAutoFixLogWriter_OverLongLineWithoutNewlineIsCutOnce(t *testing.T) {
	logs := &logLines{}
	w := newAutoFixLogWriter("acme/widget#7", []string{testPushToken}, logs.logf)

	// Two writes, neither with a newline, that together pass the chunk size.
	_, _ = w.Write([]byte(strings.Repeat("x", autoFixLogChunk/2)))
	require.Empty(t, logs.all(), "a line is not logged before it is complete or over-long")
	_, _ = w.Write([]byte(strings.Repeat("y", autoFixLogChunk/2+10)))
	lines := logs.all()
	require.Len(t, lines, 1, "the over-long line is logged as soon as the chunk is full")
	assert.True(t, strings.HasSuffix(lines[0], "…"), "the over-long line is marked truncated")
	assert.LessOrEqual(t, len([]rune(lines[0])), len("webhook: auto-fix acme/widget#7: ")+autoFixLogLineRunes)

	// The rest of that line, token included, is dropped; the next line is not.
	_, _ = w.Write([]byte(strings.Repeat("z", 100) + testPushToken))
	_, _ = w.Write([]byte(" tail\nnext line\n"))
	w.Flush()
	lines = logs.all()
	require.Len(t, lines, 2, "%q", lines)
	assert.Equal(t, "webhook: auto-fix acme/widget#7: next line", lines[1])
	assertNoToken(t, logs, nil)
}

// TestAutoFixLogWriter_RedactsTokenShapes covers a GitHub-token-shaped value
// that is not a configured secret, such as one a model quotes back.
func TestAutoFixLogWriter_RedactsTokenShapes(t *testing.T) {
	logs := &logLines{}
	w := newAutoFixLogWriter("acme/widget#7", nil, logs.logf)
	shaped := "ghp_" + strings.Repeat("a1", 15) // built here so the source holds no token-shaped literal
	_, _ = w.Write([]byte("quoted " + shaped + " back\n"))
	assert.Equal(t, []string{"webhook: auto-fix acme/widget#7: quoted [redacted] back"}, logs.all())
}

func TestChildEnv_DropsDaemonTokenAndRepoVars(t *testing.T) {
	got := childEnv([]string{
		"PATH=/bin",
		"GITHUB_TOKEN=daemon-review-token",
		"GIT_DIR=/elsewhere/.git",
		"GIT_WORK_TREE=/elsewhere",
		"GIT_INDEX_FILE=/elsewhere/.git/index",
		"GITHUB_TOKEN_EXTRA=kept",
		"HOME=/home/op",
	})
	assert.Equal(t, []string{"PATH=/bin", "GITHUB_TOKEN_EXTRA=kept", "HOME=/home/op"}, got)
}

// TestAutoFixRunner_FlushesLastLineWithoutNewline covers a child whose final
// output line has no newline: Run still logs it.
func TestAutoFixRunner_FlushesLastLineWithoutNewline(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, `echo "first"; printf 'last line, token %s' "$GITHUB_TOKEN"; exit 0`)
	logs := &logLines{}

	err := newAutoFixRunner(f, stub, logs).Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"webhook: auto-fix acme/widget#7: first",
		"webhook: auto-fix acme/widget#7: last line, token [redacted]",
	}, logs.all())
	assertNothingLeft(t, f)
}

// TestTerminate_KillsWhenSIGTERMCannotBeSent covers the fallback Windows takes,
// where a process cannot be sent SIGTERM: terminate kills it instead. The
// signal seam fails the way os.Process.Signal does there.
func TestTerminate_KillsWhenSIGTERMCannotBeSent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("starts a POSIX sleep")
	}
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	var signalled []os.Signal
	killed := 0
	oldSignal, oldKill := signalProcess, killProcess
	t.Cleanup(func() { signalProcess, killProcess = oldSignal, oldKill })
	signalProcess = func(_ *os.Process, sig os.Signal) error {
		signalled = append(signalled, sig)
		return errors.New("os: unsupported signal type")
	}
	killProcess = func(p *os.Process) error {
		killed++
		return oldKill(p)
	}

	require.NoError(t, terminate(cmd.Process))
	assert.Equal(t, []os.Signal{syscall.SIGTERM}, signalled, "SIGTERM is tried first")
	assert.Equal(t, 1, killed, "the process is killed when SIGTERM cannot be sent")
	err := cmd.Wait()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, "signal: killed", exitErr.Error())
}

// TestTerminate_SIGTERMSentOrProcessGoneDoesNotKill covers the other outcomes:
// a delivered SIGTERM leaves cleanup to the child, an already-exited child is
// reported as done, and a child that never started is nothing to stop.
func TestTerminate_SIGTERMSentOrProcessGoneDoesNotKill(t *testing.T) {
	oldSignal, oldKill := signalProcess, killProcess
	t.Cleanup(func() { signalProcess, killProcess = oldSignal, oldKill })
	killProcess = func(*os.Process) error {
		t.Error("terminate killed a process it did not need to")
		return nil
	}
	p := &os.Process{Pid: -1}

	signalProcess = func(*os.Process, os.Signal) error { return nil }
	assert.NoError(t, terminate(p))

	signalProcess = func(*os.Process, os.Signal) error { return os.ErrProcessDone }
	assert.ErrorIs(t, terminate(p), os.ErrProcessDone)

	signalProcess = func(*os.Process, os.Signal) error {
		t.Error("terminate signalled a process that never started")
		return nil
	}
	assert.NoError(t, terminate(nil))
}

// usageLine is the line `atcr review --auto-fix` ends with (cli/autofix.go,
// writeAutoFixUsage).
func usageLine(in, out int) string {
	return fmt.Sprintf("atcr-auto-fix-usage: tokens_in=%d tokens_out=%d scope=review-fanout not_counted=verify,debate,reconcile", in, out)
}

var usageNow = time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)

// newCappedRunner is newAutoFixRunner with token accounting: state is charged
// with every job's usage at usageNow, and jobCap is the per-job cap.
func newCappedRunner(t *testing.T, f prFixture, stub autoFixStub, logs *logLines, jobCap int) (*AutoFixRunner, *AutoFixState) {
	t.Helper()
	state := openState(t, filepath.Join(t.TempDir(), "autofix.json"), 10)
	r := newAutoFixRunner(f, stub, logs)
	r.JobTokenCap = jobCap
	r.State = state
	r.Now = func() time.Time { return usageNow }
	return r, state
}

func TestAutoFixRunner_JobOverTokenCapIsChargedAndReported(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	finished := filepath.Join(t.TempDir(), "finished")
	// The child keeps running after the usage line: the cap is enforced after
	// the fact, never by killing it.
	stub := newAutoFixStub(t, fmt.Sprintf("echo %q; sleep 0.2; touch %q; exit 0", usageLine(800, 300), finished))
	logs := &logLines{}
	r, state := newCappedRunner(t, f, stub, logs, 1000)

	err := r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrAutoFixJobTokenCap)
	assert.NotErrorIs(t, err, ErrAutoFixNoUsage)
	assert.Contains(t, err.Error(), "acme/widget#7")
	assert.Contains(t, err.Error(), "1100")
	assert.Contains(t, err.Error(), "1000")
	assert.FileExists(t, finished, "the over-cap child was stopped")
	// The report is child-written, so the day is charged at most JobTokenCap
	// for it (row 7b58e507abc768ce); the error still names the full report.
	assert.Equal(t, 1000, state.Tokens(usageNow), "the over-cap job is charged its job cap, not its report")
	assert.Contains(t, strings.Join(logs.all(), "\n"), "atcr-auto-fix-usage: tokens_in=800 tokens_out=300")
	assertNoToken(t, logs, err)
	assertNothingLeft(t, f)
}

// A hostile child can print any usage line; with a job cap one line charges
// the day at most that cap, so it cannot saturate the day's counter alone.
func TestAutoFixRunner_InflatedUsageIsClampedToJobTokenCap(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, fmt.Sprintf("echo %q; exit 0", usageLine(2000000000, 0)))
	r, state := newCappedRunner(t, f, stub, &logLines{}, 1000)
	state.SetDailyTokenCap(5000)

	err := r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrAutoFixJobTokenCap)
	assert.Contains(t, err.Error(), "used 2000000000 tokens (in 2000000000, out 0), cap 1000")
	assert.Equal(t, 1000, state.Tokens(usageNow), "the inflated report is charged at most the job cap")
	assert.NoError(t, state.Claim("ISS-2", "st", usageNow), "one inflated report used up the day")
}

func TestAutoFixRunner_JobAtTokenCapPasses(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, fmt.Sprintf("echo %q; exit 0", usageLine(700, 300)))
	r, state := newCappedRunner(t, f, stub, &logLines{}, 1000)

	require.NoError(t, r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"}))
	assert.Equal(t, 1000, state.Tokens(usageNow))
}

func TestAutoFixRunner_DayOverTokenCapRefusesNextClaim(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, fmt.Sprintf("echo %q; exit 0", usageLine(2000, 500)))
	r, state := newCappedRunner(t, f, stub, &logLines{}, 0)
	state.SetDailyTokenCap(2500)

	require.NoError(t, state.Claim("ISS-1", "st", usageNow))
	require.NoError(t, r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"}))
	assert.Equal(t, 2500, state.Tokens(usageNow))
	assert.ErrorIs(t, state.Claim("ISS-2", "st", usageNow), ErrAutoFixDailyTokenCap)
}

// With no job cap there is nothing to clamp to: an inflated report is charged
// in full and refuses every later claim that UTC day. This is the accepted
// overstatement risk chargeUsage documents; set job_token_cap to bound it.
func TestAutoFixRunner_InflatedUsageWithoutJobCapDeniesTheDay(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, fmt.Sprintf("echo %q; exit 0", usageLine(2000000000, 0)))
	r, state := newCappedRunner(t, f, stub, &logLines{}, 0)
	state.SetDailyTokenCap(2500)

	require.NoError(t, state.Claim("ISS-1", "st", usageNow))
	require.NoError(t, r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"}))
	assert.Equal(t, 2000000000, state.Tokens(usageNow), "without a job cap the full report is charged")
	assert.ErrorIs(t, state.Claim("ISS-2", "st", usageNow), ErrAutoFixDailyTokenCap)
	assert.ErrorIs(t, state.Claim("ISS-3", "st", usageNow.Add(14*time.Hour)), ErrAutoFixDailyTokenCap,
		"the denial lasts the rest of the UTC day")
	assert.NoError(t, state.Claim("ISS-4", "st", usageNow.Add(15*time.Hour)), "the next UTC day starts afresh")
}

func TestAutoFixRunner_NoUsageLineIsDegradation(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantRun bool // the child's own failure is reported too
	}{
		{name: "clean exit", body: `echo "pull request opened"; exit 0`},
		{name: "usage prefix mid-line", body: `echo "agent wrote atcr-auto-fix-usage: tokens_in=1 tokens_out=1"; exit 0`},
		{name: "malformed usage line", body: `echo "atcr-auto-fix-usage: tokens_in=many tokens_out=1"; exit 0`},
		{name: "usage unavailable", body: `echo "auto-fix: token usage unavailable: open sources/pool/summary.json: no such file or directory"; exit 0`},
		{name: "failed child", body: `echo "auto-fix: refused" >&2; exit 3`, wantRun: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAutoFixFixture(t)
			t.Setenv(testPushTokenEnv, testPushToken)
			stub := newAutoFixStub(t, tc.body)
			logs := &logLines{}
			r, state := newCappedRunner(t, f, stub, logs, 1000)

			err := r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"})
			require.Error(t, err, "a child with no usage line passed")
			assert.ErrorIs(t, err, ErrAutoFixNoUsage)
			assert.NotErrorIs(t, err, ErrAutoFixJobTokenCap)
			assert.Contains(t, err.Error(), "acme/widget#7")
			if tc.wantRun {
				assert.Contains(t, err.Error(), "exit status 3")
			}
			assert.Equal(t, 0, state.Tokens(usageNow))
			assertNoToken(t, logs, err)
			assertNothingLeft(t, f)
		})
	}
}

// TestAutoFixRunner_FailedChildUsageIsCharged covers a child that fails after
// the review spent its tokens: the spend is charged and the failure returned.
func TestAutoFixRunner_FailedChildUsageIsCharged(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, fmt.Sprintf("echo 'auto-fix: validate failed' >&2; echo %q; exit 3", usageLine(40, 2)))
	r, state := newCappedRunner(t, f, stub, &logLines{}, 1000)

	err := r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit status 3")
	assert.NotErrorIs(t, err, ErrAutoFixNoUsage)
	assert.NotErrorIs(t, err, ErrAutoFixJobTokenCap)
	assert.Equal(t, 42, state.Tokens(usageNow))
}

// TestAutoFixRunner_LastUsageLineCounts covers a child whose output carries an
// earlier usage-shaped line: only the last, which T1 prints at the very end,
// is charged.
func TestAutoFixRunner_LastUsageLineCounts(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, fmt.Sprintf("echo %q; echo working; printf '%%s' %q; exit 0", usageLine(1, 1), usageLine(30, 5)))
	r, state := newCappedRunner(t, f, stub, &logLines{}, 1000)

	require.NoError(t, r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"}))
	assert.Equal(t, 35, state.Tokens(usageNow))
}

// TestAutoFixRunner_LastValidUsageLineCounts pins the charging rule of row
// abcbab6750be9006: the last *valid* usage line the child prints is the one
// charged, so an unparseable line printed after it does not erase the spend.
func TestAutoFixRunner_LastValidUsageLineCounts(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, fmt.Sprintf(
		"echo %q; echo 'atcr-auto-fix-usage: tokens_in=many tokens_out=1'; echo %q; exit 0",
		usageLine(40, 2), "pull request opened"))
	r, state := newCappedRunner(t, f, stub, &logLines{}, 1000)

	require.NoError(t, r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"}))
	assert.Equal(t, 42, state.Tokens(usageNow), "an invalid trailing line must not uncharge the last valid one")
}

// TestAutoFixRunner_ChildReportedUsageCanBeUnderstated pins the accepted risk of
// row abcbab6750be9006: the usage line is untrusted, child-reported input, so
// code in the checkout (which runs with the runner's privileges) can print a
// lower line after the real one and have the lower amount charged. The token
// caps are an accounting guard, not a security boundary. If this ever becomes a
// runner-side meter this test is expected to change, deliberately.
func TestAutoFixRunner_ChildReportedUsageCanBeUnderstated(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	// The real spend is 1100, over the 1000 cap; a later hostile line claims 1.
	stub := newAutoFixStub(t, fmt.Sprintf("echo %q; echo %q; exit 0", usageLine(800, 300), usageLine(1, 0)))
	r, state := newCappedRunner(t, f, stub, &logLines{}, 1000)

	require.NoError(t, r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"}),
		"the understating line hides the over-cap spend, as accepted")
	assert.Equal(t, 1, state.Tokens(usageNow))
}

// TestAutoFixRunner_JobCapWithoutState covers a per-job cap with no state to
// charge: the over-cap error is still returned.
func TestAutoFixRunner_JobCapWithoutState(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, fmt.Sprintf("echo %q; exit 0", usageLine(10, 1)))
	r := newAutoFixRunner(f, stub, &logLines{})
	r.JobTokenCap = 10

	assert.ErrorIs(t, r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"}), ErrAutoFixJobTokenCap)
}

// TestAutoFixRunner_ChargeFailureIsReported covers a state whose write fails:
// the job does not pass silently uncharged.
func TestAutoFixRunner_ChargeFailureIsReported(t *testing.T) {
	f := newAutoFixFixture(t)
	t.Setenv(testPushTokenEnv, testPushToken)
	stub := newAutoFixStub(t, fmt.Sprintf("echo %q; exit 0", usageLine(10, 1)))
	r, state := newCappedRunner(t, f, stub, &logLines{}, 0)
	require.NoError(t, os.Mkdir(state.path, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(state.path, "x"), nil, 0o600))

	err := r.Run(context.Background(), AutoFixTarget{Repo: "acme/widget", Number: 7, Base: "feature/login"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "acme/widget#7")
	assert.Contains(t, err.Error(), "11 tokens")
}

func TestParseAutoFixUsage(t *testing.T) {
	cases := []struct {
		line    string
		in, out int
		ok      bool
	}{
		{line: usageLine(2000, 345), in: 2000, out: 345, ok: true},
		{line: usageLine(0, 0), ok: true},
		{line: "atcr-auto-fix-usage: tokens_out=5 tokens_in=7", in: 7, out: 5, ok: true},
		{line: "atcr-auto-fix-usage: tokens_in=7", ok: false},
		{line: "atcr-auto-fix-usage: tokens_in=-1 tokens_out=5", ok: false},
		{line: "atcr-auto-fix-usage: tokens_in=1 tokens_out=99999999999999999999999", ok: false},
		{line: "atcr-auto-fix-usage: tokens_in=1 tokens_in=2 tokens_out=3", ok: false},
		{line: " atcr-auto-fix-usage: tokens_in=1 tokens_out=1", ok: false},
		{line: "pull request opened", ok: false},
	}
	for _, tc := range cases {
		in, out, ok := parseAutoFixUsage(tc.line)
		assert.Equal(t, tc.ok, ok, tc.line)
		if tc.ok {
			assert.Equal(t, tc.in, in, tc.line)
			assert.Equal(t, tc.out, out, tc.line)
		}
	}
}
