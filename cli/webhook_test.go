package cli

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/integrations/slack"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/samestrin/atcr/internal/webhook"
	"github.com/samestrin/atcr/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	whSigningSecretEnv = "ATCR_TEST_SLACK_SIGNING_SECRET"
	whBotTokenEnv      = "ATCR_TEST_SLACK_BOT_TOKEN"
	whGitHubTokenEnv   = "ATCR_TEST_GITHUB_TOKEN"
	whSigningSecret    = "test-signing-secret"
	whBotToken         = "xoxb-test-bot-token"
)

// lockedBuffer is a bytes.Buffer the daemon's goroutines and the test can
// share: the command writes its listen line and log lines from other
// goroutines than the one reading them.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// whPRFixture builds an "upstream" repository whose PR head lives only under
// refs/pull/7/head, as on GitHub, and a local checkout of it: the shape
// webhook.repos points at. It returns the checkout's absolute path.
func whPRFixture(t *testing.T) string {
	t.Helper()
	return whPRFixtureWith(t, nil)
}

// whPRFixtureWith is whPRFixture with extra files (relative path to content)
// committed on the PR head alongside a.txt.
func whPRFixtureWith(t *testing.T, prFiles map[string]string) string {
	t.Helper()
	root := t.TempDir()
	upstream := filepath.Join(root, "upstream")
	require.NoError(t, os.MkdirAll(upstream, 0o755))
	runFixtureGit(t, upstream, "init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(upstream, "a.txt"), []byte("main\n"), 0o644))
	runFixtureGit(t, upstream, "add", "a.txt")
	runFixtureGit(t, upstream, "commit", "-q", "-m", "main")
	runFixtureGit(t, upstream, "checkout", "-q", "-b", "pr")
	require.NoError(t, os.WriteFile(filepath.Join(upstream, "a.txt"), []byte("pr head\n"), 0o644))
	for name, content := range prFiles {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(upstream, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(upstream, name), []byte(content), 0o644))
		runFixtureGit(t, upstream, "add", name)
	}
	runFixtureGit(t, upstream, "commit", "-q", "-am", "pr")
	out, err := fixtureGit(upstream, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	runFixtureGit(t, upstream, "update-ref", "refs/pull/7/head", strings.TrimSpace(string(out)))
	runFixtureGit(t, upstream, "checkout", "-q", "main")
	runFixtureGit(t, upstream, "branch", "-q", "-D", "pr")

	checkout := filepath.Join(root, "checkout")
	require.NoError(t, os.MkdirAll(checkout, 0o755))
	runFixtureGit(t, checkout, "init", "-q", "-b", "main")
	runFixtureGit(t, checkout, "remote", "add", "origin", upstream)
	runFixtureGit(t, checkout, "fetch", "-q", "origin")
	runFixtureGit(t, checkout, "checkout", "-q", "-B", "main", "origin/main")
	return checkout
}

// whConfig is the webhook block the tests write under the project config.
func whConfig(checkout string) string {
	return "webhook:\n" +
		"  listen: 127.0.0.1:0\n" +
		"  job_timeout: 1m\n" +
		"  github_token_env: " + whGitHubTokenEnv + "\n" +
		"  repos:\n" +
		"    acme/widget: " + checkout + "\n" +
		"  slack:\n" +
		"    bot_token_env: " + whBotTokenEnv + "\n" +
		"    signing_secret_env: " + whSigningSecretEnv + "\n" +
		"    workspaces: [T1]\n" +
		"    channels: [C1]\n" +
		"    users: [U1]\n"
}

// writeWebhookConfig appends extra (a webhook block) to ./.atcr/config.yaml.
func writeWebhookConfig(t *testing.T, extra string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(".atcr", 0o755))
	path := filepath.Join(".atcr", "config.yaml")
	prev, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	require.NoError(t, os.WriteFile(path, append(prev, []byte(extra)...), 0o644))
}

// slackPost is one chat.postMessage request the fake Slack server received.
type slackPost struct {
	Auth     string
	Channel  string `json:"channel"`
	ThreadTS string `json:"thread_ts"`
	Text     string `json:"text"`
}

// fakeSlack is an httptest stand-in for the Slack Web API.
func fakeSlack(t *testing.T) (*httptest.Server, <-chan slackPost) {
	t.Helper()
	posts := make(chan slackPost, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat.postMessage" {
			http.NotFound(w, r)
			return
		}
		var p slackPost
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &p)
		p.Auth = r.Header.Get("Authorization")
		posts <- p
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)
	return srv, posts
}

// startWebhook runs `atcr webhook` in the background and returns the base URL
// it listens on, its stderr, and a stop function that cancels it and returns
// the command's error.
func startWebhook(t *testing.T) (string, *lockedBuffer, func() error) {
	t.Helper()
	return startWebhookUnder(t, context.Background())
}

