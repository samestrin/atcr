package localdebt

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// debtSubdir is the local TD store location under the repo root: <root>/.atcr/debt.
const debtSubdir = ".atcr/debt"

// monthRe validates the YYYY-MM month prefix derived from a run_id. The month is
// constrained to 01-12 so a structurally impossible month (e.g. 2026-99) is a clear
// error rather than a silently-empty lookup or a path-traversal vector.
var monthRe = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)

// DefaultDir returns the default local TD store directory (<root>/.atcr/debt). The
// directory is never created here — Append creates it lazily on first write so a
// suppressed run touches nothing. Root follows cli/reconcile.go's Root: "."
// (CWD) convention; pass "." for the current repo root.
func DefaultDir(root string) string {
	return filepath.Join(root, debtSubdir)
}

// ensureStoreDir creates the store directory without ever creating the REPO ROOT it
// sits under, and reports an error when that root is gone.
//
// os.MkdirAll(dir) — what the write path used to call from both withLock and
// appendLocked — creates every missing parent, including the root itself. Root
// validation happens once per invocation and returns a string; everything after it
// is path-based, so a root that passed validation and was then deleted, renamed, or
// unmounted was silently RESURRECTED as an empty tree at that absolute path, with the
// marker check never re-run (TD internal/localdebt/root.go:123). Recreating a
// directory the operator removed is the opposite of what a stale-root stop signal is
// for.
//
// For a store not in projectStores (the default, the user tier, --store), the
// container (<root>/.atcr) is still created on demand — that is ordinary
// first-write behavior — but only under a parent that already exists, so the chain
// stops exactly one level below the anchor (the repo root, for the default
// layout). A project-tier store follows the root rule in the last paragraph
// instead.
//
// For those same stores the anchor is the store's GRANDPARENT, which is the repo
// root only for the default <root>/.atcr/debt layout: a user-tier or --store path
// may sit at any depth, e.g. <root>/docs/planning/debt, whose anchor is
// <root>/docs. The refusal therefore names the configured store and the missing
// grandparent instead of calling the anchor the "store root" — the wrong
// diagnosis for a configured store (TD internal/localdebt/paths.go:45, row
// 993fffb0c24de643). It also says the store is not a project-tier store, so a
// registry miss is visible as the rule it fell to (row 573b54a6bb1024d7).
//
// A project-tier store (one projectStoreDir handed out, recorded in projectStores)
// is anchored to its repository root instead: at depth 1 ("debt") the grandparent
// is the root's PARENT, which survives the root's removal, so MkdirAll would
// resurrect the root (row 24dcb363e7cd6d72). The root is known for those stores,
// so the check names it directly: a missing root (fs.ErrNotExist from OpenRoot)
// gets the missing-root refusal, while any other OpenRoot failure (a
// non-directory root, a permission denial, a symlink loop) is wrapped with its
// redacted cause instead of being misdiagnosed as a vanished root (rows
// 16d98ffaf8fe2b02, 2d5085b196378c92). Missing directories between the root and
// the store are created.
// They are created through an os.Root opened on the repository root, not by
// pathname, so a root removed after the check makes creation fail instead of
// recreating it (row 9ffc484fcafdf7c1). Stores not in the registry (the default,
// the user tier, --store) keep the grandparent rule above.
func ensureStoreDir(dir string) error {
	if info, err := os.Stat(dir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("localdebt store path %s is not a directory", filepath.Base(dir))
		}
		return nil
	}
	ps, ok, err := projectStoreFor(dir)
	if err != nil {
		return err
	}
	if ok {
		return ensureProjectStoreDir(dir, ps)
	}
	container := filepath.Dir(dir)    // <root>/.atcr for the default layout
	anchor := filepath.Dir(container) // the store's grandparent: <root> for the default, or "." for the CWD-relative default
	if info, err := os.Stat(anchor); err != nil || !info.IsDir() {
		return fmt.Errorf("localdebt store %q cannot be created: its grandparent directory %q does not exist (not a project-tier store, so the grandparent is its anchor); refusing to recreate it", filepath.Base(dir), filepath.Base(anchor))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return basePathErr(err)
	}
	return nil
}

