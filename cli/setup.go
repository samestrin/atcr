package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/atomicfs"
	"github.com/samestrin/atcr/skills"
)

// `atcr setup` (epic 165.1) registers atcr with the agent harnesses it knows:
// the atcr skill plus a session-start hook that prints the AXI home view, so
// an agent session starts with the repository's review state. The pattern is
// llm-data-axi's `setup` (internal/data/commands/setup.go): plan every file
// before writing any, merge into settings files rather than replace them, and
// refuse what cannot be merged safely.
//
// This file is the core: the target interface, the registry each target adds
// itself to from its own file (setup_claude.go, setup_opencode.go, ...), the path-safety checks,
// the manifest of what setup created, and the one apply every target shares.

// setupHookCommand is the command every target's session-start hook runs. Its
// stdout joins the session's context, so it is the AXI home view. A hook entry
// with exactly this command is setup's own; anything else is the user's.
const setupHookCommand = "atcr --axi"

// setupManifestName is setup's record, inside each target's agent dir, of the
// files and directories it created there (they did not exist before it ran),
// and of the sha256 of each skill file it wrote. --uninstall reads it to
// remove a settings file setup created while keeping one the user had, and a
// skill file only while it still has the hash setup recorded. It is written
// before any other file, so a run killed partway still leaves a record that
// covers whatever it got to.
const setupManifestName = "atcr-setup.json"

// setupScope is where one run installs: the user's home directory (the
// default) or the repository root (--project).
type setupScope struct {
	root    string
	project bool
}

func (s setupScope) name() string {
	if s.project {
		return "project"
	}
	return "user"
}

// setupChange is one planned change inside a target's agent dir. rel is
// relative to that dir. A write carries the file's whole content; a removal
// of a directory happens only when the directory is empty once the run's
// other removals are done. An owned file (a skill file) is setup's only while
// its content has the sha256 the manifest recorded: otherwise it is kept as
// it is, on install and on uninstall.
type setupChange struct {
	rel     string
	content []byte
	remove  bool
	dir     bool
	owned   bool
}

// setupTarget is one agent harness setup knows.
//
//   - agentDir is the one directory, relative to the scope root, the target
//     may write in (".claude"). Nothing outside it is ever written.
//   - plan returns the content every file the target manages should have,
//     without writing. A file already right is returned with its current
//     bytes, so a second run changes nothing.
//   - uninstall returns the changes that take setup's entries and files back
//     out, again without writing.
//
// apply is shared (applySetupChanges): every change is a write or a removal
// inside the agent dir, so one apply enforces the path rules for all targets.
// A target reads files only through env.read, which refuses a symlinked path.
type setupTarget interface {
	name() string
	agentDir(s setupScope) string
	plan(env *setupEnv) ([]setupChange, error)
	uninstall(env *setupEnv) ([]setupChange, error)
}

// setupTargets is the registry, filled from each target file's init().
var setupTargets = map[string]setupTarget{}

func registerSetupTarget(t setupTarget) {
	if _, dup := setupTargets[t.name()]; dup {
		panic("setup target registered twice: " + t.name())
	}
	setupTargets[t.name()] = t
}