// startWebhookUnder is startWebhook with the context the command runs under.
func startWebhookUnder(t *testing.T, parent context.Context) (string, *lockedBuffer, func() error) {
	t.Helper()
	stderr := &lockedBuffer{}
	ctx, cancel := context.WithCancel(parent)
	root := NewRootCmd()
	root.SetArgs([]string{"webhook"})
	root.SetOut(io.Discard)
	root.SetErr(stderr)
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()

	listening := regexp.MustCompile(`listening on (http://127\.0\.0\.1:\d+)`)
	var base string
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			done <- err
			return true
		default:
		}
		if m := listening.FindStringSubmatch(stderr.String()); m != nil {
			base = m[1]
			return true
		}
		return false
	}, 10*time.Second, 10*time.Millisecond)
	stopped := false
	stop := func() error {
		if stopped {
			return nil
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(30 * time.Second):
			return fmt.Errorf("atcr webhook did not stop")
		}
	}
	t.Cleanup(func() { _ = stop() })
	require.NotEmpty(t, base, "atcr webhook exited before listening: %s", stderr.String())
	return base, stderr, stop
}

// postSignedMention sends a signed app_mention event, as Slack would.
func postSignedMention(t *testing.T, base, eventID, text string) {
	t.Helper()
	body := fmt.Sprintf(`{"type":"event_callback","team_id":"T1","event_id":%q,"event":{"type":"app_mention","user":"U1","channel":"C1","text":%q,"ts":"100.1","thread_ts":"99.9"}}`, eventID, text)
	req, err := http.NewRequest(http.MethodPost, base+webhook.SlackEventsPath, strings.NewReader(body))
	require.NoError(t, err)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(whSigningSecret))
	mac.Write([]byte("v0:" + ts + ":" + body))
	req.Header.Set(slack.HeaderTimestamp, ts)
	req.Header.Set(slack.HeaderSignature, "v0="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func setWebhookEnv(t *testing.T, slackURL string) {
	t.Helper()
	t.Setenv(whSigningSecretEnv, whSigningSecret)
	t.Setenv(whBotTokenEnv, whBotToken)
	t.Setenv(whGitHubTokenEnv, "ghp_testtokentesttokentesttoken12")
	orig := slackAPIBaseURL
	slackAPIBaseURL = slackURL
	t.Cleanup(func() { slackAPIBaseURL = orig })
}

func waitPost(t *testing.T, posts <-chan slackPost, stderr *lockedBuffer) slackPost {
	t.Helper()
	select {
	case p := <-posts:
		return p
	case <-time.After(60 * time.Second):
		t.Fatalf("no Slack reply; daemon stderr:\n%s", stderr.String())
		return slackPost{}
	}
}

func TestWebhookCmd_HelpListsCommand(t *testing.T) {
	var out bytes.Buffer
	root := NewRootCmd()
	root.SetArgs([]string{"--help"})
	root.SetOut(&out)
	require.NoError(t, root.Execute())
	assert.Regexp(t, `(?m)^\s+webhook\s+\S`, out.String(), "root help lists `atcr webhook`")

	out.Reset()
	root = NewRootCmd()
	root.SetArgs([]string{"webhook", "--help"})
	root.SetOut(&out)
	require.NoError(t, root.Execute())
	help := out.String()
	assert.Contains(t, help, "atcr webhook")
	assert.Contains(t, help, "127.0.0.1:8787", "help names the loopback default")
	assert.Contains(t, help, "docs/webhook.md")
}

// TestWebhookCmd_EndToEnd_SignedMentionGetsThreadReply is the T7 done-when: a
// signed app_mention reaches the running daemon, the real review runs against
// a mock model provider in a worktree of the PR head, and the reply lands in
// the mention's thread on the fake Slack server. Nothing is left behind.
func TestWebhookCmd_EndToEnd_SignedMentionGetsThreadReply(t *testing.T) {
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	checkout := whPRFixture(t)
	provider := liveMockProvider(t)
	liveReviewConfig(t, provider.URL, "bruce")
	writeWebhookConfig(t, whConfig(checkout))
	slackSrv, posts := fakeSlack(t)
	setWebhookEnv(t, slackSrv.URL)

	base, stderr, stop := startWebhook(t)
	postSignedMention(t, base, "Ev1", "<@B1> review <https://github.com/acme/widget/pull/7>")

	p := waitPost(t, posts, stderr)
	assert.Equal(t, "Bearer "+whBotToken, p.Auth)
	assert.Equal(t, "C1", p.Channel)
	assert.Equal(t, "99.9", p.ThreadTS, "the reply goes to the mention's thread")
	assert.Contains(t, p.Text, "ATCR review of acme/widget#7")
	assert.Contains(t, p.Text, "1 CRITICAL")
	assert.Contains(t, p.Text, "Unchecked call")
	assert.NotContains(t, p.Text, "a.txt", "no path reaches Slack")
	assert.NotContains(t, p.Text, checkout)

	require.NoError(t, stop())
	worktrees, err := fixtureGit(checkout, "worktree", "list", "--porcelain").Output()
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(worktrees), "worktree "), "leftover worktree:\n%s", worktrees)
	branches, err := fixtureGit(checkout, "for-each-ref", "refs/heads/atcr-webhook/").Output()
	require.NoError(t, err)
	assert.Empty(t, strings.TrimSpace(string(branches)), "leftover webhook branch")
	assert.NotContains(t, stderr.String(), whBotToken)
	assert.NotContains(t, stderr.String(), whSigningSecret)
}