// ensureProjectStoreDir creates the project-tier store ps names under an os.Root
// opened on its repository root. The opened root must be the directory
// registered for the store (checkOpenedStoreRoot) before anything is created.
// On Linux and macOS a directory removed while it is open accepts no new
// entries, so the root vanishing after it is opened fails the MkdirAll rather
// than resurrecting the root at its old path.
func ensureProjectStoreDir(dir string, ps projectStore) error {
	r, err := os.OpenRoot(ps.root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("localdebt store %q cannot be created: its repository root %q does not exist; refusing to recreate it", filepath.Base(dir), filepath.Base(ps.root))
		}
		return fmt.Errorf("localdebt store %q cannot be created: opening its repository root %q failed: %w", filepath.Base(dir), filepath.Base(ps.root), basePathErr(err))
	}
	defer func() { _ = r.Close() }()
	if err := checkOpenedStoreRoot(r, ps); err != nil {
		return fmt.Errorf("localdebt store %q cannot be created: %w", filepath.Base(dir), err)
	}
	afterStoreRootChecked()
	return mkdirProjectStore(r, dir, ps)
}

// mkdirProjectStore creates ps.rel, and every missing directory above it, under
// r, the identity-checked repository root of the store at dir.
func mkdirProjectStore(r *os.Root, dir string, ps projectStore) error {
	if err := r.MkdirAll(ps.rel, 0o700); err != nil {
		if _, statErr := os.Stat(ps.root); statErr != nil {
			return fmt.Errorf("localdebt store %q cannot be created: its repository root %q was removed while the store was being created; refusing to recreate it", filepath.Base(dir), filepath.Base(ps.root))
		}
		return basePathErr(err)
	}
	return nil
}

// checkOpenedStoreRoot reports whether r, the root ensureProjectStoreDir just
// opened, is still the directory ps recorded at registration (os.SameFile on
// the identity registerProjectStore took). OpenRoot follows a root that sits
// behind a link, so a link re-pointed since the store was resolved would
// otherwise open the new target, and containment would pass because the store
// sits inside whatever the link names now (row 817955b54794fa39).
func checkOpenedStoreRoot(r *os.Root, ps projectStore) error {
	opened, err := r.Stat(".")
	if err != nil {
		return fmt.Errorf("inspecting its repository root %q failed: %w", filepath.Base(ps.root), basePathErr(err))
	}
	return checkRegisteredRoot(opened, ps)
}

// checkRegisteredRoot reports whether info is the root identity ps recorded at
// registration. An entry with no recorded identity cannot prove it, so it fails.
func checkRegisteredRoot(info os.FileInfo, ps projectStore) error {
	if ps.rootInfo == nil || !os.SameFile(info, ps.rootInfo) {
		return fmt.Errorf("its repository root %q is no longer the directory the store was resolved against (a root link re-pointed since?); refusing to write through it", filepath.Base(ps.root))
	}
	return nil
}

// afterStoreRootChecked runs between ensureProjectStoreDir opening the repository
// root and creating the store under it. It is a var so a test can remove the root
// inside that window; production leaves it empty.
var afterStoreRootChecked = func() {}

// rootedStore is what one locked store operation writes through. For a
// project-tier store it holds an os.Root opened on the registered repository
// root and checked against the identity recorded at registration, and every
// name resolves under it through projectStore.rel. A root path re-pointed after
// that check (a link swapped, the directory renamed and replaced) therefore
// cannot move a write: the handle stays on the directory that was checked, and
// os.Root refuses a link inside it that leads out (row feaf4e3907c3c169).
//
// Any other store (the default, the user tier, --store) has no registered root
// and no containment rule, so root is nil and every name is a pathname under
// dir, as before.
//
// Names are store-relative: "" is the store itself, "items/x.json" an event.
// Every mutation goes through it, and so does every read that decides one (the
// compaction fold, the conversion plan and its checks): a read by pathname after
// a re-point would plan the other tree's records into this one (epic 168 F1).
type rootedStore struct {
	dir  string   // the store directory as resolved
	root *os.Root // the repository root of a project-tier store; nil otherwise
	rel  string   // the store's path under root
	ps   projectStore
}

// afterStoreRootOpened runs once openRootedStore has opened and checked the
// repository root, the last identity check of the operation. It is a var so a
// test can re-point the root inside that window; production leaves it empty.
var afterStoreRootOpened = func() {}

