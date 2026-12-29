package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/fanout"
)

// lockedCallObserver records model invocations under a lock, since the fan-out
// reports calls from several goroutines.
type lockedCallObserver struct {
	mu  sync.Mutex
	got []ModelInvocation
}

func (o *lockedCallObserver) OnModelInvocation(_ context.Context, mi ModelInvocation) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.got = append(o.got, mi)
}

func (o *lockedCallObserver) calls() []ModelInvocation {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]ModelInvocation(nil), o.got...)
}

// execWithCallObserver runs the command tree with obs attached the way
// MainWithHooks attaches it, returning the exit code and combined output.
func execWithCallObserver(t *testing.T, obs ModelInvocationObserver, args ...string) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	root := NewRootCmd()
	root.SetArgs(args)
	root.SetOut(&buf)
	root.SetErr(&buf)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := root.ExecuteContext(withHooks(ctx, Hooks{ModelInvocation: obs}, &buf))
	out := buf.String()
	if err != nil {
		out += err.Error()
	}
	return exitCode(err), out
}

// TestReviewDirStamp_Review drives the real review command: the folder reaches
// the model call, not only the source text of the stamp.
func TestReviewDirStamp_Review(t *testing.T) {
	for _, tc := range []struct {
		name      string
		outputDir bool
	}{
		{name: "default folder"},
		{name: "output-dir", outputDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			t.Setenv(testReviewKeyEnv, "secret")
			initGitRepoWithChange(t)
			srv := liveMockProvider(t)
			liveReviewConfig(t, srv.URL, "bruce")

			args := []string{"review", "--base", "HEAD^"}
			out := filepath.Join(t.TempDir(), "custom-out")
			if tc.outputDir {
				args = append(args, "--output-dir", out)
			}
			obs := &lockedCallObserver{}
			code, output := execWithCallObserver(t, obs, args...)
			require.Equal(t, 0, code, output)

			got := obs.calls()
			require.Len(t, got, 1)
			require.Equal(t, "review", got[0].Stage)
			require.NotEmpty(t, got[0].RunID)
			want := filepath.Join(fanout.ReviewsRoot("."), got[0].RunID)
			if tc.outputDir {
				want = out
				require.NotEqual(t, filepath.Base(out), got[0].RunID, "the id stays the derived one under --output-dir")
			}
			require.Equal(t, want, got[0].ReviewDir)
			require.FileExists(t, filepath.Join(got[0].ReviewDir, "manifest.json"))
		})
	}
}

// TestReviewDirStamp_Resume covers a resume by id and a resume of a review that
// lives outside .atcr/reviews, as one written with --output-dir does.
func TestReviewDirStamp_Resume(t *testing.T) {
	for _, tc := range []struct {
		name      string
		outputDir bool
	}{
		{name: "default folder"},
		{name: "output-dir", outputDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			t.Setenv(testReviewKeyEnv, "secret")
			initGitRepoWithChange(t)
			srv := liveMockProvider(t)
			liveReviewConfig(t, srv.URL, "bruce", "robin")
			dir := writeResumeReviewFixture(t, "2026-06-18_demo", gitRevParse(t, "HEAD^"), gitRevParse(t, "HEAD"),
				[]string{"bruce", "robin"}, []string{"bruce"})
			anchor := "latest"
			if tc.outputDir {
				out := filepath.Join(t.TempDir(), "custom-out")
				require.NoError(t, os.Rename(dir, out))
				dir, anchor = out, out
			}

			obs := &lockedCallObserver{}
			code, output := execWithCallObserver(t, obs, "review", "--resume", anchor, "--base", "HEAD^")
			require.Equal(t, 0, code, output)

			got := obs.calls()
			require.Len(t, got, 1, "only the pending agent runs")
			require.Equal(t, "resume", got[0].Stage)
			require.Equal(t, dir, got[0].ReviewDir)
		})
	}
}

// TestReviewDirStamp_Webhook runs the reviewer `atcr webhook` uses, with the
// checkout and the operator's project apart: the folder is under the project.
func TestReviewDirStamp_Webhook(t *testing.T) {
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	srv := liveMockProvider(t)
	liveReviewConfig(t, srv.URL, "bruce")
	root := requireTempWorkdir(t)

	checkout := t.TempDir()
	run := func(args ...string) { runFixtureGit(t, checkout, args...) }
	file := filepath.Join(checkout, "a.txt")
	run("init", "-q")
	require.NoError(t, os.WriteFile(file, []byte("one\n"), 0o644))
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	run("branch", "-M", "main")
	run("checkout", "-q", "-b", "feat")
	require.NoError(t, os.WriteFile(file, []byte("one\ntwo\n"), 0o644))
	run("commit", "-q", "-a", "-m", "second")

	obs := &lockedCallObserver{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	base := withHooks(ctx, Hooks{ModelInvocation: obs}, &bytes.Buffer{})
	_, err := newWebhookReviewer(base, root)(ctx, checkout)
	require.NoError(t, err)

	got := obs.calls()
	require.Len(t, got, 1)
	require.Equal(t, "review", got[0].Stage)
	require.NotEmpty(t, got[0].RunID)
	require.Equal(t, filepath.Join(fanout.ReviewsRoot(root), got[0].RunID), got[0].ReviewDir)
	require.FileExists(t, filepath.Join(got[0].ReviewDir, "manifest.json"))
}