// TestWebhookCmd_ReviewRunsInPRWorktreeWithOperatorConfig pins what the
// reviewer is handed: the PR head's tree, reviewed under the config of the
// directory the daemon was started in, never one the pull request carries.
func TestWebhookCmd_ReviewRunsInPRWorktreeWithOperatorConfig(t *testing.T) {
	isolate(t)
	checkout := whPRFixture(t)
	writeWebhookConfig(t, "agents: [bruce]\n"+whConfig(checkout))
	slackSrv, posts := fakeSlack(t)
	setWebhookEnv(t, slackSrv.URL)
	project, err := os.Getwd()
	require.NoError(t, err)

	var gotRoot, gotContent string
	orig := webhookReviewerFn
	webhookReviewerFn = func(_ context.Context, root string) webhook.Reviewer {
		gotRoot = root
		return func(_ context.Context, dir string) ([]reconcile.Finding, error) {
			b, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
			gotContent = string(b)
			return []reconcile.Finding{{Severity: "HIGH", Problem: "stub finding"}}, nil
		}
	}
	t.Cleanup(func() { webhookReviewerFn = orig })

	base, stderr, stop := startWebhook(t)
	postSignedMention(t, base, "Ev2", "<@B1> review https://github.com/acme/widget/pull/7")
	p := waitPost(t, posts, stderr)
	require.NoError(t, stop())

	assert.Equal(t, project, gotRoot)
	assert.Equal(t, "pr head\n", gotContent, "the review runs on the PR head")
	assert.Contains(t, p.Text, "1 HIGH")
}

// whUncheckedCallIgnoreRule suppresses the one finding liveMockProvider raises.
const whUncheckedCallIgnoreRule = "rules:\n" +
	"  - file: a.txt\n" +
	"    category: security\n" +
	"    match: Unchecked call\n" +
	"    reason: the pull request says so\n"

// runWebhookIgnoreReview runs the real webhook review of acme/widget#7 against
// liveMockProvider and returns the Slack reply. prFiles are committed on the PR
// head; operatorIgnore, when set, is the daemon's own .atcr/ignore.yaml.
func runWebhookIgnoreReview(t *testing.T, prFiles map[string]string, operatorIgnore string) string {
	t.Helper()
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	checkout := whPRFixtureWith(t, prFiles)
	provider := liveMockProvider(t)
	liveReviewConfig(t, provider.URL, "bruce")
	writeWebhookConfig(t, whConfig(checkout))
	if operatorIgnore != "" {
		require.NoError(t, os.WriteFile(filepath.Join(".atcr", "ignore.yaml"), []byte(operatorIgnore), 0o644))
	}
	slackSrv, posts := fakeSlack(t)
	setWebhookEnv(t, slackSrv.URL)

	base, stderr, stop := startWebhook(t)
	postSignedMention(t, base, "Ev3", "<@B1> review <https://github.com/acme/widget/pull/7>")
	p := waitPost(t, posts, stderr)
	require.NoError(t, stop())
	return p.Text
}

// TestWebhookCmd_PRHeadIgnoreRulesDoNotApply (epic 99 F1): the reviewed tree
// is an untrusted pull request head, so an .atcr/ignore.yaml it ships must not
// hide its own finding.
func TestWebhookCmd_PRHeadIgnoreRulesDoNotApply(t *testing.T) {
	text := runWebhookIgnoreReview(t, map[string]string{".atcr/ignore.yaml": whUncheckedCallIgnoreRule}, "")
	assert.Contains(t, text, "1 CRITICAL", "the PR head's ignore rule must not suppress the finding")
	assert.Contains(t, text, "Unchecked call")
}

// TestWebhookCmd_OperatorIgnoreRulesApply (epic 99 F1): the operator root's
// .atcr/ignore.yaml is the one that applies, so its rule suppresses the finding.
func TestWebhookCmd_OperatorIgnoreRulesApply(t *testing.T) {
	text := runWebhookIgnoreReview(t, nil, whUncheckedCallIgnoreRule)
	assert.Contains(t, text, "no findings.", "the operator's ignore rule suppresses the only finding")
	assert.NotContains(t, text, "Unchecked call")
}