func setupTargetNames() []string {
	names := make([]string, 0, len(setupTargets))
	for name := range setupTargets {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// setupEnv is what a target sees while planning: its scope, its agent dir and
// the manifest of what an earlier run created there.
type setupEnv struct {
	scope    setupScope
	rel      string // agent dir, relative to the scope root
	dir      string // absolute agent dir
	manifest setupManifest
}

// path is rel's absolute path inside the agent dir.
func (e *setupEnv) path(rel string) string { return filepath.Join(e.dir, rel) }

// read returns rel's content, or nil when it does not exist, after refusing a
// path that leaves the agent dir or passes through a symlink.
func (e *setupEnv) read(rel string) ([]byte, error) {
	if err := checkSetupPath(e.dir, rel); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(e.path(rel))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", e.path(rel), err)
	}
	return b, nil
}

// created reports whether setup created rel (it did not exist before).
func (e *setupEnv) created(rel string) bool {
	return e.manifest.hasFile(filepath.ToSlash(rel))
}

// setupManifest is the content of setupManifestName. Parents are the agent
// dir's own parents setup created (~/.config for ~/.config/opencode),
// relative to the scope root rather than to the agent dir. Hashes maps each
// skill file setup wrote to the hex sha256 of what it wrote; a manifest from
// before hashes were recorded has none, so it owns no skill file until an
// install finds a listed one still identical to atcr's and stamps it.
type setupManifest struct {
	Files   []string          `json:"created_files"`
	Dirs    []string          `json:"created_dirs"`
	Parents []string          `json:"created_parent_dirs,omitempty"`
	Hashes  map[string]string `json:"file_sha256,omitempty"`
}

func (m setupManifest) hasFile(rel string) bool {
	for _, f := range m.Files {
		if f == rel {
			return true
		}
	}
	return false
}

func (m setupManifest) empty() bool {
	return len(m.Files) == 0 && len(m.Dirs) == 0 && len(m.Parents) == 0 && len(m.Hashes) == 0
}

// owns reports whether content is what setup last wrote at rel: the manifest
// holds a hash for rel and content has it.
func (m setupManifest) owns(rel string, content []byte) bool {
	h, ok := m.Hashes[filepath.ToSlash(rel)]
	return ok && h == setupSHA256(content)
}

func setupSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// merge returns m with files, dirs and parents added, each list sorted and
// unique, and hashes set over m's. Parents and Hashes stay nil when there are
// none, so a manifest without them encodes as before.
func (m setupManifest) merge(files, dirs, parents []string) setupManifest {
	out := setupManifest{Files: sortedUnion(m.Files, files), Dirs: sortedUnion(m.Dirs, dirs)}
	if len(m.Parents)+len(parents) > 0 {
		out.Parents = sortedUnion(m.Parents, parents)
	}
	out.Hashes = m.withHashes(nil).Hashes
	return out
}

// withHashes returns m with hashes set over its own, as a new map.
func (m setupManifest) withHashes(hashes map[string]string) setupManifest {
	if len(m.Hashes)+len(hashes) == 0 {
		m.Hashes = nil
		return m
	}
	out := map[string]string{}
	for k, v := range m.Hashes {
		out[k] = v
	}
	for k, v := range hashes {
		out[k] = v
	}
	m.Hashes = out
	return m
}

func (m setupManifest) encode() []byte {
	b, _ := json.MarshalIndent(m, "", "  ") // two string slices always marshal
	return append(b, '\n')
}

func sortedUnion(a, b []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range append(append([]string{}, a...), b...) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// setupOptions are the command's flags.
type setupOptions struct {
	project   bool
	dryRun    bool
	uninstall bool
	targets   []string // nil: every registered target
}

// setupReport is what one run did (or, dry, would do).
type setupReport struct {
	scope      string
	root       string
	targets    []string
	dryRun     bool
	uninstall  bool
	changed    bool
	files      []setupFile
	hookOnPath bool
	// hookAtcr is the file the hooks' bare `atcr` resolves to on PATH, and
	// selfExec the executable that ran setup, both with symlinks resolved;
	// either is empty when it could not be found.
	hookAtcr string
	selfExec string
	// warnings are the targets' notes on where they wrote (an OpenCode dir
	// kept at ~/.config while XDG_CONFIG_HOME points outside HOME).
	warnings []string
}

// setupExecutable reports the running executable; tests replace it, since
// under `go test` the running executable is the test binary.
var setupExecutable = os.Executable

// hookCheck says whether the hooks' bare `atcr` is the executable that ran
// setup: "ok", "mismatch" (another atcr comes first on PATH), "missing"
// (none on PATH) or "unknown" (setup could not resolve its own executable,
// or the PATH one, so it compared nothing).
func (r setupReport) hookCheck() string {
	switch {
	case !r.hookOnPath:
		return "missing"
	case r.selfExec == "" || r.hookAtcr == "":
		return "unknown"
	case r.hookAtcr != r.selfExec:
		return "mismatch"
	default:
		return "ok"
	}
}

// resolveSetupExec returns path with symlinks resolved, or "" when it cannot.
func resolveSetupExec(path string, err error) string {
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return ""
}

// plannedSetupChange is a change with its absolute path and the action a
// report shows for it.
type plannedSetupChange struct {
	setupChange
	path   string
	action string // created, updated, removed, unchanged or kept
	mode   fs.FileMode
}

// setupDryActions names a dry run's actions the way `atcr init
// --refresh-personas --dry-run` does (would-refresh): what would happen.
var setupDryActions = map[string]string{
	"created": "would-create",
	"updated": "would-update",
	"removed": "would-remove",
}

// runSetup plans every target before writing anything, so a settings file
// that cannot be merged, or a symlinked agent dir, fails the whole command
// without leaving a half-finished setup.
func runSetup(opts setupOptions) (setupReport, error) {
	scope, err := resolveSetupScope(opts.project)
	if err != nil {
		return setupReport{}, err
	}
	names := opts.targets
	if len(names) == 0 {
		names = setupTargetNames()
	}
	rep := setupReport{scope: scope.name(), root: scope.root, dryRun: opts.dryRun, uninstall: opts.uninstall}

	var plans [][]plannedSetupChange
	for _, name := range names {
		t, ok := setupTargets[name]
		if !ok {
			return setupReport{}, usageError(fmt.Errorf("unknown --target %q: known targets are %s",
				name, strings.Join(setupTargetNames(), ", ")))
		}
		p, err := planSetupTargetDirs(t, scope, opts.uninstall)
		if err != nil {
			return setupReport{}, setupTargetHint(err, name, opts)
		}
		plans = append(plans, p)
		rep.targets = append(rep.targets, name)
		if w, ok := t.(setupWarner); ok && !scope.project {
			if msg := w.userWarning(scope); msg != "" {
				rep.warnings = append(rep.warnings, msg)
			}
		}
	}

	for _, p := range plans {
		if !opts.dryRun {
			if err := applySetupChanges(p); err != nil {
				return setupReport{}, err
			}
		}
		for _, c := range p {
			action := c.action
			if action != "unchanged" && action != "kept" {
				rep.changed = true
				if opts.dryRun {
					action = setupDryActions[action]
				}
			}
			rep.files = append(rep.files, setupFile{path: c.path, action: action})
		}
	}
	onPath, lookErr := exec.LookPath("atcr")
	rep.hookOnPath = lookErr == nil
	if rep.hookOnPath {
		rep.hookAtcr = resolveSetupExec(filepath.Abs(onPath))
	}
	rep.selfExec = resolveSetupExec(setupExecutable())
	return rep, nil
}

// setupWarner is a target with something to say about its user-level dir.
type setupWarner interface {
	userWarning(s setupScope) string
}

// setupTargetHint adds, to a plan error from one target, that nothing was
// written and the command that skips that target: every target is planned
// before any is written, so one harness's unmergeable file or symlinked dir
// stops the whole run, and a user of another harness may not know it is
// there. The advice is worded for the mode (an uninstall changes, it does not
// set up) and keeps the run's own flags.
func setupTargetHint(err error, failed string, opts setupOptions) error {
	named := opts.targets
	if len(named) == 0 {
		named = setupTargetNames()
	}
	var others []string
	for _, name := range named {
		if name != failed {
			others = append(others, name)
		}
	}
	verb, advice := "written", "set up only the other harnesses"
	if opts.uninstall {
		verb, advice = "changed", "change only the other harnesses"
	}
	if len(others) == 0 {
		return fmt.Errorf("%w; nothing was %s (target %s)", err, verb, failed)
	}
	parts := []string{"atcr setup"}
	if opts.project {
		parts = append(parts, "--project")
	}
	if opts.uninstall {
		parts = append(parts, "--uninstall")
	}
	if opts.dryRun {
		parts = append(parts, "--dry-run")
	}
	parts = append(parts, "--target", strings.Join(others, ","))
	return fmt.Errorf("%w; nothing was %s; to skip %s and %s, run %s", err, verb, failed, advice, strings.Join(parts, " "))
}

// resolveSetupScope picks the scope root. The home directory as the working
// directory is refused for both scopes: there the repository's .claude is
// the user-wide one, so a --project install or uninstall would edit the
// user's settings, and a plain run from HOME is almost always a run from the
// wrong place. --project uses the repository root atcr's other state uses.
func resolveSetupScope(project bool) (setupScope, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return setupScope{}, fmt.Errorf("resolving the home directory: %v", err)
	}
	home = filepath.Clean(home)
	cwd, err := os.Getwd()
	if err != nil {
		return setupScope{}, err
	}
	refuse := func(dir string) error {
		if samePath(dir, home) {
			return fmt.Errorf("%s is the home directory; run atcr setup from a repository (in HOME, the project's agent dirs are the user-wide ones)", dir)
		}
		return nil
	}
	if err := refuse(cwd); err != nil {
		return setupScope{}, err
	}
	if !project {
		return setupScope{root: home}, nil
	}
	root, err := repoRoot()
	if err != nil {
		return setupScope{}, err
	}
	if err := refuse(root); err != nil {
		return setupScope{}, err
	}
	return setupScope{root: root, project: true}, nil
}

// samePath reports whether a and b name one directory once symlinks are
// resolved; a path that does not resolve is compared cleaned.
func samePath(a, b string) bool {
	resolve := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	return resolve(a) == resolve(b)
}

// checkSetupPath refuses rel unless it stays inside dir and no part of it,
// below dir down to the file, is a symlink. A symlinked agent dir (~/.claude
// linked into a dotfiles checkout, say) or a linked settings file would send
// the write somewhere setup does not own. The parts that do not exist yet are
// created as plain directories. dir itself is not checked: it is the scope
// root (HOME may well be a link), or an agent dir its caller already checked
// from the scope root.
func checkSetupPath(dir, rel string) error {
	if rel == "." {
		return nil
	}
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("%s leaves the agent dir %s; refusing to write it", rel, dir)
	}
	p := dir
	parts := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	for i, part := range parts {
		p = filepath.Join(p, part)
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspecting %s: %w", p, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink; refusing to write through it (setup writes only inside real agent dirs); replace the link with a directory%s", p, setupLinkFix(i, len(parts)))
		}
		if i < len(parts)-1 && !info.IsDir() {
			return fmt.Errorf("%s is not a directory; refusing to write beneath it", p)
		}
	}
	return nil
}

