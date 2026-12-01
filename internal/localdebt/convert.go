package localdebt

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// Conversion (Epic 92 T3) moves a store's month shards to the event layout
// (events.go), one way: every record of a month shard becomes its own event file,
// holding the shard line byte for byte, and the shard is removed. The store is
// opted in, so every later write is an event too.
//
// No record is lost, and that is checked rather than assumed: the run folds the
// store before, folds what the store would be after (the shards it keeps plus every
// event, the new ones included, read back from disk), and removes no shard unless
// the two folds are identical. Order is the one thing the event layout cannot keep:
// a month shard breaks a full tie (one id, one timestamp, one status) by line order,
// the event layout by file name, so a store holding such a tie can fold differently
// after conversion. Then the run refuses with ErrFoldChanged and changes nothing.
// `atcr debt compact` clears most ties by folding the item to one record, but not
// when the tied records are resolutions with different reasons: compaction keeps
// every reason, so that store stays on month shards until a line is removed by hand.
//
// A shard holding something this binary cannot carry into an event file is left
// whole: a corrupt or over-long line, a record from a newer atcr, or a record whose
// id or timestamp cannot name an event file. So is a .jsonl file that is not a
// month shard. Its records stay where they are and every read path keeps folding
// them (shard.go RecordFiles); the run reports each one and why.
//
// The run is staged so a crash cannot leave a record twice. New events are written
// to <store>/.convert/ (no read path looks there), the fold is checked over them,
// and only then is the COMMIT journal written, naming the shards to remove. Past
// that point the plan is verified and the run only finishes it: rename each staged
// event into items/, remove each named shard, remove .convert/. The next run finishes
// a COMMIT left by a crash (Resumed), and throws away staging that never got one.
//
// A run that dies while finishing leaves records in both a shard and an event file,
// so every read would count them twice. The next read finishes the plan instead of
// waiting for the next conversion: ReadAll and StreamSummaries take the store lock
// for it (finishPendingConversion), and Compact and the justification backfill,
// which already hold the lock, finish it there (finishPendingConversionLocked).
// The lock is not reentrant, so a caller holding it reads with readAllLocked.
//
// A dry run writes nothing to the store, so it stages in dryRunStaging instead: a
// 0700 directory of the user cache dir named for the store. The store lock makes it
// one run's at a time, so every run, dry or real, removes the copy a crashed dry run
// left there.
const (
	convertSubdir  = ".convert"
	convertJournal = "COMMIT"
)

// ErrFoldChanged is returned when converting would make the store fold to different
// effective records. Nothing was changed.
var ErrFoldChanged = errors.New("converting would change how the store folds")

// convertAfterCommit is a test hook run after the COMMIT journal is written and
// before the plan is finished; an error stops the run there, as a crash would.
var convertAfterCommit func() error

// convertAfterStage is a test hook run with the staging directory once every event
// of the plan is staged there.
var convertAfterStage func(stageDir string)

// ConvertResult reports what a Convert or ConvertPlan call did, or would do.
type ConvertResult struct {
	// StoreFound is false when dir holds no record file at all.
	StoreFound bool
	// Records is the number of month-shard records moved into event files.
	Records int
	// Shards names the month shard files converted (and removed, unless planned).
	Shards []string
	// Kept lists the .jsonl files left in place, each with the reason.
	Kept []KeptShard
	// Items is the number of effective records, the same before and after.
	Items int
	// Resumed is true when the run first finished an interrupted conversion.
	Resumed bool
	// OptedIn is true when the run opted the store in to the event layout (or, for
	// a plan, would): every later write is an event file, even when no shard
	// converted. A store already opted in is not opted in again.
	OptedIn bool
}

// KeptShard is one .jsonl file a conversion leaves in place.
type KeptShard struct {
	Name   string
	Reason string
}

// Convert converts the store at dir to the event layout; see the package comment
// above. It runs under the store lock, so no append lands mid-conversion. On an
// error the result still reports what the run did; OptedIn in particular is true
// when the run opted the store in before it failed.
func Convert(dir string, opts ReadOpts) (ConvertResult, error) {
	return convert(dir, opts, false)
}

// ConvertPlan reports what Convert would do, writing nothing to the store: the same
// plan and the same fold check, staged in a temporary directory outside it.
func ConvertPlan(dir string, opts ReadOpts) (ConvertResult, error) {
	return convert(dir, opts, true)
}