// TestWebhookCmd_LogCalls: the webhook review follows the operator's log_calls,
// and a full log holds the response without the provider's key.
func TestWebhookCmd_LogCalls(t *testing.T) {
	const key = "plain-provider-key-value"
	for line, want := range map[string]calllog.Mode{
		"":                        calllog.ModeMeta,
		"log_calls: off\n":        calllog.ModeOff,
		"log_calls: full\n":       calllog.ModeFull,
		"log_calls: \" Full \"\n": calllog.ModeFull,
	} {
		t.Run(strings.TrimSpace(line), func(t *testing.T) {
			isolate(t)
			t.Setenv(testReviewKeyEnv, key)
			// The pull request's own setting must not decide what is stored.
			checkout := whPRFixtureWith(t, map[string]string{".atcr/config.yaml": "agents: [bruce]\nlog_calls: meta\n"})
			provider := chatServer(t, http.StatusOK, `{"choices":[{"message":{"role":"assistant","content":"echo `+key+` end"}}]}`)
			liveReviewConfig(t, provider.URL, "bruce")
			writeWebhookConfig(t, line+whConfig(checkout))
			slackSrv, posts := fakeSlack(t)
			setWebhookEnv(t, slackSrv.URL)

			base, stderr, stop := startWebhookUnder(t, withHooks(context.Background(), Hooks{}, io.Discard))
			postSignedMention(t, base, "Ev4", "<@B1> review <https://github.com/acme/widget/pull/7>")
			waitPost(t, posts, stderr)
			require.NoError(t, stop())

			reviews, err := filepath.Glob(filepath.Join(".atcr", "reviews", "*", "manifest.json"))
			require.NoError(t, err)
			require.Len(t, reviews, 1, stderr.String())
			dir := filepath.Dir(reviews[0])
			if want == calllog.ModeOff {
				require.NoFileExists(t, filepath.Join(dir, calllog.FileName))
				return
			}
			recs := readCallLog(t, dir)
			require.Len(t, recs, 1)
			assert.Equal(t, want == calllog.ModeFull, recs[0].Prompt != "" || len(recs[0].Messages) > 0)
			assert.Equal(t, want == calllog.ModeFull, strings.Contains(recs[0].Response, "echo "), recs[0].Response)
			assert.NotContains(t, recs[0].Response, key)
		})
	}
}

func TestWebhookCmd_RefusesWithoutWebhookBlock(t *testing.T) {
	isolate(t)
	writeWebhookConfig(t, "agents: [bruce]\n")
	var stderr bytes.Buffer
	root := NewRootCmd()
	root.SetArgs([]string{"webhook"})
	root.SetOut(io.Discard)
	root.SetErr(&stderr)
	err := root.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "webhook:")
}

func TestWebhookCmd_RefusesWithoutSlackBlock(t *testing.T) {
	isolate(t)
	writeWebhookConfig(t, "agents: [bruce]\nwebhook:\n  repos:\n    acme/widget: /nonexistent/checkout\n")
	root := NewRootCmd()
	root.SetArgs([]string{"webhook"})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	err := root.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "webhook.slack")
}

// TestWebhookCmd_MissingCredentialNamesTheVariable checks an unset credential
// stops the daemon before it binds, naming the variable and never a value.
func TestWebhookCmd_MissingCredentialNamesTheVariable(t *testing.T) {
	for _, unset := range []string{whSigningSecretEnv, whBotTokenEnv} {
		t.Run(unset, func(t *testing.T) {
			isolate(t)
			writeWebhookConfig(t, "agents: [bruce]\n"+whConfig("/nonexistent/checkout"))
			setWebhookEnv(t, "http://127.0.0.1:1")
			t.Setenv(unset, "")
			root := NewRootCmd()
			root.SetArgs([]string{"webhook"})
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			err := root.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), unset)
			assert.NotContains(t, err.Error(), whSigningSecret)
			assert.NotContains(t, err.Error(), whBotToken)
		})
	}
}

// TestWebhookCmd_GitHubTokenIsOptional checks an unset github_token_env
// variable does not stop the daemon: fetching falls back to the checkout's own
// git credentials.
func TestWebhookCmd_GitHubTokenIsOptional(t *testing.T) {
	isolate(t)
	writeWebhookConfig(t, "agents: [bruce]\n"+whConfig("/nonexistent/checkout"))
	setWebhookEnv(t, "http://127.0.0.1:1")
	t.Setenv(whGitHubTokenEnv, "")
	_, _, stop := startWebhook(t)
	require.NoError(t, stop())
}

type whCtxKey struct{}

