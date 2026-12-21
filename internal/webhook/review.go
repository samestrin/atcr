package webhook

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/samestrin/atcr/internal/integrations/slack"
	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/reconcile"
)

const (
	// maxReplyTitles is how many finding titles a reply lists; the rest are
	// counted, not shown.
	maxReplyTitles = 10
	// maxTitleRunes caps one finding title, ellipsis included.
	maxTitleRunes = 120
	// otherSeverity counts a finding whose severity is not a known level.
	otherSeverity = "OTHER"
)

// severityOrder is the order counts are shown in, most severe first.
var severityOrder = []string{"CRITICAL", "HIGH", "MEDIUM", "LOW", otherSeverity}

// tokenShapes matches Slack and GitHub token shapes the log redactor does not
// know, so a token a model quotes back cannot reach a thread.
var tokenShapes = regexp.MustCompile(`\b(?:xox[a-z]-[A-Za-z0-9-]+|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`)

// Reviewer runs a review of the working tree at dir and returns its findings.
// Only each finding's severity and the first line of its problem reach Slack.
type Reviewer func(ctx context.Context, dir string) ([]reconcile.Finding, error)

// ReplyPoster posts a thread reply; *slack.Poster is the real one.
type ReplyPoster interface {
	PostThreadReply(ctx context.Context, channel, threadTS, text string) error
}

// ReviewRunner turns an authorized `review <pr-url>` mention into a job that
// checks the pull request out (WithPRCheckout), reviews it there and replies
// in the mention's thread with severity counts and finding titles only: no
// path, secret or raw model text.
type ReviewRunner struct {
	// Repos maps an allowlisted `owner/repo` to its local checkout.
	Repos map[string]string
	// Allow is who may trigger a review, and on which repositories.
	Allow slack.Allowlist
	// Scratch holds the throwaway worktrees; empty is the system temp directory.
	Scratch string
	// Review runs the review in the worktree.
	Review Reviewer
	// Poster posts the reply. Its own timeout bounds the post.
	Poster ReplyPoster
	// Secrets are credential values (bot token, signing secret, GitHub token)
	// scrubbed from every title even when a model echoes one back.
	Secrets []string
	// Logf receives one line per refused mention.
	Logf func(format string, args ...any)
}

// Dispatch is a Server's Options.Dispatch: it authorizes and parses m and
// returns the review job for it. A refused mention is logged and gets no
// reply, so an unlisted caller learns nothing.
func (r *ReviewRunner) Dispatch(m *slack.AppMention) (Job, bool) {
	if r.Review == nil || r.Poster == nil {
		r.logf("webhook: slack event %s ignored: no reviewer or poster configured", eventID(m))
		return Job{}, false
	}
	cmd, err := slack.ParseReviewCommand(m, r.Allow)
	if err != nil {
		r.logf("webhook: slack event %s refused: %v", eventID(m), err)
		return Job{}, false
	}
	label := cmd.Repo + "#" + strconv.Itoa(cmd.Number)
	thread := m.ThreadTS
	if thread == "" {
		thread = m.TS
	}
	channel := m.Channel
	return Job{Key: label, Run: func(ctx context.Context) error {
		return r.run(ctx, label, cmd, channel, thread)
	}}, true
}

// run reviews the pull request and posts the reply. The reply is posted even
// when ctx is done, so a timed-out job still says so in the thread. The review
// error and the post error are both returned for the job runner to log.
func (r *ReviewRunner) run(ctx context.Context, label string, cmd slack.ReviewCommand, channel, thread string) error {
	var findings []reconcile.Finding
	var dir string
	err := WithPRCheckout(ctx, r.Repos, cmd.Repo, cmd.Number, r.Scratch, func(ctx context.Context, co *Checkout) error {
		dir = co.Dir
		fs, err := r.Review(ctx, co.Dir)
		findings = fs
		return err
	})

	var text string
	if err != nil {
		text = failureText(label, err, slackFormat)
	} else {
		text = summarize(label, findings, newScrubber(dir, r.Secrets), slackFormat)
	}
	if perr := r.Poster.PostThreadReply(context.WithoutCancel(ctx), channel, thread, text); perr != nil {
		err = errors.Join(err, fmt.Errorf("webhook: slack reply for %s: %w", label, perr))
	}
	return err
}