func convert(dir string, opts ReadOpts, dryRun bool) (ConvertResult, error) {
	var res ConvertResult
	// Sampled before the lock, which creates the store dir (as Compact does). A
	// store with no record file is absent only when no conversion journal is there
	// either: a check that fails is reported by the locked run.
	if storeAbsent(dir) {
		return res, nil
	}
	// mayOptIn is set before each step that can opt the store in, so a failed run
	// reports an opt-in only when it made one, decided under the lock: after it, a
	// later writer may have opted the store in.
	var mayOptIn bool
	err := withRootedStore(dir, "convert", func(s *rootedStore) (err error) {
		res.StoreFound = true
		res.OptedIn = !usesEventLayoutIn(s)
		defer func() {
			if err != nil {
				res.OptedIn = res.OptedIn && mayOptIn && usesEventLayoutIn(s)
			}
		}()
		// The copy a crashed dry run left behind. A real run needs no cache dir, so
		// one it cannot name has no copy to remove.
		dryStage, stageErr := dryRunStaging(dir)
		if stageErr == nil {
			_ = os.RemoveAll(dryStage)
		} else if dryRun {
			return fmt.Errorf("staging localdebt conversion: %w", stageErr)
		}
		pending, err := conversionPendingIn(s)
		if err != nil {
			return err
		}
		if pending {
			if dryRun {
				return errConversionPending
			}
			mayOptIn = true
			if err := finishConversion(s); err != nil {
				return err
			}
			res.Resumed = true
		} else if !dryRun {
			if err := s.RemoveAll(convertSubdir); err != nil {
				return fmt.Errorf("removing unfinished localdebt conversion: %w", basePathErr(err))
			}
		}

		// Every read that decides what is staged, published or removed goes through
		// s, the tree those changes land in (epic 168 F1).
		before, err := readAllIn(s, opts)
		if err != nil {
			return err
		}
		res.Items = len(FoldRecords(before))
		plan, err := planConversion(s)
		if err != nil {
			return err
		}
		res.Shards, res.Kept, res.Records = plan.shards, plan.kept, len(plan.events)
		if len(plan.shards) == 0 {
			if dryRun {
				return nil
			}
			mayOptIn = true
			return enableEventLayoutLocked(s)
		}

		// A real run stages in the store, through s; a dry run in the user cache
		// dir, which is no store path and stays a pathname.
		stageDir := s.path(convertSubdir)
		stage := storeFile{s: s, name: convertSubdir}
		if dryRun {
			stageDir = dryStage
			stage = storeFile{s: &rootedStore{dir: dryStage}}
			if err := os.MkdirAll(filepath.Dir(stageDir), 0o700); err != nil {
				return fmt.Errorf("staging localdebt conversion: %w", basePathErr(err))
			}
			if err := os.Mkdir(stageDir, 0o700); err != nil {
				return fmt.Errorf("staging localdebt conversion: %w", basePathErr(err))
			}
			defer func() { _ = os.RemoveAll(stageDir) }()
		} else if err := s.MkdirAll(convertSubdir, 0o700); err != nil {
			return fmt.Errorf("staging localdebt conversion: %w", basePathErr(err))
		}
		discard := func(err error) error {
			if !dryRun {
				_ = s.RemoveAll(convertSubdir)
			}
			return err
		}
		for _, ev := range plan.events {
			var err error
			if dryRun {
				err = os.WriteFile(filepath.Join(stageDir, ev.name), ev.line, 0o600)
			} else {
				err = s.WriteFile(filepath.Join(convertSubdir, ev.name), ev.line, 0o600)
			}
			if err != nil {
				return discard(fmt.Errorf("staging localdebt event: %w", basePathErr(err)))
			}
		}
		if convertAfterStage != nil {
			convertAfterStage(stageDir)
		}

		files, err := convertedFiles(s, plan.shards, stage)
		if err != nil {
			return discard(err)
		}
		after, err := readStoreFiles(files, ReadOpts{Writer: io.Discard})
		if err != nil {
			return discard(err)
		}
		if ids := foldDiff(before, after); len(ids) > 0 {
			return discard(foldChangedError(ids))
		}
		if dryRun {
			return nil
		}

		mayOptIn = true
		if err := enableEventLayoutLocked(s); err != nil {
			return discard(err)
		}
		if err := writeConvertJournal(s, plan.shards); err != nil {
			return discard(err)
		}
		if convertAfterCommit != nil {
			if err := convertAfterCommit(); err != nil {
				return err
			}
		}
		if err := finishConversion(s); err != nil {
			return fmt.Errorf("%w; the conversion is verified and committed, run `atcr debt convert` again to finish it", err)
		}
		return nil
	})
	return res, err
}