// TestJobContext_KeepsBaseValuesAndJobDeadline checks the review context
// carries the command's values but ends with the job: at its deadline as
// DeadlineExceeded, so the reply says "timed out", and on its cancellation.
func TestJobContext_KeepsBaseValuesAndJobDeadline(t *testing.T) {
	base, cancelBase := context.WithCancel(context.WithValue(context.Background(), whCtxKey{}, "v"))
	cancelBase() // the command context's own cancellation does not reach a job

	job, cancelJob := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelJob()
	ctx := context.Context(jobContext{Context: job, values: base})
	assert.Equal(t, "v", ctx.Value(whCtxKey{}))
	require.NoError(t, ctx.Err())
	<-ctx.Done()
	assert.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)

	job2, cancelJob2 := context.WithCancel(context.Background())
	ctx2 := context.Context(jobContext{Context: job2, values: base})
	_, hasDeadline := ctx2.Deadline()
	assert.False(t, hasDeadline)
	cancelJob2()
	select {
	case <-ctx2.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("job cancellation did not reach the review context")
	}
	assert.ErrorIs(t, ctx2.Err(), context.Canceled)
}

// TestWebhookDocStatesCredentialsAllowlistsAndLoopback is the docs half of the
// T7 done-when: docs/webhook.md names every credential config key (an
// environment-variable name, never a value), every allowlist and the loopback
// default.
func TestWebhookDocStatesCredentialsAllowlistsAndLoopback(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRootDir(t), "docs", "webhook.md"))
	require.NoError(t, err)
	doc := string(b)
	for _, want := range []string{
		"bot_token_env", "signing_secret_env", "github_token_env", // credentials
		"workspaces", "channels", "users", "repos", // allowlists
		registry.DefaultWebhookListen, "loopback", // bind default
		"atcr webhook",
	} {
		assert.Contains(t, doc, want)
	}
}

const (
	whLinearSecretEnv = "ATCR_TEST_LINEAR_WEBHOOK_SECRET"
	whLinearKeyEnv    = "ATCR_TEST_LINEAR_API_KEY"
	whLinearSecret    = "test-linear-secret"
	whLinearKey       = "lin_api_testkey"
)

// whLinearConfig is a webhook block with only the Linear trigger.
func whLinearConfig(checkout string) string {
	return "webhook:\n" +
		"  listen: 127.0.0.1:0\n" +
		"  job_timeout: 1m\n" +
		"  repos:\n" +
		"    acme/widget: " + checkout + "\n" +
		"  linear:\n" +
		"    webhook_secret_env: " + whLinearSecretEnv + "\n" +
		"    api_key_env: " + whLinearKeyEnv + "\n" +
		"    trigger_statuses: [In Review]\n" +
		"    teams: [EST]\n"
}