// failureText says that the review of label did not finish, and never why in
// any detail: the cause may carry a path or the model's own words.
func failureText(label string, err error, f replyFormat) string {
	head := f.heading(label)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return head + " timed out."
	case errors.Is(err, context.Canceled):
		return head + " was cancelled."
	}
	return head + " failed. The daemon log has the details."
}

// summarize builds the reply in format f: a count per severity, then up to
// maxReplyTitles titles, most severe first.
func summarize(label string, findings []reconcile.Finding, s *scrubber, f replyFormat) string {
	if s == nil {
		s = newScrubber("", nil)
	}
	head := f.heading(label)
	if len(findings) == 0 {
		return head + ": no findings."
	}

	type entry struct {
		sev   string
		title string
	}
	counts := map[string]int{}
	entries := make([]entry, 0, len(findings))
	for _, fd := range findings {
		sev := reconcile.NormalizeSeverity(fd.Severity)
		if _, known := reconcile.SeverityRank[sev]; !known {
			sev = otherSeverity
		}
		counts[sev]++
		entries = append(entries, entry{sev: sev, title: f.escapeTitle(s.plainTitle(fd.Problem))})
	}
	slices.SortStableFunc(entries, func(a, b entry) int {
		return cmp.Compare(reconcile.SeverityRank[b.sev], reconcile.SeverityRank[a.sev])
	})

	var parts []string
	for _, sev := range severityOrder {
		if n := counts[sev]; n > 0 {
			parts = append(parts, strconv.Itoa(n)+" "+sev)
		}
	}
	noun := "findings"
	if len(findings) == 1 {
		noun = "finding"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d %s (%s)", head, len(findings), noun, strings.Join(parts, ", "))
	for i, e := range entries {
		if i == maxReplyTitles {
			fmt.Fprintf(&b, "\n…and %d more not shown.", len(entries)-maxReplyTitles)
			break
		}
		fmt.Fprintf(&b, "\n• [%s] %s", e.sev, e.title)
	}
	return b.String()
}

// scrubber reduces a finding's problem text to a one-line title that carries
// no path and no secret.
type scrubber struct {
	root   string
	redact *log.Redactor
}

func newScrubber(root string, secrets []string) *scrubber {
	return &scrubber{root: root, redact: log.NewRedactor("", secrets...)}
}

// title returns plainTitle(problem) escaped for Slack.
func (s *scrubber) title(problem string) string { return slack.EscapeText(s.plainTitle(problem)) }

// plainTitle returns the first line of problem with secrets and token shapes
// redacted, every word that holds a path separator (a path or a URL) replaced
// by [path], and truncated to maxTitleRunes. It is not escaped for any target.
func (s *scrubber) plainTitle(problem string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(problem), "\n")
	if s.root != "" {
		line = strings.ReplaceAll(line, s.root, "[path]/")
	}
	line = s.redact.Redact(line)
	line = tokenShapes.ReplaceAllString(line, "[redacted]")
	words := strings.Fields(line)
	for i, w := range words {
		if strings.ContainsAny(w, `/\`) {
			words[i] = "[path]"
		}
	}
	line = strings.Join(words, " ")
	if line == "" {
		return "(untitled finding)"
	}
	if r := []rune(line); len(r) > maxTitleRunes {
		line = strings.TrimSpace(string(r[:maxTitleRunes-1])) + "…"
	}
	return line
}

// replyFormat is the markup of the target a summary is posted to. The label
// is trusted (the daemon built it from the allowlisted repo and PR number);
// a finding title is untrusted model output, so it gets the stricter escaper.
type replyFormat struct {
	bold        string              // the bold delimiter
	escapeLabel func(string) string // escapes the trusted review label
	escapeTitle func(string) string // escapes untrusted finding titles
}

// slackFormat is Slack mrkdwn, for a thread reply. Slack autolinks neither
// mentions nor issue references in escaped text, so one escaper serves both.
var slackFormat = replyFormat{bold: "*", escapeLabel: slack.EscapeText, escapeTitle: slack.EscapeText}

// githubFormat is GitHub markdown, for a PR comment.
var githubFormat = replyFormat{bold: "**", escapeLabel: githubEscape, escapeTitle: githubEscapeTitle}

// githubEscape escapes the trusted review label for GitHub markdown. It
// breaks mentions and bare issue references, but leaves a cross-repo
// owner/repo#7 alone so the heading keeps its PR reference.
func githubEscape(s string) string { return neutralizeRefs(markdownEscaper.Replace(s), false) }

// githubEscapeTitle escapes an untrusted finding title for GitHub markdown.
// Unlike githubEscape it breaks every #<digits>, including the cross-repo
// owner/repo#7 shape and a # after a word character, the @ of an email
// address, and every GH-<digits>, www. and scheme://, so a title links nobody.
func githubEscapeTitle(s string) string { return neutralizeRefs(markdownEscaper.Replace(s), true) }

// markdownEscaper backslash-escapes the characters GitHub markdown can read as
// emphasis, code, a link, an HTML tag or an entity, so untrusted text renders
// as itself.
var markdownEscaper = strings.NewReplacer(
	`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`, "~", `\~`,
	"[", `\[`, "]", `\]`, "<", `\<`, ">", `\>`, "&", `\&`,
)

// neutralizeRefs inserts a zero-width space after each @ that starts a
// mention and each # that starts an issue reference. GitHub reads one only at
// the start of the text or after a character that is not an ASCII word
// character, so a@b.example is left alone. With untrusted (finding titles)
// every #<digits> is broken, including a cross-repo owner/repo#7 or a # after
// a word character, and so is the @ of a word-attached address (a@b.example,
// which GitHub autolinks as an email), every GH-<digits> (after the -), www.
// (before the .) and scheme:// (after the :), in any case, so no autolink
// survives. GH- and www. count only where a word starts: at the start of the
// text or after a byte that is not an ASCII word character or after an
// underscore (GitHub links www. after _ too), so xgh-12 and awww.x pass
// through unchanged while x_www.x is broken.
// Without it (the trusted label) a # that ends an owner/repo name is left
// alone so the heading keeps its PR reference, even when the repo name ends
// in a character that is not a word character (acme/widget-#7). It runs
// after markdownEscaper, so an underscore arrives as \_ and @_x is never read
// as a mention.
func neutralizeRefs(s string, untrusted bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		b.WriteByte(c)
		if i+1 == len(s) {
			continue
		}
		prevWord := i > 0 && isASCIIWord(s[i-1])
		next := s[i+1]
		nextDigit := next >= '0' && next <= '9'
		if c == '@' && (untrusted || !prevWord) && isASCIIWord(next) {
			b.WriteString("\u200b")
		}
		if c == '#' && nextDigit && (untrusted || !prevWord && !endsOwnerRepo(s[:i])) {
			b.WriteString("\u200b")
		}
		if !untrusted {
			continue
		}
		if c == '-' && nextDigit && wordStartsAt(s, i-2) && strings.EqualFold(s[i-2:i], "gh") ||
			c == ':' && strings.HasPrefix(s[i+1:], "//") ||
			next == '.' && wordStartsAt(s, i-2) && strings.EqualFold(s[i-2:i+1], "www") {
			b.WriteString("\u200b")
		}
	}
	return b.String()
}

// wordStartsAt reports whether a word can start at s[i]: i is in range and
// starts the text or follows a byte that is not an ASCII word character, so
// xgh-12 and awww.x are not read as GH-12 and www.x. An underscore (escaped
// to \_ by then) also starts one, as GitHub autolinks x_www.x.
func wordStartsAt(s string, i int) bool {
	return i >= 0 && (i == 0 || s[i-1] == '_' || !isASCIIWord(s[i-1]))
}

// endsOwnerRepo reports whether s ends with a GitHub owner/repo name: an
// owner of letters, digits and hyphens that starts the text or follows a
// character that is not an ASCII word character, a /, then a repo of word
// characters, dots and hyphens. An escaped underscore (\_) counts as one.
func endsOwnerRepo(s string) bool {
	i := len(s)
	for i > 0 {
		if c := s[i-1]; c == '_' && i >= 2 && s[i-2] == '\\' {
			i -= 2
		} else if c != '_' && isASCIIWord(c) || c == '.' || c == '-' {
			i--
		} else {
			break
		}
	}
	if i == len(s) || i == 0 || s[i-1] != '/' {
		return false
	}
	end := i - 1
	j := end
	for j > 0 && (s[j-1] != '_' && isASCIIWord(s[j-1]) || s[j-1] == '-') {
		j--
	}
	return j < end && (j == 0 || !isASCIIWord(s[j-1]))
}

func isASCIIWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// heading is the bold "ATCR review of label" line.
func (f replyFormat) heading(label string) string {
	return f.bold + "ATCR review of " + f.escapeLabel(label) + f.bold
}

func (r *ReviewRunner) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
	}
}

func eventID(m *slack.AppMention) string {
	if m == nil {
		return ""
	}
	return m.EventID
}