// setupLinkFix is what replaces the link at parts[i]: a directory, or for the
// last part, which may be a file, a directory or file.
func setupLinkFix(i, n int) string {
	if i == n-1 {
		return " or file"
	}
	return ""
}

// planSetupTarget runs one target's plan (or uninstall) and adds the core's
// own changes: the manifest and, on uninstall, the directories setup created.
// Every change's path is checked here, before anything is written.
func planSetupTarget(t setupTarget, scope setupScope, uninstall bool) ([]plannedSetupChange, error) {
	env := &setupEnv{scope: scope, rel: t.agentDir(scope), dir: filepath.Join(scope.root, t.agentDir(scope))}
	if err := checkSetupPath(scope.root, t.agentDir(scope)); err != nil {
		return nil, err
	}
	raw, err := env.read(setupManifestName)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		if err := json.Unmarshal(raw, &env.manifest); err != nil {
			return nil, fmt.Errorf("%s is not valid JSON (%v); refusing to guess what setup created; delete it and run setup again", env.path(setupManifestName), err)
		}
	}

	var changes []setupChange
	if uninstall {
		changes, err = t.uninstall(env)
	} else {
		changes, err = t.plan(env)
	}
	if err != nil {
		return nil, err
	}
	for _, c := range changes {
		if err := checkSetupPath(env.dir, c.rel); err != nil {
			return nil, err
		}
	}
	if uninstall {
		return planSetupRemoval(env, raw, changes)
	}
	return planSetupInstall(env, raw, changes)
}