// dryRunStaging is where a dry run on the store at dir stages its events:
// <user cache dir>/atcr/debt-convert/<hash of the store's absolute path>.
func dryRunStaging(dir string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(cache, "atcr", "debt-convert", hex.EncodeToString(sum[:8])), nil
}

// conversionPlan is what a conversion would move: the month shards it converts, the
// event file each of their records becomes, and the .jsonl files it keeps.
type conversionPlan struct {
	shards []string
	events []stagedEvent
	kept   []KeptShard
}

type stagedEvent struct {
	name string
	line []byte
}

// planConversion classifies every .jsonl file in the store, read through s. A
// month shard converts only when every line in it decodes and names an event
// file; anything less and the whole shard is kept, so a conversion never removes
// a line it did not carry.
func planConversion(s *rootedStore) (conversionPlan, error) {
	var plan conversionPlan
	shards, err := s.shardFiles()
	if err != nil {
		return plan, err
	}
	for _, name := range shards {
		keep := func(reason string) { plan.kept = append(plan.kept, KeptShard{Name: name, Reason: reason}) }
		if !monthRe.MatchString(strings.TrimSuffix(name, shardExt)) {
			keep("not a month shard")
			continue
		}
		events, reason, err := shardEvents(s, name)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return plan, basePathErr(err)
		}
		if reason != "" {
			keep(reason)
			continue
		}
		plan.shards = append(plan.shards, name)
		plan.events = append(plan.events, events...)
	}
	return plan, nil
}

// shardEvents returns the event file each record of the month shard name in s
// becomes, in line order, or the reason the shard cannot convert.
func shardEvents(s *rootedStore, name string) (events []stagedEvent, reason string, err error) {
	var newer int
	var lines [][]byte
	recs, health, err := scanShardIn(s, name, ReadOpts{Writer: io.Discard},
		func([]byte) { newer++ },
		func(line []byte) { lines = append(lines, line) })
	if err != nil {
		return nil, "", err
	}
	switch {
	case health.unrepresentable:
		return nil, "holds a line too long to read", nil
	case health.malformed:
		return nil, "holds a line that is not a valid record", nil
	case newer > 0:
		return nil, "holds a record written by a newer atcr", nil
	}
	events = make([]stagedEvent, 0, len(recs))
	for i, r := range recs {
		line := append(lines[i], '\n')
		evName, err := eventFileName(r, line)
		if err != nil {
			return nil, "holds a record whose id or timestamp cannot name an event file", nil
		}
		events = append(events, stagedEvent{name: evName, line: line})
	}
	return events, "", nil
}

// convertedFiles lists the record files the store s would hold after the
// conversion, in RecordFiles order: the month shards it keeps, then every event
// file, existing and staged in the directory stage names, by name. A staged event
// whose name already exists in items/ is the same bytes (the name hashes them), so
// it is listed once.
func convertedFiles(s *rootedStore, converted []string, stage storeFile) ([]storeFile, error) {
	gone := map[string]bool{}
	for _, name := range converted {
		gone[name] = true
	}
	shards, err := s.shardFiles()
	if err != nil {
		return nil, err
	}
	var files []storeFile
	for _, name := range shards {
		if !gone[name] {
			files = append(files, storeFile{s: s, name: name})
		}
	}
	events, err := s.eventFiles()
	if err != nil {
		return nil, err
	}
	byName := map[string]storeFile{}
	for _, name := range events {
		byName[filepath.Base(name)] = storeFile{s: s, name: name}
	}
	staged, err := stage.s.ReadDir(stage.name)
	if err != nil {
		return nil, fmt.Errorf("reading localdebt conversion staging: %w", basePathErr(err))
	}
	for _, e := range staged {
		if _, ok := byName[e.Name()]; !ok && IsEventEntry(e) {
			byName[e.Name()] = storeFile{s: stage.s, name: filepath.Join(stage.name, e.Name())}
		}
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		files = append(files, byName[n])
	}
	return files, nil
}