// openRootedStore opens the rootedStore for the store at dir. The caller holds
// the store lock and must Close it. A project-tier root that cannot be opened,
// or is no longer the registered directory, is refused before anything is
// written.
func openRootedStore(dir string) (*rootedStore, error) {
	ps, ok, err := projectStoreFor(dir)
	if err != nil {
		return nil, err
	}
	if !ok {
		return &rootedStore{dir: dir}, nil
	}
	r, err := os.OpenRoot(ps.root)
	if err != nil {
		return nil, fmt.Errorf("localdebt store %q: opening its repository root %q failed: %w", filepath.Base(dir), filepath.Base(ps.root), basePathErr(err))
	}
	if err := checkOpenedStoreRoot(r, ps); err != nil {
		_ = r.Close()
		return nil, fmt.Errorf("localdebt store %q: %w", filepath.Base(dir), err)
	}
	afterStoreRootOpened()
	return &rootedStore{dir: dir, root: r, rel: ps.rel, ps: ps}, nil
}

// withRootedStore runs fn under the store lock with the store's rootedStore,
// opened once the lock is held and closed when fn returns.
func withRootedStore(dir, session string, fn func(s *rootedStore) error) error {
	return withLock(dir, session, func() error {
		s, err := openRootedStore(dir)
		if err != nil {
			return err
		}
		defer s.Close()
		return fn(s)
	})
}

// Close releases the repository root handle, if there is one.
func (s *rootedStore) Close() {
	if s.root != nil {
		_ = s.root.Close()
	}
}

// name maps the store-relative name to what an operation takes: a name under
// the repository root, or a pathname.
func (s *rootedStore) name(name string) string {
	if s.root != nil {
		return filepath.Join(s.rel, name)
	}
	return filepath.Join(s.dir, name)
}

// path is the pathname of a store-relative name, for test hooks and messages
// that need one; nothing is opened through it.
func (s *rootedStore) path(name string) string {
	return filepath.Join(s.dir, name)
}

// ensureDir creates the store directory: under the root for a project-tier
// store, by the grandparent rule (ensureStoreDir) otherwise.
func (s *rootedStore) ensureDir() error {
	if s.root == nil {
		return ensureStoreDir(s.dir)
	}
	return mkdirProjectStore(s.root, s.dir, s.ps)
}

func (s *rootedStore) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	if s.root != nil {
		return s.root.OpenFile(s.name(name), flag, perm)
	}
	return os.OpenFile(s.name(name), flag, perm)
}

func (s *rootedStore) WriteFile(name string, data []byte, perm fs.FileMode) error {
	if s.root != nil {
		return s.root.WriteFile(s.name(name), data, perm)
	}
	return os.WriteFile(s.name(name), data, perm)
}

func (s *rootedStore) ReadFile(name string) ([]byte, error) {
	if s.root != nil {
		return s.root.ReadFile(s.name(name))
	}
	return os.ReadFile(s.name(name))
}

func (s *rootedStore) ReadDir(name string) ([]fs.DirEntry, error) {
	if s.root == nil {
		return os.ReadDir(s.name(name))
	}
	f, err := s.root.Open(s.name(name))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	// Sorted by name like os.ReadDir: the read paths fold in file order.
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, err
}

func (s *rootedStore) Stat(name string) (fs.FileInfo, error) {
	if s.root != nil {
		return s.root.Stat(s.name(name))
	}
	return os.Stat(s.name(name))
}

func (s *rootedStore) Lstat(name string) (fs.FileInfo, error) {
	if s.root != nil {
		return s.root.Lstat(s.name(name))
	}
	return os.Lstat(s.name(name))
}

func (s *rootedStore) Mkdir(name string, perm fs.FileMode) error {
	if s.root != nil {
		return s.root.Mkdir(s.name(name), perm)
	}
	return os.Mkdir(s.name(name), perm)
}

func (s *rootedStore) MkdirAll(name string, perm fs.FileMode) error {
	if s.root != nil {
		return s.root.MkdirAll(s.name(name), perm)
	}
	return os.MkdirAll(s.name(name), perm)
}

func (s *rootedStore) Remove(name string) error {
	if s.root != nil {
		return s.root.Remove(s.name(name))
	}
	return os.Remove(s.name(name))
}

func (s *rootedStore) RemoveAll(name string) error {
	if s.root != nil {
		return s.root.RemoveAll(s.name(name))
	}
	return os.RemoveAll(s.name(name))
}

func (s *rootedStore) Rename(oldname, newname string) error {
	if s.root != nil {
		return s.root.Rename(s.name(oldname), s.name(newname))
	}
	return os.Rename(s.name(oldname), s.name(newname))
}