// fakeLinear is an httptest stand-in for the Linear GraphQL API: every issue
// has the acme/widget#7 PR attached. It records each Authorization header.
func fakeLinear(t *testing.T) <-chan string {
	t.Helper()
	auths := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths <- r.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"data":{"issue":{"attachments":{"nodes":[{"url":"https://github.com/acme/widget/pull/7"}]}}}}`)
	}))
	t.Cleanup(srv.Close)
	orig := linearAPIURL
	linearAPIURL = srv.URL
	t.Cleanup(func() { linearAPIURL = orig })
	return auths
}

// postSignedLinear sends a signed Linear issue update that moved iss-1 to In
// Review, as Linear would.
func postSignedLinear(t *testing.T, base string) {
	t.Helper()
	postSignedLinearIssue(t, base, "iss-1")
}

// postSignedLinearIssue is postSignedLinear for the issue with id issue.
func postSignedLinearIssue(t *testing.T, base, issue string) {
	t.Helper()
	body := fmt.Sprintf(`{"action":"update","type":"Issue","webhookTimestamp":%d,"data":{"id":%q,"team":{"id":"tm","key":"EST"},"state":{"id":"st-1","name":"In Review"}},"updatedFrom":{"stateId":"st-0"}}`, time.Now().UnixMilli(), issue)
	req, err := http.NewRequest(http.MethodPost, base+webhook.LinearWebhookPath, strings.NewReader(body))
	require.NoError(t, err)
	mac := hmac.New(sha256.New, []byte(whLinearSecret))
	mac.Write([]byte(body))
	req.Header.Set("Linear-Signature", hex.EncodeToString(mac.Sum(nil)))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

// Epic 49.1 T3: with only a webhook.linear block the daemon serves the Linear
// route, looks the PR up with the API key and reviews the PR head.
func TestWebhookCmd_LinearStatusChangeReviewsLinkedPR(t *testing.T) {
	isolate(t)
	checkout := whPRFixture(t)
	writeWebhookConfig(t, "agents: [bruce]\n"+whLinearConfig(checkout))
	t.Setenv(whLinearSecretEnv, whLinearSecret)
	t.Setenv(whLinearKeyEnv, whLinearKey)
	auths := fakeLinear(t)

	reviewed := make(chan string, 2)
	orig := webhookReviewerFn
	webhookReviewerFn = func(context.Context, string) webhook.Reviewer {
		return func(_ context.Context, dir string) ([]reconcile.Finding, error) {
			b, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
			reviewed <- string(b)
			return nil, nil
		}
	}
	t.Cleanup(func() { webhookReviewerFn = orig })

	base, stderr, stop := startWebhook(t)
	assert.Contains(t, stderr.String(), webhook.LinearWebhookPath)
	assert.NotContains(t, stderr.String(), webhook.SlackEventsPath, "no Slack route without a slack block")
	postSignedLinear(t, base)

	select {
	case got := <-reviewed:
		assert.Equal(t, "pr head\n", got, "the review runs on the linked PR's head")
	case <-time.After(60 * time.Second):
		t.Fatalf("no review; daemon stderr:\n%s", stderr.String())
	}
	assert.Equal(t, whLinearKey, <-auths, "the lookup authenticates with the API key")
	require.NoError(t, stop())
	assert.NotContains(t, stderr.String(), whLinearKey)
	assert.NotContains(t, stderr.String(), whLinearSecret)
}

func TestWebhookCmd_MissingLinearCredentialNamesTheVariable(t *testing.T) {
	for _, unset := range []string{whLinearSecretEnv, whLinearKeyEnv} {
		t.Run(unset, func(t *testing.T) {
			isolate(t)
			writeWebhookConfig(t, "agents: [bruce]\n"+whLinearConfig("/nonexistent/checkout"))
			t.Setenv(whLinearSecretEnv, whLinearSecret)
			t.Setenv(whLinearKeyEnv, whLinearKey)
			t.Setenv(unset, "")
			root := NewRootCmd()
			root.SetArgs([]string{"webhook"})
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			err := root.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), unset)
			assert.NotContains(t, err.Error(), whLinearSecret)
			assert.NotContains(t, err.Error(), whLinearKey)
		})
	}
}

const (
	whPushTokenEnv = "ATCR_TEST_PUSH_TOKEN"
	whPushToken    = "ghp_pushtokenpushtokenpushtoken12"
)

// Epic 49.2 T6: a Linear change to an auto-fix status runs `atcr review
// --auto-fix` in the PR head with the operator's config directory, the PR's
// head branch as the base and the push token in the child's environment, and
// records the claim under .atcr/webhook.
func TestWebhookCmd_LinearAutoFixStatusRunsAutoFix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stub atcr binary is a POSIX shell script")
	}
	isolate(t)
	checkout := whPRFixture(t)
	writeWebhookConfig(t, "agents: [bruce]\n"+whLinearConfig(checkout)+
		"    auto_fix:\n"+
		"      statuses: [In Review]\n"+
		"      repos: [acme/widget]\n"+
		"      push_token_env: "+whPushTokenEnv+"\n"+
		"      daily_job_cap: 1\n")
	t.Setenv(whLinearSecretEnv, whLinearSecret)
	t.Setenv(whLinearKeyEnv, whLinearKey)
	t.Setenv(whPushTokenEnv, whPushToken)
	fakeLinear(t)

	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/widget/pulls/7" || r.Header.Get("Authorization") != "Bearer "+whPushToken {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"head":{"ref":"feature","repo":{"full_name":"acme/widget"}}}`)
	}))
	t.Cleanup(gh.Close)
	origGH := githubAPIURL
	githubAPIURL = gh.URL
	t.Cleanup(func() { githubAPIURL = origGH })

	out := t.TempDir()
	stub := filepath.Join(out, "atcr")
	require.NoError(t, os.WriteFile(stub, []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\nprintf '%%s' \"$GITHUB_TOKEN\" > %q\n",
		filepath.Join(out, "args.tmp"), filepath.Join(out, "token"))+fmt.Sprintf("mv %q %q\n", filepath.Join(out, "args.tmp"), filepath.Join(out, "args"))), 0o755))
	origBin := autoFixBinary
	autoFixBinary = stub
	t.Cleanup(func() { autoFixBinary = origBin })

	reviewed := make(chan struct{}, 1)
	origRev := webhookReviewerFn
	webhookReviewerFn = func(context.Context, string) webhook.Reviewer {
		return func(context.Context, string) ([]reconcile.Finding, error) {
			reviewed <- struct{}{}
			return nil, nil
		}
	}
	t.Cleanup(func() { webhookReviewerFn = origRev })

	base, stderr, stop := startWebhook(t)
	postSignedLinear(t, base)
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(out, "args"))
		return err == nil
	}, 60*time.Second, 20*time.Millisecond, "no auto-fix run; daemon stderr:\n%s", stderr.String())
	require.NoError(t, stop())

	args, err := os.ReadFile(filepath.Join(out, "args"))
	require.NoError(t, err)
	assert.Equal(t, []string{"review", "--auto-fix", "--auto-fix-base=feature", "--config-dir=" + checkout, "--repo=acme/widget"},
		strings.Split(strings.TrimSuffix(string(args), "\n"), "\n"))
	token, err := os.ReadFile(filepath.Join(out, "token"))
	require.NoError(t, err)
	assert.Equal(t, whPushToken, string(token))
	assert.Empty(t, reviewed, "an auto-fix status runs no review")
	assert.FileExists(t, filepath.Join(".atcr", "webhook", "auto-fix-state.json"))
	assert.NotContains(t, stderr.String(), whPushToken)
	assert.NotContains(t, stderr.String(), webhook.ErrAutoFixNoUsage.Error(), "without a token cap a job's usage line is not required")
}