// planSetupInstall resolves each write's action and records, in the manifest,
// every file and directory the writes would create and the hash of every
// owned file they would write. The manifest leads the list so apply writes it
// first.
func planSetupInstall(env *setupEnv, manifestRaw []byte, changes []setupChange) ([]plannedSetupChange, error) {
	var out []plannedSetupChange
	var newFiles, newDirs, newParents []string
	hashes := map[string]string{}
	if _, err := os.Lstat(env.dir); errors.Is(err, os.ErrNotExist) {
		newParents = missingSetupDirs(env.scope.root, filepath.Dir(env.rel))
	}
	for _, c := range changes {
		pc, err := planSetupWrite(env, c)
		if err != nil {
			return nil, err
		}
		if pc.action == "created" {
			newFiles = append(newFiles, filepath.ToSlash(c.rel))
			newDirs = append(newDirs, missingSetupDirs(env.dir, filepath.Dir(c.rel))...)
		}
		// An unchanged file the manifest lists is one setup created and nobody
		// edited, so stamping it lets a manifest from before hashes own it.
		if c.owned && (pc.action == "created" || pc.action == "updated" ||
			pc.action == "unchanged" && env.manifest.hasFile(filepath.ToSlash(c.rel))) {
			hashes[filepath.ToSlash(c.rel)] = setupSHA256(c.content)
		}
		out = append(out, pc)
	}
	if len(newFiles) == 0 {
		newParents = nil // nothing is created, so neither is the agent dir
	}
	m := env.manifest.merge(newFiles, newDirs, newParents).withHashes(hashes)
	if m.empty() && manifestRaw == nil {
		return out, nil
	}
	mc, err := planSetupWrite(env, setupChange{rel: setupManifestName, content: m.encode()})
	if err != nil {
		return nil, err
	}
	return append([]plannedSetupChange{mc}, out...), nil
}

// planSetupWrite compares a write with the file on disk. An owned file that
// differs is rewritten only while setup owns its current content; otherwise
// it is kept.
func planSetupWrite(env *setupEnv, c setupChange) (plannedSetupChange, error) {
	pc := plannedSetupChange{setupChange: c, path: env.path(c.rel), mode: 0o644}
	info, err := os.Lstat(pc.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		pc.action = "created"
		return pc, nil
	case err != nil:
		return pc, fmt.Errorf("inspecting %s: %w", pc.path, err)
	case !info.Mode().IsRegular():
		return pc, fmt.Errorf("%s exists and is not a regular file; refusing to replace it", pc.path)
	}
	pc.mode = info.Mode().Perm()
	cur, err := env.read(c.rel)
	if err != nil {
		return pc, err
	}
	switch {
	case bytes.Equal(cur, c.content):
		pc.action = "unchanged"
	case c.owned && !env.manifest.owns(c.rel, cur):
		pc.action = "kept"
	default:
		pc.action = "updated"
	}
	return pc, nil
}