// foldDiff returns, sorted, the ids whose effective record differs between the two
// record sets, including an id present in only one of them.
func foldDiff(before, after []Record) []string {
	sig := func(recs []Record) map[string]string {
		m := map[string]string{}
		for _, r := range FoldRecords(recs) {
			b, err := json.Marshal(r)
			if err != nil {
				m[r.ID] = "unencodable: " + err.Error()
				continue
			}
			m[r.ID] = string(b)
		}
		return m
	}
	b, a := sig(before), sig(after)
	var ids []string
	for id, v := range b {
		if a[id] != v {
			ids = append(ids, id)
		}
	}
	for id := range a {
		if _, ok := b[id]; !ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// someNames lists the first five names, and how many more there are.
func someNames(names []string) string {
	shown := names
	if len(shown) > 5 {
		shown = shown[:5]
	}
	more := ""
	if len(names) > len(shown) {
		more = fmt.Sprintf(" and %d more", len(names)-len(shown))
	}
	return strings.Join(shown, ", ") + more
}

func foldChangedError(ids []string) error {
	return fmt.Errorf("%w for %d item(s): %s; nothing was changed. Records of one item with the same "+
		"timestamp and status keep their line order in a month shard but not in the event layout. "+
		"`atcr debt compact` clears most ties: run `atcr debt compact`, then convert again. Tied "+
		"resolutions with different reasons survive compaction; remove the unwanted line from its month "+
		"shard by hand, or keep the store on month shards",
		ErrFoldChanged, len(ids), someNames(ids))
}

// writeConvertJournal commits a verified plan: the COMMIT file naming the shards to
// remove, written to a temp name in the store's staging directory and renamed so
// it is whole or absent.
func writeConvertJournal(s *rootedStore, shards []string) error {
	b, err := json.Marshal(shards)
	if err != nil {
		return fmt.Errorf("writing localdebt conversion journal: %w", err)
	}
	tmp := filepath.Join(convertSubdir, "."+convertJournal+".tmp")
	if err := s.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("writing localdebt conversion journal: %w", basePathErr(err))
	}
	if err := s.Rename(tmp, filepath.Join(convertSubdir, convertJournal)); err != nil {
		return fmt.Errorf("writing localdebt conversion journal: %w", quotedPathErr(err))
	}
	return nil
}

// errConversionPending is a dry run's answer to a committed conversion it may not
// finish: its counts would include every record of the plan twice.
var errConversionPending = errors.New("an interrupted conversion is pending; run `atcr debt convert` without --dry-run to finish it")

// conversionPending reports, by pathname, whether the store at dir holds a
// committed conversion that is not finished; conversionPendingIn asks s. Only a journal that does not exist means none is pending: a
// journal that cannot be checked (EACCES, say) may name a committed plan whose
// records every read would count twice, so it is an error, and it names the
// .convert directory a user can remove to read the store again. A .convert that is
// not a directory (ENOTDIR) holds no journal.
func conversionPending(dir string) (bool, error) {
	return conversionPendingIn(&rootedStore{dir: dir})
}

// conversionPendingIn is conversionPending for the journal in s.
func conversionPendingIn(s *rootedStore) (bool, error) {
	_, err := s.Lstat(filepath.Join(convertSubdir, convertJournal))
	switch {
	case err == nil:
		return true, nil
	case os.IsNotExist(err), errors.Is(err, syscall.ENOTDIR):
		return false, nil
	}
	staging := filepath.Join(filepath.Base(s.dir), convertSubdir)
	return false, fmt.Errorf("checking for an interrupted localdebt conversion: %w; until %s can be read, "+
		"its records may be counted twice, so the store is not read. Removing %s abandons the interrupted "+
		"conversion", basePathErr(err), staging, staging)
}

// finishPendingConversion finishes a committed conversion for a read path that does
// not hold the store lock. A plan it cannot finish is reported to w and returned as
// unfinished, and the store is read as it stands, so a read-only store still reads.
// A journal it cannot check, before the lock or again under it, is returned: it
// cannot tell whether the store reads every record once.
func finishPendingConversion(dir string, w io.Writer) (unfinished bool, err error) {
	pending, err := conversionPending(dir)
	if err != nil || !pending {
		return false, err
	}
	var checkErr error
	err = withRootedStore(dir, "convert-finish", func(s *rootedStore) error {
		pending, err := conversionPendingIn(s)
		if err != nil {
			checkErr = err
			return nil
		}
		if !pending {
			return nil
		}
		if err := finishConversion(s); err != nil {
			return fmt.Errorf("finishing an interrupted localdebt conversion: %w", err)
		}
		return nil
	})
	if checkErr != nil {
		return false, checkErr
	}
	if err != nil {
		_, _ = fmt.Fprintf(diagWriter(w), "localdebt: an interrupted conversion could not be finished (%v); "+
			"some records may be counted twice until `atcr debt convert` finishes it\n", err)
		return true, nil
	}
	return false, nil
}

// finishPendingConversionLocked finishes a committed conversion under the store
// lock the caller holds, opening a rootedStore for it when one is pending.
func finishPendingConversionLocked(dir string) error {
	pending, err := conversionPending(dir)
	if err != nil || !pending {
		return err
	}
	s, err := openRootedStore(dir)
	if err != nil {
		return err
	}
	defer s.Close()
	return finishPendingConversionIn(s)
}

// finishPendingConversionIn is finishPendingConversionLocked for a caller that
// already holds the store's rootedStore.
func finishPendingConversionIn(s *rootedStore) error {
	pending, err := conversionPendingIn(s)
	if err != nil || !pending {
		return err
	}
	if err := finishConversion(s); err != nil {
		return fmt.Errorf("finishing an interrupted localdebt conversion: %w", err)
	}
	return nil
}

// finishConversion carries out a committed plan. Every step is safe to repeat, so a
// run that dies here is finished by the next one: publish the staged events, then
// remove the named shards, then the staging directory and its journal. It first
// checks that every record of each named shard has its event staged or in items/
// (checkConversionEvents), and changes nothing when one is missing. The journal
// is read, and every change made, through s.
func finishConversion(s *rootedStore) error {
	b, err := s.ReadFile(filepath.Join(convertSubdir, convertJournal))
	if err != nil {
		return fmt.Errorf("reading localdebt conversion journal: %w", basePathErr(err))
	}
	var shards []string
	if err := json.Unmarshal(b, &shards); err != nil {
		return fmt.Errorf("reading localdebt conversion journal: %w", err)
	}
	// The journal sits in the store, which may be a shared repository: only a bare
	// month shard name is ever removed, never a path.
	for _, s := range shards {
		if s != filepath.Base(s) || !monthRe.MatchString(strings.TrimSuffix(s, shardExt)) || !strings.HasSuffix(s, shardExt) {
			return fmt.Errorf("localdebt conversion journal names %q, which is not a month shard", s)
		}
	}
	if err := checkConversionEvents(s, shards); err != nil {
		return err
	}
	if err := enableEventLayoutLocked(s); err != nil {
		return err
	}
	staged, err := s.ReadDir(convertSubdir)
	if err != nil {
		return fmt.Errorf("reading localdebt conversion staging: %w", basePathErr(err))
	}
	for _, e := range staged {
		if !IsEventEntry(e) {
			continue
		}
		if err := s.Rename(filepath.Join(convertSubdir, e.Name()), filepath.Join(itemsSubdir, e.Name())); err != nil {
			return fmt.Errorf("publishing localdebt event: %w", quotedPathErr(err))
		}
	}
	for _, shard := range shards {
		if err := s.Remove(shard); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("removing converted localdebt shard: %w", basePathErr(err))
		}
	}
	if err := s.RemoveAll(convertSubdir); err != nil {
		return fmt.Errorf("removing localdebt conversion staging: %w", basePathErr(err))
	}
	return nil
}