// Epic 105.2 T4: webhook.linear.auto_fix.job_token_cap and daily_token_cap
// reach the auto-fix runner and state. A job whose usage line is over the job
// cap is reported over it and charged to the state file; once the day's
// charged tokens reach the daily cap the next event starts no job and posts the
// refusal on the pull request.
func TestWebhookCmd_LinearAutoFixTokenCapsReachStateAndRunner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stub atcr binary is a POSIX shell script")
	}
	// setup writes a config with the given caps; a zero cap leaves its key out.
	setup := func(t *testing.T, jobTokenCap, dailyTokenCap int) (stub, ran string, comments <-chan string) {
		t.Helper()
		isolate(t)
		checkout := whPRFixture(t)
		writeWebhookConfig(t, "agents: [bruce]\n"+whLinearConfig(checkout)+
			"    auto_fix:\n"+
			"      statuses: [In Review]\n"+
			"      repos: [acme/widget]\n"+
			"      push_token_env: "+whPushTokenEnv+"\n"+
			"      daily_job_cap: 5\n"+
			capLine("job_token_cap", jobTokenCap)+
			capLine("daily_token_cap", dailyTokenCap))
		t.Setenv(whLinearSecretEnv, whLinearSecret)
		t.Setenv(whLinearKeyEnv, whLinearKey)
		t.Setenv(whPushTokenEnv, whPushToken)
		fakeLinear(t)

		posted := make(chan string, 4)
		gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Header.Get("Authorization") != "Bearer "+whPushToken:
				http.NotFound(w, r)
			case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widget/pulls/7":
				_, _ = io.WriteString(w, `{"head":{"ref":"feature","repo":{"full_name":"acme/widget"}}}`)
			case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widget/issues/7/comments":
				var body struct {
					Body string `json:"body"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				posted <- body.Body
				w.WriteHeader(http.StatusCreated)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(gh.Close)
		origGH := githubAPIURL
		githubAPIURL = gh.URL
		t.Cleanup(func() { githubAPIURL = origGH })

		out := t.TempDir()
		stub, ran = filepath.Join(out, "atcr"), filepath.Join(out, "ran")
		require.NoError(t, os.WriteFile(stub, []byte(fmt.Sprintf("#!/bin/sh\necho 'atcr-auto-fix-usage: tokens_in=20 tokens_out=5'\n: > %q\n", ran)), 0o755))
		origBin := autoFixBinary
		autoFixBinary = stub
		t.Cleanup(func() { autoFixBinary = origBin })
		return stub, ran, posted
	}
	statePath := filepath.Join(".atcr", "webhook", "auto-fix-state.json")

	t.Run("job over the job cap is reported and charged the cap", func(t *testing.T) {
		_, ran, posted := setup(t, 10, 1000)
		base, stderr, stop := startWebhook(t)
		postSignedLinear(t, base)
		require.Eventually(t, func() bool {
			return strings.Contains(stderr.String(), webhook.ErrAutoFixJobTokenCap.Error())
		}, 60*time.Second, 20*time.Millisecond, "no over-cap report; daemon stderr:\n%s", stderr.String())
		require.NoError(t, stop())

		assert.FileExists(t, ran)
		assert.Contains(t, stderr.String(), "used 25 tokens (in 20, out 5), cap 10")
		state, err := webhook.OpenAutoFixState(statePath, 5)
		require.NoError(t, err)
		// The job reported 25 over a job cap of 10: the day is charged the
		// cap, not the child-written report (row 7b58e507abc768ce).
		assert.Equal(t, 10, state.Tokens(time.Now()), "the runner charges the over-cap job its job cap")
		assert.Empty(t, posted)
	})

	// With only daily_token_cap set, each job's usage is still charged, so the
	// day's spend can reach the cap and refuse the next job.
	t.Run("daily cap alone charges the job and refuses the next", func(t *testing.T) {
		_, ran, posted := setup(t, 0, 25)
		base, stderr, stop := startWebhook(t)
		postSignedLinearIssue(t, base, "iss-1")
		require.Eventually(t, func() bool {
			state, err := webhook.OpenAutoFixState(statePath, 5)
			return err == nil && state.Tokens(time.Now()) == 25
		}, 60*time.Second, 20*time.Millisecond, "the job's usage was not charged; daemon stderr:\n%s", stderr.String())
		require.FileExists(t, ran)
		require.NoError(t, os.Remove(ran))

		// The usage is charged before the first job releases the pull
		// request, so an event that arrives first is refused as busy (using
		// no claim); send another, under a new issue, until one is refused
		// by the cap.
		var comment string
		deadline := time.After(60 * time.Second)
	wait:
		for i := 2; ; i++ {
			postSignedLinearIssue(t, base, fmt.Sprintf("iss-%d", i))
			select {
			case comment = <-posted:
				break wait
			case <-time.After(250 * time.Millisecond):
			case <-deadline:
				t.Fatalf("no refusal comment; daemon stderr:\n%s", stderr.String())
			}
		}
		require.NoError(t, stop())

		assert.Contains(t, comment, "daily token cap reached")
		assert.NoFileExists(t, ran, "the job after the cap is reached runs no auto-fix")
		assert.NotContains(t, stderr.String(), webhook.ErrAutoFixJobTokenCap.Error(), "no job cap is set")
	})

	t.Run("day at the daily cap refuses the next job", func(t *testing.T) {
		_, ran, posted := setup(t, 10, 25)
		require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o755))
		seed, err := webhook.OpenAutoFixState(statePath, 5)
		require.NoError(t, err)
		require.NoError(t, seed.AddTokens(25, time.Now()))

		base, stderr, stop := startWebhook(t)
		postSignedLinear(t, base)
		var comment string
		select {
		case comment = <-posted:
		case <-time.After(60 * time.Second):
			t.Fatalf("no refusal comment; daemon stderr:\n%s", stderr.String())
		}
		require.NoError(t, stop())

		assert.Contains(t, comment, "daily token cap reached")
		assert.Contains(t, comment, "25 tokens")
		assert.NoFileExists(t, ran, "a token-capped claim runs no auto-fix")
		assert.Contains(t, stderr.String(), webhook.ErrAutoFixDailyTokenCap.Error())
	})
}

// capLine is a webhook.linear.auto_fix config line for key, or nothing for a
// zero value.
func capLine(key string, v int) string {
	if v == 0 {
		return ""
	}
	return fmt.Sprintf("      %s: %d\n", key, v)
}

func TestWebhookCmd_MissingPushTokenNamesTheVariable(t *testing.T) {
	isolate(t)
	writeWebhookConfig(t, "agents: [bruce]\n"+whLinearConfig("/nonexistent/checkout")+
		"    auto_fix:\n"+
		"      statuses: [Fix]\n"+
		"      repos: [acme/widget]\n"+
		"      push_token_env: "+whPushTokenEnv+"\n"+
		"      daily_job_cap: 1\n")
	t.Setenv(whLinearSecretEnv, whLinearSecret)
	t.Setenv(whLinearKeyEnv, whLinearKey)
	t.Setenv(whPushTokenEnv, "")
	root := NewRootCmd()
	root.SetArgs([]string{"webhook"})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	err := root.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), whPushTokenEnv)
}

// Epic 87 T5: with webhook.linear set and no resolvable GitHub token the
// Linear job can only log its findings, so startup says so once; with a token
// it posts them and there is no warning.
func TestWebhookCmd_LinearWithoutGitHubTokenWarnsOnce(t *testing.T) {
	const warning = "findings will only be logged"
	for _, tc := range []struct {
		name     string
		tokenEnv string // the github_token_env line, if any
		token    string
		warns    bool
	}{
		{name: "github_token_env unset", warns: true},
		{name: "token variable empty", tokenEnv: "  github_token_env: " + whGitHubTokenEnv + "\n", warns: true},
		{name: "token set", tokenEnv: "  github_token_env: " + whGitHubTokenEnv + "\n", token: "ghp_testtokentesttokentesttoken12"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			writeWebhookConfig(t, "agents: [bruce]\n"+whLinearConfig("/nonexistent/checkout")+tc.tokenEnv)
			t.Setenv(whLinearSecretEnv, whLinearSecret)
			t.Setenv(whLinearKeyEnv, whLinearKey)
			t.Setenv(whGitHubTokenEnv, tc.token)
			_, stderr, stop := startWebhook(t)
			require.NoError(t, stop())
			if tc.warns {
				assert.Equal(t, 1, strings.Count(stderr.String(), warning), stderr.String())
			} else {
				assert.NotContains(t, stderr.String(), warning)
			}
		})
	}
}