// missingSetupDirs lists rel and each of its parents, up to and including
// the agent dir itself ("."), that does not exist yet, as slash paths.
func missingSetupDirs(dir, rel string) []string {
	var out []string
	for {
		if _, err := os.Lstat(filepath.Join(dir, rel)); err == nil {
			return out
		}
		out = append(out, filepath.ToSlash(rel))
		if rel == "." {
			return out
		}
		rel = filepath.Dir(rel)
	}
}

// planSetupRemoval resolves an uninstall: the target's writes and removals,
// then the manifest's removal, then every directory setup created (and every
// directory the target asked to drop) that would be empty once the files
// are gone, deepest first. Only paths that exist get a row. An owned file
// goes only while setup owns its content; otherwise it is kept. The manifest
// goes only when no file or dir it names is left behind; while one is, it is
// rewritten to name just what is left, so a later uninstall can finish.
func planSetupRemoval(env *setupEnv, manifestRaw []byte, changes []setupChange) ([]plannedSetupChange, error) {
	var out []plannedSetupChange
	gone := map[string]bool{}
	dirs := map[string]bool{}
	for _, d := range env.manifest.Dirs {
		dirs[filepath.FromSlash(d)] = true
	}
	for _, c := range changes {
		switch {
		case c.remove && c.dir:
			dirs[filepath.Clean(c.rel)] = true
		case c.remove:
			p := env.path(c.rel)
			if _, err := os.Lstat(p); err != nil {
				continue
			}
			action := "removed"
			if c.owned {
				cur, err := env.read(c.rel)
				if err != nil {
					return nil, err
				}
				if !env.manifest.owns(c.rel, cur) {
					action = "kept"
				}
			}
			if action == "removed" {
				gone[p] = true
			}
			out = append(out, plannedSetupChange{setupChange: c, path: p, action: action})
		default:
			pc, err := planSetupWrite(env, c)
			if err != nil {
				return nil, err
			}
			out = append(out, pc)
		}
	}

	ordered := make([]string, 0, len(dirs))
	for d := range dirs {
		if err := checkSetupPath(env.dir, d); err != nil {
			return nil, err
		}
		ordered = append(ordered, d)
	}
	// Deepest first, so a parent is judged after its children are gone.
	sort.Slice(ordered, func(i, j int) bool {
		di, dj := setupDepth(ordered[i]), setupDepth(ordered[j])
		if di != dj {
			return di > dj
		}
		return ordered[i] < ordered[j]
	})
	if manifestRaw == nil {
		pruned, err := planSetupPrune(env, ordered, gone)
		return append(out, pruned...), err
	}

	// Judge the dirs as if the manifest were gone; it goes if that leaves
	// nothing it names. Its parents outside the agent dir do not hold it:
	// it lives in the agent dir, so it cannot outlast it.
	mp := env.path(setupManifestName)
	trial := map[string]bool{mp: true}
	for p := range gone {
		trial[p] = true
	}
	pruned, err := planSetupPrune(env, ordered, trial)
	if err != nil {
		return nil, err
	}
	if left := env.manifest.leftBehind(env, trial); len(left.Files)+len(left.Dirs)+len(left.Hashes) == 0 {
		out = append(out, plannedSetupChange{setupChange: setupChange{rel: setupManifestName, remove: true}, path: mp, action: "removed"})
		return append(out, pruned...), nil
	}
	pruned, err = planSetupPrune(env, ordered, gone)
	if err != nil {
		return nil, err
	}
	mc, err := planSetupWrite(env, setupChange{rel: setupManifestName, content: env.manifest.leftBehind(env, gone).encode()})
	if err != nil {
		return nil, err
	}
	out = append(out, mc)
	return append(out, pruned...), nil
}

// leftBehind is m naming only the files, dirs and parents that still exist
// and are not in gone, with the hashes of the files among them.
func (m setupManifest) leftBehind(env *setupEnv, gone map[string]bool) setupManifest {
	exists := func(p string) bool {
		if gone[p] {
			return false
		}
		_, err := os.Lstat(p)
		return err == nil
	}
	keep := func(names []string, base string) []string {
		var out []string
		for _, n := range names {
			if exists(filepath.Join(base, filepath.FromSlash(n))) {
				out = append(out, n)
			}
		}
		return out
	}
	left := setupManifest{}.merge(keep(m.Files, env.dir), keep(m.Dirs, env.dir), keep(m.Parents, env.scope.root))
	hashes := map[string]string{}
	for rel, h := range m.Hashes {
		if exists(env.path(filepath.FromSlash(rel))) {
			hashes[rel] = h
		}
	}
	return left.withHashes(hashes)
}