// checkConversionEvents refuses a committed plan that would lose a record: the
// journal names only shards, so the events of each are derived again from the shard
// itself, and each must be staged or already in items/. A COMMIT can arrive without
// its staged events (a partial `git add`, a merge that kept it, a synced shared
// store), and a shard can change after its plan was committed. A shard already gone
// has nothing left to lose. The shards are read, and the staged and published
// events looked up, through st, where finishConversion moves and removes them: a
// shard missing from a re-pointed path is not missing from st (epic 168 F1).
func checkConversionEvents(st *rootedStore, shards []string) error {
	var problems []string
	for _, s := range shards {
		events, reason, err := shardEvents(st, s)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("checking localdebt conversion: %w", basePathErr(err))
		}
		if reason != "" {
			problems = append(problems, fmt.Sprintf("%s changed after the conversion was committed: it %s", s, reason))
			continue
		}
		var missing []string
		for _, ev := range events {
			if !isRegularFile(st, filepath.Join(convertSubdir, ev.name)) && !isRegularFile(st, filepath.Join(itemsSubdir, ev.name)) {
				missing = append(missing, ev.name)
			}
		}
		if len(missing) > 0 {
			problems = append(problems, fmt.Sprintf("%d event(s) of %s are neither staged nor in %s/: %s",
				len(missing), s, itemsSubdir, someNames(missing)))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("the committed localdebt conversion would lose records: %s; no shard was removed. "+
		"Remove the store's %s/ directory to abandon the conversion (the shards keep every record), "+
		"then run `atcr debt convert` again", strings.Join(problems, "; "), convertSubdir)
}

// isRegularFile reports whether the store-relative name is a regular file in s. A
// directory or symlink under an event's name is not that event: the publish loop
// skips a directory, and a symlink can point anywhere, or nowhere.
func isRegularFile(s *rootedStore, name string) bool {
	fi, err := s.Lstat(name)
	return err == nil && fi.Mode().IsRegular()
}