// CreateTemp is os.CreateTemp in the store-relative directory sub: a new 0600
// file opened read-write, named pattern with its last "*" replaced by a random
// number. It returns the file and its store-relative name.
func (s *rootedStore) CreateTemp(sub, pattern string) (*os.File, string, error) {
	if s.root == nil {
		f, err := os.CreateTemp(s.name(sub), pattern)
		if err != nil {
			return nil, "", err
		}
		return f, filepath.Join(sub, filepath.Base(f.Name())), nil
	}
	prefix, suffix := pattern, ""
	if i := strings.LastIndex(pattern, "*"); i >= 0 {
		prefix, suffix = pattern[:i], pattern[i+1:]
	}
	for try := 0; try < 10000; try++ {
		name := filepath.Join(sub, prefix+strconv.FormatUint(uint64(rand.Uint32()), 10)+suffix)
		f, err := s.root.OpenFile(s.name(name), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		return f, name, nil
	}
	return nil, "", &os.PathError{Op: "createtemp", Path: s.name(filepath.Join(sub, pattern)), Err: fs.ErrExist}
}

// monthFromRunID derives the YYYY-MM month file stem from a run_id whose prefix is
// an RFC3339 timestamp (e.g. "2026-06-14T10:00:00Z-abc123" -> "2026-06"). The month
// drives monthly JSONL rotation, so all records from one run share a file. A run_id
// that does not start with a valid YYYY-MM prefix is rejected rather than silently
// bucketed into a wrong/empty month or used to escape the store directory.
func monthFromRunID(runID string) (string, error) {
	if len(runID) < 7 || !monthRe.MatchString(runID[:7]) {
		return "", fmt.Errorf("cannot derive month from run_id %q (expected YYYY-MM prefix)", runID)
	}
	return runID[:7], nil
}

// ManualRunID builds the synthetic run_id for an item filed by `atcr debt add`,
// which has no reconcile run behind it to supply one. It mirrors the resolution
// path's existing <RFC3339>-<suffix> construction (cli/debt_resolve.go), so for any
// timestamp in the four-digit-year range the result carries the YYYY-MM prefix
// monthFromRunID requires and a manual entry lands in the correct month shard
// instead of failing the append outright.
//
// The year is VALIDATED here, at the boundary, not merely documented: years
// outside 1-9999 format through RFC3339 as "10000-01-…" or "-0001-01-…" — neither
// matches monthRe, so Append would reject the record — and the zero time.Time
// formats as "0001-01-…", which monthRe ACCEPTS, silently creating a permanent
// phantom .atcr/debt/0001-01.jsonl shard. The (string, error) signature makes the
// precondition enforceable rather than trusting every caller to read a comment
// (TD internal/localdebt/paths.go:51; the "callers validate" doc-only stance this
// replaces).
//
// ts is normalized to UTC before formatting, so a local instant just past midnight
// on the 1st is filed under the month it actually belongs to. The -manual suffix
// keeps a manual entry's provenance legible in the raw JSONL as well as in the
// record's origin field, where a reconcile run_id instead ends in the review
// directory's base name.
func ManualRunID(ts time.Time) (string, error) {
	if ts.IsZero() {
		return "", fmt.Errorf("cannot build a manual run_id from the zero time (it would shard as the phantom 0001-01 month)")
	}
	if y := ts.Year(); y < 1 || y > 9999 {
		return "", fmt.Errorf("cannot build a manual run_id for year %d: outside the four-digit range 1-9999", y)
	}
	return ts.UTC().Format(time.RFC3339) + "-manual", nil
}

// RedactPathErr is basePathErr for callers outside this package that build their
// own store read paths (cli's two-pass debt-resolve hydration). The package's
// SECURITY contract — a surfaced *os.PathError is reduced to its base name so an
// absolute, username-bearing path never reaches a diagnostic sink or an error
// string (see ReadOpts in store.go) — binds those callers too, and re-implementing
// the reduction outside the package is how it drifts.
func RedactPathErr(err error) error {
	return basePathErr(err)
}

// basePathErr reduces an *os.PathError's path to its base name so an absolute store
// path (which may embed a username) is not embedded in an error that could reach an
// unredacted diagnostics sink. The operational Op and underlying Err are preserved;
// non-PathError errors pass through unchanged. Mirrors internal/scorecard/store.go.
func basePathErr(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		clone := *pe
		clone.Path = filepath.Base(pe.Path)
		return &clone
	}
	return err
}