// planSetupPrune adds every dir in ordered (deepest first) that would be
// empty once everything in gone is, then the agent dir's created parents.
// It adds each pruned dir to gone.
func planSetupPrune(env *setupEnv, ordered []string, gone map[string]bool) ([]plannedSetupChange, error) {
	var out []plannedSetupChange
	for _, d := range ordered {
		p := env.path(d)
		entries, err := os.ReadDir(p)
		if err != nil {
			continue // gone already, or not a directory: nothing setup can prune
		}
		empty := true
		for _, e := range entries {
			if !gone[filepath.Join(p, e.Name())] {
				empty = false
				break
			}
		}
		if empty {
			gone[p] = true
			out = append(out, plannedSetupChange{setupChange: setupChange{rel: d, remove: true, dir: true}, path: p, action: "removed"})
		}
	}
	return planSetupParentRemoval(env, out, gone)
}

// planSetupParentRemoval adds the agent dir's parents setup created, deepest
// first, each once it would be empty. A parent that is not one of the agent
// dir's own is refused: the manifest is not trusted to name any other dir.
func planSetupParentRemoval(env *setupEnv, out []plannedSetupChange, gone map[string]bool) ([]plannedSetupChange, error) {
	parents := append([]string{}, env.manifest.Parents...)
	for _, d := range parents {
		rel := filepath.Clean(filepath.FromSlash(d))
		if !strings.HasPrefix(filepath.Clean(env.rel), rel+string(filepath.Separator)) {
			return nil, fmt.Errorf("%s names %s, which is not a parent of the agent dir %s; refusing to guess what setup created; delete it and run setup again", env.path(setupManifestName), d, env.dir)
		}
		if err := checkSetupPath(env.scope.root, rel); err != nil {
			return nil, err
		}
	}
	sort.Slice(parents, func(i, j int) bool { return setupDepth(parents[i]) > setupDepth(parents[j]) })
	for _, d := range parents {
		p := filepath.Join(env.scope.root, filepath.FromSlash(d))
		entries, err := os.ReadDir(p)
		if err != nil {
			continue
		}
		empty := true
		for _, e := range entries {
			if !gone[filepath.Join(p, e.Name())] {
				empty = false
				break
			}
		}
		if empty {
			gone[p] = true
			out = append(out, plannedSetupChange{setupChange: setupChange{rel: d, remove: true, dir: true}, path: p, action: "removed"})
		}
	}
	return out, nil
}

func setupDepth(rel string) int {
	if rel == "." {
		return 0
	}
	return strings.Count(filepath.Clean(rel), string(filepath.Separator)) + 1
}

// applySetupChanges carries out one target's planned changes in order. Writes
// are atomic (temp file and rename), so a killed run never leaves a settings
// file half-written, and keep the existing file's mode.
func applySetupChanges(changes []plannedSetupChange) error {
	for _, c := range changes {
		switch {
		case c.action == "unchanged", c.action == "kept":
		case c.remove:
			if err := os.Remove(c.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("removing %s: %w", c.path, err)
			}
		default:
			if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
				return fmt.Errorf("creating %s: %w", filepath.Dir(c.path), err)
			}
			if err := atomicfs.WriteFileAtomicWith(c.path, c.content, atomicfs.WriteOptions{Mode: c.mode}); err != nil {
				return fmt.Errorf("writing %s: %w", c.path, err)
			}
		}
	}
	return nil
}

// setupSkillRel is where harness's skill directory sits inside agentDir, taken
// from skillHarnesses (cli/skill.go) so `atcr setup` and `atcr skill export`
// install the skill in the same place.
func setupSkillRel(harness, agentDir string, s setupScope) string {
	h := skillHarnesses[harness]
	p := filepath.FromSlash(h.project)
	if !s.project {
		p, _ = userHarnessRel(s.root, harness, h.user)
	}
	rel, err := filepath.Rel(agentDir, p)
	if err != nil {
		return p // checkSetupPath refuses it as leaving the agent dir
	}
	return rel
}

// setupSkillWrites is one owned write per file of the embedded skill tree,
// under skillRel: a file whose content setup did not write is kept.
func setupSkillWrites(skillRel string) ([]setupChange, error) {
	var out []setupChange
	err := fs.WalkDir(skills.Tree, skills.SkillDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(skills.Tree, path)
		if err != nil {
			return fmt.Errorf("reading embedded %s: %w", path, err)
		}
		rel, err := filepath.Rel(skills.SkillDir, path)
		if err != nil {
			return err
		}
		out = append(out, setupChange{rel: filepath.Join(skillRel, rel), content: data, owned: true})
		return nil
	})
	return out, err
}

// setupSkillRemovals removes every file of the embedded skill tree under
// skillRel that setup still owns, and then its directories, each only once it
// is empty, so a file the user put there, or edited, stays.
func setupSkillRemovals(skillRel string) ([]setupChange, error) {
	out := []setupChange{{rel: skillRel, remove: true, dir: true}}
	err := fs.WalkDir(skills.Tree, skills.SkillDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(skills.SkillDir, path)
		if err != nil || rel == "." {
			return err
		}
		out = append(out, setupChange{rel: filepath.Join(skillRel, rel), remove: true, dir: d.IsDir(), owned: !d.IsDir()})
		return nil
	})
	return out, err
}

func newSetupCmd() *cobra.Command {
	cmd := markAXIDefault(&cobra.Command{
		Use:   "setup",
		Short: "Install the atcr skill and a session-start hook for your agent harnesses",
		Long: "atcr setup registers atcr with each agent harness it knows: the atcr skill,\n" +
			"and a session-start hook that runs `atcr --axi`, so every agent session starts\n" +
			"with the repository's review state (the AXI home view).\n\n" +
			"  claude   a SessionStart hook merged into .claude/settings.json and the\n" +
			"           skill at .claude/skills/atcr/\n" +
			"  codex    a SessionStart hook merged into .codex/hooks.json, [features]\n" +
			"           hooks = true in .codex/config.toml (lines marked \"# added by\n" +
			"           atcr setup\"), and the skill at .codex/skills/atcr/\n" +
			"  opencode a plugin at .opencode/plugins/atcr.js that adds the home view to\n" +
			"           the session's system context, and the skill at .opencode/skills/atcr/\n\n" +
			"By default setup writes the user-level files (~/.claude, ~/.codex,\n" +
			"~/.config/opencode, or $XDG_CONFIG_HOME/opencode when XDG_CONFIG_HOME is\n" +
			"inside HOME); --project writes them in the repository root instead.\n" +
			"Settings files are merged: other keys and hooks are kept, and a file that is\n" +
			"not valid JSON, or whose hooks.SessionStart is not a list, is refused and left\n" +
			"untouched. The OpenCode plugin is setup's own file and is rewritten whole; a\n" +
			"file at its path that setup did not write is refused and left untouched. A\n" +
			"symlinked agent dir or file is refused, nothing outside the agent dirs is\n" +
			"written, and running from the home directory is refused.\n\n" +
			"--dry-run lists every file setup would write and writes nothing. A second run\n" +
			"changes nothing. --uninstall removes the hook entries and the files setup wrote;\n" +
			"a settings file that existed before setup stays. Setup records what it created,\n" +
			"and the sha256 of each skill file it wrote, in atcr-setup.json inside each agent\n" +
			"dir. A skill file whose content setup did not write (edited, or there before\n" +
			"setup) is kept on install and on uninstall, and listed as kept.\n\n" +
			"The hooks run the bare `atcr` found on PATH. Setup reports which one that is\n" +
			"(hook_atcr) and whether it is the executable that ran setup (hook_check: ok,\n" +
			"mismatch, missing, or unknown when setup cannot resolve itself), and warns\n" +
			"unless it is ok.",
		Args: usageArgs(cobra.NoArgs),
		RunE: runSetupCmd,
	})
	cmd.Flags().Bool("project", false, "install in the repository root instead of the user-level agent dirs")
	cmd.Flags().Bool("dry-run", false, "list every file setup would write or remove, and write nothing")
	cmd.Flags().Bool("uninstall", false, "remove the hook entries and files setup wrote")
	cmd.Flags().StringSlice("target", nil,
		"harnesses to set up, comma-separated or repeated (default every one: "+strings.Join(setupTargetNames(), ", ")+")")
	return cmd
}

func runSetupCmd(cmd *cobra.Command, _ []string) error {
	var opts setupOptions
	opts.project, _ = cmd.Flags().GetBool("project")
	opts.dryRun, _ = cmd.Flags().GetBool("dry-run")
	opts.uninstall, _ = cmd.Flags().GetBool("uninstall")
	opts.targets, _ = cmd.Flags().GetStringSlice("target")

	rep, err := runSetup(opts)
	if err != nil {
		return err
	}
	if axiFromContext(cmd.Context()) {
		return writeAXIResult(cmd.OutOrStdout(), setupAXIResult(rep))
	}
	return writeSetupText(cmd.OutOrStdout(), cmd.ErrOrStderr(), rep)
}

// setupHelp is the receipt's next steps: put atcr on PATH when the hook
// could not find it, put the atcr that ran setup first on PATH when the hook
// would run another, apply a dry run, or open a review.
func setupHelp(rep setupReport) []string {
	var help []string
	if !rep.uninstall {
		switch rep.hookCheck() {
		case "missing":
			help = append(help, "go install github.com/samestrin/atcr/cmd/atcr@latest")
		case "mismatch":
			help = append(help, `export PATH="`+filepath.Dir(rep.selfExec)+`:$PATH"`)
		}
	}
	if rep.dryRun && rep.changed {
		parts := []string{"atcr setup"}
		if rep.scope == "project" {
			parts = append(parts, "--project")
		}
		if rep.uninstall {
			parts = append(parts, "--uninstall")
		}
		if len(rep.targets) < len(setupTargets) {
			parts = append(parts, "--target", strings.Join(rep.targets, ","))
		}
		return append(append(help, strings.Join(parts, " ")), setupKeptHelp(rep)...)
	}
	if !rep.uninstall {
		help = append(help, renderSuggestions(suggestSetup, invocation{})...)
	}
	return append(help, setupKeptHelp(rep)...)
}

// setupKeptHelp says, when a run kept a file setup did not write, how to get
// atcr's copy.
func setupKeptHelp(rep setupReport) []string {
	for _, f := range rep.files {
		if f.action == "kept" {
			return []string{"a kept file is not the copy atcr setup wrote; delete it and run atcr setup again to install atcr's copy"}
		}
	}
	return nil
}

// setupAXIResult is `atcr setup`'s receipt: the scope and root, whether it was
// a dry run or an uninstall, which atcr the hooks run (hook_atcr, or none)
// and whether it is the one that ran setup (hook_check: ok, mismatch,
// missing or unknown, with setup_exec on a mismatch), one {path, action} row per file,
// and help[]. An uninstall leaves no hook, so it carries no hook check.
func setupAXIResult(rep setupReport) axiResult {
	summary := []toon.Field{
		{Key: "scope", Value: rep.scope},
		{Key: "root", Value: rep.root},
		{Key: "targets", Value: strings.Join(rep.targets, ",")},
		{Key: "dry_run", Value: rep.dryRun},
		{Key: "uninstall", Value: rep.uninstall},
		{Key: "changed", Value: rep.changed},
	}
	if len(rep.warnings) > 0 {
		summary = append(summary, toon.Field{Key: "warning", Value: strings.Join(rep.warnings, "; ")})
	}
	if !rep.uninstall {
		hookAtcr := rep.hookAtcr
		if hookAtcr == "" {
			hookAtcr = "none"
		}
		summary = append(summary, toon.Field{Key: "hook_atcr", Value: hookAtcr},
			toon.Field{Key: "hook_check", Value: rep.hookCheck()})
		if rep.hookCheck() == "mismatch" {
			summary = append(summary, toon.Field{Key: "setup_exec", Value: rep.selfExec})
		}
	}
	return axiResult{
		Summary:   summary,
		List:      true,
		Items:     setupRows(rep.files),
		EmptyHelp: "nothing of atcr's is set up here; run atcr setup to install it",
		Help:      setupHelp(rep),
	}
}

func writeSetupText(out, errOut io.Writer, rep setupReport) error {
	for _, f := range rep.files {
		if _, err := fmt.Fprintf(out, "%-14s %s\n", f.action, f.path); err != nil {
			return err
		}
	}
	var msg string
	switch {
	case !rep.changed && rep.uninstall:
		msg = "nothing to remove: atcr is not set up (%s level, %s)\n"
	case !rep.changed:
		msg = "nothing to do: atcr is already set up (%s level, %s)\n"
	case rep.dryRun:
		msg = "dry run: nothing written (%s level, %s)\n"
	case rep.uninstall:
		msg = "removed atcr's setup (%s level, %s)\n"
	default:
		msg = "set up atcr (%s level, %s)\n"
	}
	if _, err := fmt.Fprintf(out, msg, rep.scope, rep.root); err != nil {
		return err
	}
	for _, f := range rep.files {
		if f.action == "kept" {
			_, _ = fmt.Fprintf(errOut, "note: kept %s: it is not the copy atcr setup wrote (edited, or there before setup), so setup leaves it; delete it and run atcr setup again to install atcr's copy\n", f.path)
		}
	}
	for _, w := range rep.warnings {
		_, _ = fmt.Fprintf(errOut, "warning: %s\n", w)
	}
	if rep.uninstall {
		return nil
	}
	switch rep.hookCheck() {
	case "missing":
		_, _ = fmt.Fprintf(errOut, "warning: atcr is not on PATH; the session-start hook runs %q and fails until it is (go install github.com/samestrin/atcr/cmd/atcr@latest)\n", setupHookCommand)
	case "mismatch":
		_, _ = fmt.Fprintf(errOut, "warning: the session-start hook runs %q, which is %s on PATH, not %s, the atcr that ran setup; put it first on PATH (export PATH=\"%s:$PATH\")\n",
			setupHookCommand, rep.hookAtcr, rep.selfExec, filepath.Dir(rep.selfExec))
	case "unknown":
		_, _ = fmt.Fprintf(errOut, "warning: setup could not resolve the executable that ran it, so it could not check that the session-start hook's %q runs this atcr; check `command -v atcr`\n", setupHookCommand)
	}
	return nil
}
