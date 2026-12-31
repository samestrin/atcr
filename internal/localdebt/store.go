package localdebt

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"
)

// maxLineBytes bounds a single JSONL line on read. Records are ~500 bytes; 1 MiB is
// a generous cap that prevents a corrupt/oversized line from allocating an unbounded
// reader buffer.
const maxLineBytes = 1 << 20

// MaxRecordBytes is maxLineBytes exported for WRITERS: the largest encoded record
// (JSON plus its newline) any reader of this store will ever see. A writer that
// exceeds it produces a line every read path skips — the record is written,
// invisible forever, and its shard is permanently protected from compaction
// (Compact preserves shards holding an unreadable line). Callers that accept
// unbounded free text — `atcr debt add`, whose wizard scanner is itself
// configured for 1 MiB lines — check the encoded size against this before
// appending, the way `debt resolve --reason` bounds its justification.
const MaxRecordBytes = maxLineBytes

// ReadOpts carries read-path options. Writer is the sink for operational
// diagnostics emitted while reading (malformed records, over-long lines); a nil
// Writer defaults to os.Stderr so a zero ReadOpts keeps prior behavior. Writer must
// be safe for the caller's concurrency model; the package does not synchronize
// writes to it.
//
// SECURITY: diagnostics and wrapped errors may embed the store path. The read path
// reduces *os.PathError paths to their base name (basePathErr) for this reason,
// matching the write path. Before routing Writer to any non-local sink, scrub
// absolute paths and avoid echoing raw error strings.
//
// The contract binds RAW PATH STRINGS too, not only *os.PathError: a diagnostic that
// formats a path it holds as a plain string reduces it to its base name explicitly
// (withLock's lock path, lock_unix.go:68, lock_windows.go:82 and lock_other.go:83; the root-resolution warnings that render a
// manifest-recorded root, root.go).
//
// The "paths are repo-relative today" assumption this note used to rest on NO LONGER
// HOLDS. Since Plan 35.13 T6 the store dir is DefaultDir(ResolveStoreRoot(...)), and
// both the explicit and manifest tiers resolve to ABSOLUTE paths — so a leaked path
// can now contain a username (~/…) in ordinary operation, not only hypothetically.
// The diagnostics that format a raw `path` string directly (the malformed-record,
// schema-version and over-long-line warnings here and in streaming.go) are therefore
// handed a base name rather than the path: scanShard and streamSummaryFile reduce it
// once per shard and pass that display name to the decoders, which never see the
// absolute path at all.
type ReadOpts struct {
	Writer io.Writer
	// Result, when non-nil, is reset and filled by the read (ReadAll,
	// StreamSummaries, ReadSummaries): what a caller must know about the records
	// beyond the diagnostic lines, which it may discard.
	Result *ReadResult
}

// ReadResult is what a read reports about the records it returned.
type ReadResult struct {
	// ConversionUnfinished is set when the store holds a committed conversion the
	// read could not finish: the store is read as it stands, so a record may be
	// counted twice, once from its month shard and once from its event file, until
	// `atcr debt convert` finishes it.
	ConversionUnfinished bool
}

// finishPendingConversionForRead finishes a committed conversion before a read and
// records in opts.Result whether one was left that could not be finished.
func finishPendingConversionForRead(dir string, opts ReadOpts) error {
	unfinished, err := finishPendingConversion(dir, opts.Writer)
	if opts.Result != nil {
		*opts.Result = ReadResult{ConversionUnfinished: unfinished}
	}
	return err
}

// FinishPendingConversionForRead is finishPendingConversionForRead for a caller
// that walks the record files itself (RecordFiles, ReadRecords) rather than through
// ReadAll or StreamSummaries: it finishes a committed conversion first, fills
// opts.Result the way those reads do, and must not be called under the store lock.
func FinishPendingConversionForRead(dir string, opts ReadOpts) error {
	return finishPendingConversionForRead(dir, opts)
}

// diagWriter resolves a diagnostics sink: the caller-supplied writer, or os.Stderr
// when nil or a typed nil of any kind.
func diagWriter(w io.Writer) io.Writer {
	if w == nil || isTypedNil(w) {
		return os.Stderr
	}
	return w
}

// isTypedNil reports whether w is a non-nil interface wrapping a nil value. w == nil
// is false for such a value, yet writing to it fails — a panic for a pointer, func,
// map or slice receiver, and a permanent block for a chan — so diagWriter treats it
// as unset and falls back to os.Stderr, upholding the "never fail in a diagnostics
// path" contract.
//
// EVERY nil-able kind is covered, not just Pointer (TD
// internal/localdebt/store.go:57): the guard used to test reflect.Pointer alone while
// its doc claimed the whole contract, so a nil func- or map-kinded writer walked
// straight past it. The bound is still only what reflect can SEE — a non-nil value
// whose Write panics for its own reasons is a caller bug this cannot catch, and the
// doc no longer implies otherwise.
func isTypedNil(w io.Writer) bool {
	switch rv := reflect.ValueOf(w); rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func, reflect.Interface, reflect.UnsafePointer:
		return rv.IsNil()
	default:
		return false
	}
}

// Append writes one record as a single JSONL line to the month file derived from
// rec.RunID, under dir (created lazily with 0700 on first write). The line is
// marshaled to one []byte (record + '\n') and emitted in a single Write to a file
// opened O_APPEND. On Linux/macOS a write() to a regular file opened O_APPEND
// atomically seeks to end-of-file and writes contiguously, so two processes
// appending concurrently never interleave or lose a record — the guarantee is the
// per-write() atomic append for regular files, independent of record size (it is NOT
// the PIPE_BUF bound, which governs pipes/FIFOs). No bufio.Writer is shared across
// records — batching multiple records through one buffered flush would coalesce them
// into a single larger write whose atomicity is not guaranteed, tearing lines under
// concurrency. One Write per record preserves the guarantee. The file is 0600.
// (Portability caveat for non-POSIX append semantics: the accepted TD-004 won't-fix
// stance shared with the other five append-only ledgers.)
//
// A store opted in to the event layout (EnableEventLayout) gets a new event file
// per record instead of a shard line; see events.go.
func Append(dir string, rec Record) error {
	return withRootedStore(dir, "append", func(s *rootedStore) error {
		return appendIn(s, rec, &itemsPrep{})
	})
}

// appendLocked is Append's body without the lock, for a caller that holds the
// store lock (withLock) but no rootedStore: it opens one for this record.
func appendLocked(dir string, rec Record, prep *itemsPrep) error {
	s, err := openRootedStore(dir)
	if err != nil {
		return err
	}
	defer s.Close()
	return appendIn(s, rec, prep)
}

// appendIn writes rec through s. The caller holds the store lock and passes one
// itemsPrep per hold, so the items/ sweep runs once per hold rather than once
// per record (events.go).
func appendIn(s *rootedStore, rec Record, prep *itemsPrep) error {
	month, err := monthFromRunID(rec.RunID)
	if err != nil {
		return err
	}
	// The write gate: an off-enum status must die HERE, before it reaches disk,
	// because past this point it is indistinguishable from open everywhere it
	// matters (ClosedStatusRank ranks it 0; debtStatusBucket renders it open;
	// every terminal predicate misses it) and the store is append-only — no
	// repair pass can rewrite it in place. IsKnownStatus accepts the EMPTY
	// status, so an open record and a legacy pre-status record pass untouched.
	if !IsKnownStatus(rec.Status) {
		return fmt.Errorf("appending localdebt record %q: unknown status %q "+
			"(not a localdebt.Status* value; see IsKnownStatus)", rec.ID, rec.Status)
	}
	// The same gate for the reconciler-feedback annotation, for the same reason:
	// past this point a malformed kind or partner is in an append-only store.
	if rec.ReconcilerFeedback != nil {
		if err := rec.ReconcilerFeedback.validate(rec.ID); err != nil {
			return fmt.Errorf("appending localdebt record %q: invalid reconciler feedback: %w", rec.ID, err)
		}
	}
	// A count below zero is not a count, and once appended it is permanent.
	if rec.Attempts < 0 {
		return fmt.Errorf("appending localdebt record %q: negative attempts %d", rec.ID, rec.Attempts)
	}
	if err := s.ensureDir(); err != nil {
		return fmt.Errorf("creating localdebt dir: %w", err)
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshaling localdebt record: %w", err)
	}
	line = append(line, '\n')

	// An opted-in store writes the record as its own event file instead (events.go).
	if info, err := s.Stat(itemsSubdir); err == nil && info.IsDir() {
		return writeEventLocked(s, rec, line, prep)
	}
	f, err := s.OpenFile(month+".jsonl", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("opening localdebt file: %w", basePathErr(err))
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(line); err != nil {
		return fmt.Errorf("appending localdebt record: %w", basePathErr(err))
	}
	return nil
}

// appendBatch appends recs under ONE withLock acquisition — the per-RUN
// granularity PersistForReconcile needs (TD internal/localdebt/reconcile.go:204).
// Calling Append per record wraps every record in its own lock cycle — an
// os.MkdirAll, a lock-dir mkdir, an owner-file write, and an os.RemoveAll per
// record, roughly 6 syscalls each — and under contention each of N records can
// independently spin up to lockWait, stalling one reconcile N x 45s instead of
// 45s once. The per-record write atomicity the concurrency contract requires is
// unchanged: one marshaled []byte and one os.Write per record, all issued inside
// the same critical section (withLock is not reentrant, so this must NOT call
// Append). Failures are per-record and non-fatal to the batch — mirroring
// PersistForReconcile's continue-on-error loop — and the written count is
// returned so the caller can distinguish a no-op run from a partial one.
func appendBatch(dir string, recs []Record) (int, error) {
	var errs []error
	written := 0
	lockErr := withRootedStore(dir, "append", func(s *rootedStore) error {
		prep := &itemsPrep{}
		for _, rec := range recs {
			if err := appendIn(s, rec, prep); err != nil {
				errs = append(errs, err)
				continue
			}
			written++
		}
		return nil
	})
	if lockErr != nil {
		return 0, lockErr
	}
	return written, errors.Join(errs...)
}

// ReadRecords stream-parses a month JSONL file line-by-line. A malformed line is
// logged and skipped (a corrupt line never aborts the read), so a partially damaged
// file still yields its valid records. A record whose schema_version is newer than
// the current SchemaVersion is also logged and skipped, so a forward-incompatible
// record cannot be misread as the current version. A missing file surfaces as the
// raw os error so callers can phrase their own "no records" guidance via
// os.IsNotExist.
//
// The read is single-pass line-streaming (a bufio.Reader, never the whole file in
// one buffer). Parsed records are materialized into a returned slice; at the
// documented scale (~500 bytes/record) that is trivially cheap and intentional.
func ReadRecords(path string, opts ReadOpts) ([]Record, error) {
	recs, _, err := scanShard(path, opts, nil, nil)
	return recs, err
}

// scanShard is the shared line-scanning core of ReadRecords and the compaction
// read path. When preserve is non-nil it is called with a copy of every line that
// is well-formed but forward-incompatible, in file order, so compaction can carry
// those lines through a rewrite instead of destroying them (see Compact). The copy
// matters: frag aliases the bufio.Reader's internal buffer and is invalidated by
// the next ReadSlice. Malformed lines are never handed to preserve — they are
// corrupt, not merely unreadable by this version. When onRecord is non-nil it is
// called the same way with every line that decoded, in step with the returned
// records, so `debt convert` can move a record's exact bytes (convert.go).
//
// The second return value reports what the scan learned about the shard's health.
// unrepresentable means it holds a line longer than maxLineBytes, skipped by the
// buffer guard before any decode happens and therefore not capturable by preserve
// without abandoning the memory bound the guard exists to enforce. malformed means it
// holds a corrupt line. Either can make a shard unsafe to rewrite — compaction leaves
// it alone rather than rebuild it from the subset it managed to read — though only
// the first does so unconditionally; see readAllPreserving for the malformed rule.
// shardHealth is what one scan learned about a shard beyond its records: whether it
// held a line this reader could not represent at all, and whether it held a line that
// was corrupt. Compaction needs both to decide whether rewriting the shard would
// destroy something.
type shardHealth struct {
	unrepresentable bool // a line longer than maxLineBytes
	malformed       bool // a line that failed to decode
	malformedLines  int  // how many lines failed to decode
}

func scanShard(path string, opts ReadOpts, preserve, onRecord func([]byte)) ([]Record, shardHealth, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, shardHealth{}, err
	}
	defer func() { _ = f.Close() }()
	return scanLines(f, path, opts, preserve, onRecord)
}

// scanShardIn is scanShard for the store-relative name, opened through s: a
// locked operation reads the tree it then writes (rootedStore).
func scanShardIn(s *rootedStore, name string, opts ReadOpts, preserve, onRecord func([]byte)) ([]Record, shardHealth, error) {
	f, err := s.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return nil, shardHealth{}, err
	}
	defer func() { _ = f.Close() }()
	return scanLines(f, name, opts, preserve, onRecord)
}

// scanLines is scanShard's body over the open file f, named path.
func scanLines(f io.Reader, path string, opts ReadOpts, preserve, onRecord func([]byte)) ([]Record, shardHealth, error) {
	w := diagWriter(opts.Writer)
	// Diagnostics name the shard by its BASE NAME only. The store dir is now
	// DefaultDir(ResolveStoreRoot(...)) and both the explicit and manifest tiers
	// resolve to absolute paths, so formatting `path` verbatim prints a
	// username-bearing path into a sink the MCP path routes to server stderr
	// (TD internal/localdebt/store.go:203). The base name is what a human needs
	// anyway — WHICH shard is damaged.
	shard := filepath.Base(path)

	var recs []Record
	var health shardHealth
	// A bufio.Reader (not bufio.Scanner) is used so a single over-long line can be
	// drained and skipped rather than terminating the read: bufio.Scanner's
	// ErrTooLong is terminal and cannot resume, so one oversized line would abort the
	// whole read (and, via ReadAll, every month). The buffer is sized to maxLineBytes
	// so ReadSlice flags only a line past that cap.
	br := bufio.NewReaderSize(f, maxLineBytes)
	for {
		frag, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			// Line exceeds maxLineBytes: discard the buffered prefix, drain the rest
			// without buffering it, warn, and continue with the next line. The line is
			// deliberately not captured — buffering it is exactly what the cap forbids
			// — so the shard is flagged unrepresentable instead, and compaction leaves
			// it whole rather than rewriting it without this line.
			health.unrepresentable = true
			_, _ = fmt.Fprintf(w, msgOverLongLine, maxLineBytes, shard)
			if derr := drainLine(br); derr != nil {
				if derr == io.EOF {
					break
				}
				return recs, health, fmt.Errorf("reading localdebt file: %w", derr)
			}
			continue
		}
		if line := bytes.TrimSpace(frag); len(line) > 0 {
			switch r, outcome := decodeRecord(line, shard, w); outcome {
			case decodeOK:
				recs = append(recs, r)
				if onRecord != nil {
					onRecord(bytes.Clone(line))
				}
			case decodeForwardIncompatible:
				if preserve != nil {
					preserve(bytes.Clone(line))
				}
			case decodeMalformed:
				health.malformed = true
				health.malformedLines++
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return recs, health, fmt.Errorf("reading localdebt file: %w", err)
		}
	}
	return recs, health, nil
}

// decodeOutcome classifies what happened to one JSONL line on the read path. The
// distinction matters to compaction: a forward-incompatible line is valid data this
// binary cannot yet interpret and must survive a rewrite, whereas a malformed line
// is corrupt and compaction is where it gets cleaned up.
type decodeOutcome int

const (
	// decodeOK: the line parsed into a usable Record.
	decodeOK decodeOutcome = iota
	// decodeMalformed: the line is corrupt or missing a required field.
	decodeMalformed
	// decodeForwardIncompatible: the line is well-formed but carries a
	// schema_version newer than this binary understands.
	decodeForwardIncompatible
)

// decodeRecord parses one trimmed JSONL line into a Record, applying the
// malformed-skip and schema-version-skip rules. The outcome is decodeOK when the
// returned Record is usable; otherwise a warning has already been emitted to w and
// the caller decides what to do with the raw line (see decodeOutcome).
//
// shard is a DISPLAY name, already reduced to its base name by the caller — it is
// only ever formatted into a warning, and the store path is absolute in ordinary
// operation (see the SECURITY note on ReadOpts).
func decodeRecord(line []byte, shard string, w io.Writer) (Record, decodeOutcome) {
	var r Record
	if err := json.Unmarshal(line, &r); err != nil {
		_, _ = fmt.Fprintf(w, "localdebt: "+MsgMalformedSkip+" in %s: %v\n", shard, err)
		return Record{}, decodeMalformed
	}
	// Schema-version negotiation: a record from a newer, forward-incompatible schema
	// must not be unmarshaled into this struct and treated as current — a field
	// rename/semantic change would silently corrupt the backlog. Warn and skip.
	if r.SchemaVersion > SchemaVersion {
		_, _ = fmt.Fprintf(w, "localdebt: skipping record with unsupported schema_version %d (> %d) in %s\n", r.SchemaVersion, SchemaVersion, shard)
		return Record{}, decodeForwardIncompatible
	}
	if r.RunID == "" || r.ID == "" {
		_, _ = fmt.Fprintf(w, "localdebt: "+MsgMalformedSkip+" in %s: missing required field (run_id or id)\n", shard)
		return Record{}, decodeMalformed
	}
	// A hand-edited or foreign-written store can pad these selection fields
	// (Append stores them verbatim); trim them once here so no reader matches,
	// sorts or prints them padded. decodeSummary trims the same fields.
	r.Severity = strings.TrimSpace(r.Severity)
	r.Status = strings.TrimSpace(r.Status)
	r.Category = strings.TrimSpace(r.Category)
	r.Origin = strings.TrimSpace(r.Origin)
	r.Confidence = strings.TrimSpace(r.Confidence)
	return r, decodeOK
}

// drainLine discards bytes from br up to and including the next '\n' (or EOF)
// without buffering them, used to skip the remainder of an over-long line. It
// returns nil when a newline was consumed, or io.EOF / a read error otherwise.
func drainLine(br *bufio.Reader) error {
	for {
		_, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			continue
		}
		return err
	}
}

// ReadAll reads every record file of the store at dir (RecordFiles: the *.jsonl
// month shards in lexical order, so they aggregate chronologically, then the event
// files of the event layout) and returns the concatenated records (malformed lines
// skipped per-file by ReadRecords). A missing directory is empty (nil, nil), not an
// error — the "no backlog yet" state. Other files are ignored. A committed
// conversion left unfinished is finished first (finishPendingConversion), so no
// record is read twice; one that cannot be finished is reported in opts.Result and
// the store is read as it stands. A caller holding the store lock uses
// readAllLocked.
func ReadAll(dir string, opts ReadOpts) ([]Record, error) {
	if err := finishPendingConversionForRead(dir, opts); err != nil {
		return nil, err
	}
	return readAllLocked(dir, opts)
}

// readAllLocked is ReadAll for a caller that holds the store lock, which
// finishPendingConversion would wait on: withLock is not reentrant.
func readAllLocked(dir string, opts ReadOpts) ([]Record, error) {
	// A non-ENOENT ReadDir failure (e.g. a permission error) can carry an absolute
	// dir path; RecordFiles reduces it to its base name so a username-bearing path is
	// never embedded (matching the write path). The per-file ReadRecords error is
	// redacted the same way in readRecordFiles.
	files, err := RecordFiles(dir)
	if err != nil {
		return nil, err
	}
	return readRecordFiles(files, opts)
}

// readAllIn is readAllLocked through s, for an operation that writes what it
// read: the records come from the tree s checked, not from whatever dir names now.
func readAllIn(s *rootedStore, opts ReadOpts) ([]Record, error) {
	files, err := s.recordFiles()
	if err != nil {
		return nil, err
	}
	return readStoreFiles(files, opts)
}

// readShardRecords is ReadAll over the month shards alone, for the one caller that
// must tell the layouts apart: the justification backfill rewrites shard lines in
// place and leaves event files whole.
func readShardRecords(dir string, opts ReadOpts) ([]Record, error) {
	files, err := shardFilePaths(dir)
	if err != nil {
		return nil, err
	}
	return readRecordFiles(files, opts)
}

// readRecordFiles reads the given record files in order and concatenates their
// records. A file removed since it was listed is skipped.
func readRecordFiles(files []string, opts ReadOpts) ([]Record, error) {
	var all []Record
	for _, f := range files {
		recs, err := ReadRecords(f, opts)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			// Non-ENOENT (the missing-file case continued above): redact the file
			// path so an EACCES open never leaks an absolute username-bearing path.
			return all, basePathErr(err)
		}
		all = append(all, recs...)
	}
	return all, nil
}

// storeFile is one record file to read: a store-relative name in s.
type storeFile struct {
	s    *rootedStore
	name string
}

// readStoreFiles is readRecordFiles for files named through their stores.
func readStoreFiles(files []storeFile, opts ReadOpts) ([]Record, error) {
	var all []Record
	for _, f := range files {
		recs, _, err := scanShardIn(f.s, f.name, opts, nil, nil)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return all, basePathErr(err)
		}
		all = append(all, recs...)
	}
	return all, nil
}

// shardRead is readAllPreserving's result: every decodable record across the store,
// plus the per-shard bookkeeping compaction needs to rewrite shards without losing
// what it could not read.
type shardRead struct {
	// records is the concatenation of every decodable record, in shard order —
	// identical to what ReadAll returns.
	records []Record
	// shards[i] is the PHYSICAL file records[i] was read from, e.g. "2026-06.jsonl".
	//
	// It is tracked rather than derived because the two can disagree. Everything
	// about where a record may be written follows from its run_id, but everything
	// about whether its current copy is safe follows from the file it is actually
	// in — and a hand-edited store, an external writer, or a rename puts a record
	// in a file its run_id does not name. Judging protection by the derived month
	// is what let Compact write a second copy of such a record while the original
	// survived in a shard that is never rewritten (TD internal/localdebt/store.go:774).
	shards []string
	// malformed counts the undecodable lines in month shards Compact may
	// rewrite; the rewrite drops them. Frozen shards keep theirs.
	malformed int
	// preserved maps a month shard to the forward-incompatible raw lines read from
	// it, in file order, to be written back into that same shard.
	preserved map[string][][]byte
	// frozen is the set of physical shard FILES Compact must neither rewrite nor
	// remove: a month shard holding a line this reader could not represent
	// (over-long), and every non-month .jsonl file, which Compact never rewrites by
	// construction (TD internal/localdebt/store.go:298).
	frozen map[string]bool
	// eventRecords counts the records read from event files, all of them frozen.
	eventRecords int
}

// frozenIDs is the set of finding ids with at least one record sitting in a frozen
// shard. Those ids are not compactable: their frozen copies stay on disk verbatim,
// so folding them elsewhere would either duplicate a record (the fold written beside
// a surviving original) or strand the aggregate counters, which live only on the
// folded record. Their remaining records are instead written back unchanged and the
// next read recomputes the identical fold.
func (s shardRead) frozenIDs() map[string]bool {
	if len(s.frozen) == 0 {
		return nil
	}
	ids := map[string]bool{}
	for i, r := range s.records {
		if s.frozen[s.shards[i]] {
			ids[r.ID] = true
		}
	}
	return ids
}

// planCompaction is what a compaction run would write: the retained fold over every
// compactable record, plus the untouched records of any id anchored to a frozen
// shard. Records that are THEMSELVES in a frozen shard are never emitted — they are
// already on disk and stay there.
//
// Splitting the fold this way is what keeps the two halves of the store consistent.
// A frozen id's history is preserved in full (the price of an unrewritable shard,
// paid until the offending line leaves the store), while every other id folds to at
// most two records as usual.
// bucketByMonth files each planned record into the shard its run_id names, dropping
// the ones no shard can hold and the ones whose destination shard is frozen.
//
// Compact and CompactPlan share it so the preview reports the same fold the real run
// performs — including what it will drop, which is the number a user consults before
// running the only irreversible operation in the debt namespace.
func bucketByMonth(planned []Record, frozen func(string) bool, w io.Writer) map[string][]Record {
	byMonth := map[string][]Record{}
	for _, r := range planned {
		month, err := monthFromRunID(r.RunID)
		if err != nil {
			// Skip-warn-continue, exactly like every other read-path defect
			// (TD internal/localdebt/store.go:1023). decodeRecord validates only that
			// run_id is non-empty, so one hand-edited or bit-flipped value decodes
			// cleanly, folds, renders — and, when this was fatal, aborted EVERY
			// compaction from then on, disabling the store's only growth bound
			// silently and permanently now that compaction is automatic. A record
			// that cannot be filed into any shard is corrupt, and compaction is where
			// corrupt data is cleaned up.
			_, _ = fmt.Fprintf(w, "localdebt: "+MsgMalformedSkip+" during compaction: %v\n", err)
			continue
		}
		if frozen(month) {
			// The shard is left whole, superseded records and all. Writing into it is
			// the one thing that must not happen — it is not rewritten, so a record
			// placed here would be a second copy beside a surviving original.
			continue
		}
		byMonth[month] = append(byMonth[month], r)
	}
	return byMonth
}

// compactionCounts reports what a run reads, leaves behind, and drops.
//
// RecordsAfter counts what is ON DISK when the run finishes: the records actually
// filed into a shard, PLUS the records sitting in frozen shards — those are never
// written by this run precisely because they are already there. Counting the PLAN
// instead would hide the records bucketing drops (an underivable run_id, a
// destination shard left whole) behind a fold that never wrote them.
func compactionCounts(read shardRead, filed int) (before, after, dropped int) {
	before = len(read.records)
	after = filed
	for i := range read.records {
		if read.frozen[read.shards[i]] {
			after++
		}
	}
	return before, after, before - after
}

// filedCount totals the records a bucketing produced.
func filedCount(byMonth map[string][]Record) int {
	n := 0
	for _, recs := range byMonth {
		n += len(recs)
	}
	return n
}

func planCompaction(read shardRead) []Record {
	frozen := read.frozenIDs()
	if len(frozen) == 0 {
		return retainForCompaction(read.records)
	}
	var compactable, carried []Record
	for i, r := range read.records {
		switch {
		case read.frozen[read.shards[i]]:
			// Already on disk in a file this run will not touch.
		case frozen[r.ID]:
			carried = append(carried, r)
		default:
			compactable = append(compactable, r)
		}
	}
	return append(retainForCompaction(compactable), carried...)
}

// readAllPreserving is ReadAll for the compaction path: same records in the same
// order, plus the per-shard detail Compact needs to avoid destroying anything it
// could not read.
//
// The shard association is why compaction cannot reuse ReadAll. A preserved line's
// schema is by definition unknown to this binary, so its run_id — and therefore the
// month it belongs to — cannot be derived the way a decoded record's can. Writing it
// back to the file it came from is the only placement that is correct without
// understanding it.
//
// A non-month .jsonl file is read for records (matching ReadAll) and marked FROZEN:
// Compact never rewrites or removes such a file, so re-emitting its records into
// their run_id's month shard left them on disk twice — read from one file, written
// to another, with neither copy ever reconciled (TD internal/localdebt/store.go:298).
// Reading them still matters — the fold must account for them — so they are read and
// then held in place rather than ignored outright.
//
// Everything is read through s, the tree Compact then rewrites: a fold read by
// pathname could come from another tree once the root is re-pointed, and its
// records would be published over the checked tree's shards (epic 168 F1).
func readAllPreserving(s *rootedStore, opts ReadOpts) (shardRead, error) {
	out := shardRead{
		preserved: map[string][][]byte{},
		frozen:    map[string]bool{},
	}

	shards, err := s.shardFiles()
	if err != nil {
		return out, err
	}

	for _, name := range shards {
		month := strings.TrimSuffix(name, ".jsonl")
		isMonthShard := monthRe.MatchString(month)
		var collect func([]byte)
		if isMonthShard {
			collect = func(line []byte) { out.preserved[month] = append(out.preserved[month], line) }
		} else {
			out.frozen[name] = true
		}

		recs, health, err := scanShardIn(s, name, opts, collect, nil)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return out, basePathErr(err)
		}
		// A shard is frozen when rewriting it would destroy something this reader
		// could not carry: a line too long to buffer, or — when the shard yielded
		// NOTHING decodable — its corrupt lines. The store-wide "never rewrite from
		// an empty fold" guard has always covered the first case and the whole-store
		// case; per shard it did not, so one shard of pure garbage was removed
		// outright by the empty-shard sweep (TD internal/localdebt/store.go:1117).
		// Quarantining it whole costs disk and keeps a human's recovery options open;
		// deleting it costs the only copy.
		if health.unrepresentable || (health.malformed && len(recs) == 0 && len(out.preserved[month]) == 0) {
			out.frozen[name] = true
		}
		if isMonthShard && !out.frozen[name] {
			out.malformed += health.malformedLines
		}
		for _, r := range recs {
			out.records = append(out.records, r)
			out.shards = append(out.shards, name)
		}
	}

	// Event files (events.go) come last, matching ReadAll's order, and every one is
	// FROZEN: an event is written once and never changed, so Compact neither rewrites
	// nor removes it. Reading them still matters for the same reason a non-month
	// .jsonl file is read: an id with any event record is then not compactable
	// (frozenIDs), so its month-shard records are written back unchanged and the
	// fold over both layouts stays exactly what it was. Only ids living wholly in
	// month shards are folded.
	events, err := s.eventFiles()
	if err != nil {
		return out, err
	}
	for _, path := range events {
		recs, _, err := scanShardIn(s, path, opts, nil, nil)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return out, basePathErr(err)
		}
		// The key carries the items/ prefix, so it can never be mistaken for a
		// month shard ("2026-06.jsonl") by bucketByMonth's frozen-destination check.
		name := itemsSubdir + "/" + filepath.Base(path)
		out.frozen[name] = true
		out.eventRecords += len(recs)
		for _, r := range recs {
			out.records = append(out.records, r)
			out.shards = append(out.shards, name)
		}
	}
	return out, nil
}

// FoldRecords folds a stream of records by ID to their effective state. Callers
// must supply records with non-empty IDs — an invariant the read path already
// enforces (decodeRecord rejects empty-id records as malformed, and StampID
// always yields a non-empty content hash): records sharing an empty ID would
// collapse into a single fold group and silently lose all but one.
//
// # Precedence
//
// The rule is RECENCY, with one unconditional exception:
//
//  1. If any record for the id suppresses (wontfix — see IsSuppressingStatus),
//     the effective record is chosen among the SUPPRESSING records alone, by
//     ClosedStatusRank then latest timestamp. A dismissal is permanent, so no
//     later re-detection can displace it.
//  2. Otherwise the effective record is the latest by timestamp across open and
//     non-suppressing-terminal records alike. An equal timestamp is broken by
//     foldPrecedence (a terminal record outranks an open one and a settled
//     close outranks an unsettled marker, so a resolution appended in the same
//     second as the finding or checkpoint still closes it), and a full tie by
//     append order (last wins).
//
// Rule 2 is what makes a resolved-or-deferred id RE-OPEN when it is detected
// again: the fresh open record is newer than the resolution, so it wins. That is
// deliberate and is the point of the split — because line number is part of the
// finding id, a re-detection at the same file/line/problem after a fix means a
// regression, not a duplicate.
//
// # Timestamp comparison
//
// Timestamps are compared LEXICOGRAPHICALLY, never parsed. That is sound only
// because every producer writes UTC RFC3339: reconcile records use
// res.Summary.ReconciledAt (reconcile/reconcile.go, .UTC().Format(time.RFC3339))
// and resolution/manual records use time.Now().UTC().Format(time.RFC3339)
// (cli/debt_resolve.go, cli/debt_add.go). An offset-bearing value would break the
// ordering — "2026-01-01T01:00:00+05:00" is really 2025-12-31T20:00:00Z yet sorts
// after "2026-01-01T00:00:00Z" — so a writer that does not normalize to UTC is a
// silent ordering bug. Normalize at the write site.
//
// # Maintenance invariant
//
// This read-side fold and cli/reconcile.go's persistLocalDebt write-side dedup
// seeding are ONE decision in two places. The fold is unconditional, so widening
// the dedup seed back to every id in the store would make a regressed finding
// never re-append and silently restore the old permanent-closure behavior with
// every test here still passing. Change one, change the other.
//
// # Aggregate counters
//
// The winning record is returned with Occurrences and FirstSeen stamped from the
// WHOLE id group, so the regression signal that re-openable resolution creates
// survives compaction at O(1) size instead of O(history). See aggregateCounters
// for the rule and why it is idempotent. It carries the group's newest
// ReconcilerFeedback annotation the same way; see newestAnnotatedIndex, and
// the group's newest ReportedBy and LineEnd and its highest Attempts (see
// highestAttempts).
func FoldRecords(recs []Record) []Record {
	folded, _ := foldWithGroups(recs)
	return folded
}

// foldWithGroups is FoldRecords plus the per-id groups it folded over.
//
// foldByID returns those groups precisely so a caller that needs them does not
// rebuild an identical map on the package's hottest read path, and
// retainForCompaction — the one caller that needs them — used to rebuild one anyway,
// immediately before calling FoldRecords, which built the other internally and threw
// it away. Two full maps of every record existed at once on the compaction path, and
// the stated rationale for the API shape was contradicted by its only consumer
// (TD internal/localdebt/store.go:683).
func foldWithGroups(recs []Record) ([]Record, map[string][]Record) {
	folded, byID := foldByID(recs)
	for i := range folded {
		group := byID[folded[i].ID]
		aggregateCounters(&folded[i], group)
		if j := newestAnnotatedIndex(group, func(r Record) bool { return r.ReconcilerFeedback != nil }); j >= 0 {
			folded[i].ReconcilerFeedback = group[j].ReconcilerFeedback
		}
		// Who filed the finding is a fact about the id, like the annotation, so
		// the newest record naming a reporter names it for the whole group: a
		// resolution written without one keeps it, and so does the winner of a
		// tie with a tagged copy of itself, which an event store breaks by the
		// hash in the file name.
		if j := newestAnnotatedIndex(group, func(r Record) bool { return r.ReportedBy != "" }); j >= 0 {
			folded[i].ReportedBy = group[j].ReportedBy
		}
		// The end of the finding's line range is carried the same way, so an item
		// imported before line_end existed has its range once the table is
		// imported again, whichever of the two tied records wins.
		if j := newestAnnotatedIndex(group, func(r Record) bool { return r.LineEnd != 0 }); j >= 0 {
			folded[i].LineEnd = group[j].LineEnd
		}
		folded[i].Attempts = highestAttempts(group, func(r Record) int { return r.Attempts })
	}
	return folded, byID
}

// highestAttempts returns the highest attempts count any record of one id's group
// carries. How often a fix was tried is a fact about the id, but reconcile writes
// a re-detection with no count, so the winning record alone can read as never
// tried.
//
// It is the highest and not the newest (newestAnnotatedIndex) because attempts
// only grow, while a README row imported again with a higher count keeps its
// section's timestamp: that tie is broken by append order in a month shard and by
// file-name hash in an event store. The highest is the same in both, and the same
// after compaction, which stamps it on the effective record.
func highestAttempts[T any](group []T, attempts func(T) int) int {
	highest := 0
	for i := range group {
		highest = max(highest, attempts(group[i]))
	}
	return highest
}

// newestAnnotatedIndex returns the position, within one id's group, of the newest
// record carrying a reconciler-feedback annotation, or -1 when none does. The
// fold stamps that record's annotation onto the effective record, the way
// aggregateCounters stamps Occurrences, and FoldSummaries does the same with the
// annotation's kind (Epic 36.1 F1).
//
// The annotation is a verdict on the id's GROUPING, not a state of one record, so
// it cannot be left to whichever record wins the fold. `atcr debt recluster`
// appends it on a copy of the effective record, and a later record without it —
// above all reconcile re-detecting a resolved finding as a status-less sighting —
// is newer, wins rule 2, and used to drop the developer's feedback from the
// dashboard and the quality signal; compaction then discarded the annotated record
// for good.
//
// Newest is latestIndex over the annotated records alone — the fold's own recency
// rule, including its tie-breaks and its tolerance of an unorderable timestamp —
// so a later recluster replaces an earlier one, as it did when the annotated
// record was itself the effective one.
func newestAnnotatedIndex[T foldable](group []T, annotated func(T) bool) int {
	var idx []int
	var marked []T
	for i := range group {
		if annotated(group[i]) {
			idx = append(idx, i)
			marked = append(marked, group[i])
		}
	}
	if len(marked) == 0 {
		return -1
	}
	return idx[latestIndex(marked)]
}

// aggregateCounters stamps eff with the id group's Occurrences and FirstSeen.
//
// It lives here rather than inside foldByID deliberately: Summary (streaming.go)
// instantiates the same generic and carries neither field, so a generic
// aggregation would not compile — and a summary has no use for the count.
//
// # The counting rule
//
//	carrier  := the record with the highest Occurrences (the last fold's
//	            aggregate), or none when no record carries a count
//	carried  := carrier.Occurrences
//	boundary := carrier.CountedThrough (its own Timestamp when absent)
//	fresh    := sightings with no count of their own and a Timestamp strictly
//	            after the boundary. Every sighting counts when there is no carrier.
//	Occurrences    = max(carried+fresh, 1)
//	CountedThrough = the newest sighting timestamp now accounted for
//
// A record is a SIGHTING (isSighting) rather than a status marker in two cases:
// it carries no Status at all — what cli/reconcile.go's persistence hook and a
// plain `atcr debt add` write — or it is a hand-filed item, which is a sighting
// even when it carries a status like `deferred`. Only sightings are occurrences of
// the finding; a resolution is a marker on one.
//
// # Why the boundary is persisted, not inferred
//
// The carrier already counts every sighting up to its boundary, INCLUDING itself,
// so those must not be counted again. Two cheaper-looking tests both fail, and both
// fail the same way — they infer "already counted" from a record's SHAPE, when the
// real question is what a previous fold actually accounted for:
//
//   - "does it still carry a zero count?" — false for any sighting that SURVIVED
//     compaction. Compact deliberately leaves records on disk in two cases: a shard
//     holding a line longer than maxLineBytes is left whole rather than rewritten,
//     and a non-month .jsonl file is read but never rewritten. Those survivors stay
//     zero-count forever, so this test re-counts them on every fold.
//   - "is it older than the carrier's own Timestamp?" — false whenever the carrier
//     is not the group's newest record, which is exactly what rule 1 produces: a
//     suppressing (wontfix) record wins unconditionally, so a survivor NEWER than it
//     is re-counted on every fold.
//
// Either way Occurrences climbs by one per compaction, without bound, silently, and
// unattended now that compaction is automatic. CountedThrough records the boundary
// as a FACT the previous fold wrote down, so neither survivorship nor fold
// precedence can move it.
//
// The comparison is strict (>), so a sighting appended in the very same second as
// the boundary is not counted. That costs at most one occurrence in a case the
// reconcile hook cannot produce anyway (it dedups by id within a run), and it is
// the safe direction: undercounting once beats drifting upward forever.
//
// Walk the lifecycle (ct = CountedThrough):
//
//	[open(0)@t1]                             no carrier, fresh 1        -> 1, ct=t1
//	resolve   [open(0)@t1, resolved(0)@t2]   no carrier, fresh 1        -> 1, ct=t1
//	                                         (the resolution is appended with its
//	                                         counters zeroed — cli/debt_resolve.go)
//	compact   [resolved(1,ct=t1)@t2]         carried 1, fresh 0         -> 1, ct=t1
//	regress   [resolved(1,ct=t1), open(0)@t3] carried 1, fresh 1 (t3>t1) -> 2, ct=t3
//	compact   [open(2,ct=t3)@t3, resolved(0)] carried 2, fresh 0         -> 2, ct=t3
//	                                         (the retained trail is zeroed too)
//	compact   (unchanged)                    carried 2, fresh 0         -> 2  idempotent
//
// And the rule-1 case the boundary exists for:
//
//	[wontfix(0)@t1, open(0)@t2 in an unrewritable shard]
//	                                         no carrier, fresh 1        -> 1, ct=t2
//	compact   wontfix wins rule 1 and carries the count; open@t2 survives on disk
//	refold    carried 1, boundary t2, fresh 0 (t2 is not > t2)          -> 1  stable
//
// Regression count is Occurrences-1. The floor of 1 covers a group whose only
// record carries a status and no count.
//
// FirstSeen is the earliest sighting across the group: each record contributes its
// own FirstSeen when it carries one (a compacted carrier does) and otherwise its
// Timestamp. Empty values are skipped rather than compared, because "" sorts before
// every RFC3339 value and a naive minimum would return it and lose the real first
// sighting.
func aggregateCounters(eff *Record, group []Record) {
	// The carrier is the record holding the highest count, the latest one winning a
	// tie. Records with no count are not carriers.
	var carrier *Record
	for i := range group {
		r := &group[i]
		switch {
		case r.Occurrences == 0:
		case carrier == nil,
			r.Occurrences > carrier.Occurrences,
			r.Occurrences == carrier.Occurrences && r.Timestamp > carrier.Timestamp:
			carrier = r
		}
	}
	carried, boundary := 0, ""
	if carrier != nil {
		carried = carrier.Occurrences
		// A carrier written before CountedThrough existed falls back to its own
		// Timestamp, which is correct for it: the fold that stamped it always
		// selected the group's newest record under rule 2.
		if boundary = carrier.CountedThrough; boundary == "" {
			boundary = carrier.Timestamp
		}
	}

	fresh, first, counted := 0, "", boundary
	for _, r := range group {
		if isSighting(r) {
			if r.Occurrences == 0 && (carried == 0 || r.Timestamp > boundary) {
				fresh++
			}
			if r.Timestamp > counted {
				counted = r.Timestamp
			}
		}
		seen := r.FirstSeen
		if seen == "" {
			seen = r.Timestamp
		}
		if seen == "" {
			continue
		}
		if first == "" {
			first = seen
			continue
		}
		first = earlierTimestamp(first, seen)
	}

	occ := carried + fresh
	if occ < 1 {
		occ = 1
	}
	eff.Occurrences = occ
	eff.FirstSeen = first
	eff.CountedThrough = counted
}

// isSighting reports whether a record is an OCCURRENCE of the finding rather than
// a status marker placed on one.
//
// A record with no Status is always a sighting: that is what the reconcile
// persistence hook writes for a detection, and what `atcr debt add` writes when no
// --status is given.
//
// A hand-filed item is a sighting too, even when it carries a status. Filing
// something straight to `deferred` is still a human saying "this exists here" —
// treating it as a mere marker would leave the item contributing nothing to carry
// forward, so its first genuine re-detection would report zero regressions.
// Manual origin alone is not enough to identify one, because cli/debt_resolve.go
// copies the folded record wholesale and so inherits Origin from a manually filed
// item; a resolution always stamps ResolvedAt, and a filing never does, which
// separates the two exactly.
//
// A record carrying ReconcilerFeedback is never a sighting, whatever its status
// or origin: it is an annotated copy of the effective record, appended to record a
// verdict on the reconciler, not a new detection. Counting it would report a
// regression that never happened.
func isSighting(r Record) bool {
	if r.ReconcilerFeedback != nil {
		return false
	}
	if r.Status == "" {
		return true
	}
	return r.EffectiveOrigin() == OriginManual && strings.TrimSpace(r.ResolvedAt) == ""
}

// earlierTimestamp returns whichever of two non-empty timestamps is earlier.
//
// Both are parsed as RFC3339 and compared as instants when they parse. Every writer
// in this repo emits UTC RFC3339, so the lexical comparison FoldRecords uses for
// precedence is sound — but FirstSeen is durable, carried forward across every
// future compaction, so a single hand-edited or third-party record with an offset
// would silently invert it forever. Parsing costs nothing at fold scale and makes
// that impossible. A value that does not parse falls back to the byte comparison,
// which is what the rest of the package does.
func earlierTimestamp(a, b string) string {
	ta, aerr := time.Parse(time.RFC3339, a)
	tb, berr := time.Parse(time.RFC3339, b)
	if aerr == nil && berr == nil {
		if tb.Before(ta) {
			return b
		}
		return a
	}
	if b < a {
		return b
	}
	return a
}

// foldable is the minimum a value must expose to take part in the fold: its
// identity, its status, and its timestamp. It exists so FoldRecords and
// FoldSummaries (streaming.go) are two instantiations of ONE precedence rule.
//
// Duplicating the rule instead was explicitly rejected: cli/debt_resolve.go states
// the invariant that resolve, Compact and AggregateQualitySignal "share ONE
// precedence rule", and a second copy would silently diverge the next time the
// status semantics change — with each copy's own tests still green, because each
// would be testing its own behavior.
//
// Record-specific aggregation (Occurrences/FirstSeen) must NOT move in here:
// Summary carries no such fields, so it belongs in FoldRecords wrapping this call.
type foldable interface {
	foldID() string
	foldStatus() string
	foldTimestamp() string
}

func (r Record) foldID() string        { return r.ID }
func (r Record) foldStatus() string    { return r.Status }
func (r Record) foldTimestamp() string { return r.Timestamp }

// foldByID is FoldRecords' precedence rule, generic over anything foldable. See
// FoldRecords for the rule itself and the reasoning behind it. Insertion order is
// preserved: an id appears in the output at the position of its FIRST occurrence
// in the input, so the fold is deterministic for a given read order.
//
// It returns the per-id groups alongside the fold so a caller that needs them does
// not rebuild an identical map on the package's hottest read path. Both consumers go
// through foldWithGroups: the counter aggregation, and retainForCompaction's
// resolution-trail selection.
func foldByID[T foldable](items []T) ([]T, map[string][]T) {
	order := []string{}
	seen := map[string]bool{}

	byID := map[string][]T{}
	for _, it := range items {
		id := it.foldID()
		if !seen[id] {
			seen[id] = true
			order = append(order, id)
		}
		byID[id] = append(byID[id], it)
	}

	var folded []T
	for _, id := range order {
		group := byID[id]
		if len(group) > 0 {
			folded = append(folded, group[foldIndex(group)])
		}
	}
	return folded, byID
}

// foldIndex returns the position within one id's group that the fold's two-rule
// precedence selects as effective — THE one implementation of that precedence.
// foldByID applies it to pick what it folds to, and retainForCompaction applies
// it to know which record NOT to retain again; one implementation answering both
// questions is the property cli/debt_resolve.go's invariant asks for: a change
// to rule 1 or rule 2 cannot silently diverge between the fold and retention,
// because there is nothing left to diverge.
//
// Rule 1: a suppressing record wins unconditionally. Among several, rank then
// recency decides — preserving the read-order independence divergent terminal
// records already relied on. Rule 2: otherwise recency across open and
// non-suppressing-terminal records alike, so a re-detection newer than a
// resolution re-opens the id.
//
// Selection is by INDEX, never by value: inside one id group records are not
// distinguishable by value (RunID derives from timestamp+status, so two records
// written in the same second with the same status match on every field a
// comparison would naturally reach for while differing in Model or
// Justification). See latestIndex.
func foldIndex[T foldable](group []T) int {
	var suppressingIdx []int
	for i := range group {
		if IsSuppressingStatus(group[i].foldStatus()) {
			suppressingIdx = append(suppressingIdx, i)
		}
	}
	if len(suppressingIdx) == 0 {
		return latestIndex(group) // rule 2: recency across the whole group
	}
	// Rule 1: among the suppressing records only, by the same latestItem rule.
	suppressing := make([]T, 0, len(suppressingIdx))
	for _, i := range suppressingIdx {
		suppressing = append(suppressing, group[i])
	}
	return suppressingIdx[latestIndex(suppressing)]
}

// retainForCompaction is what compaction folds to: the effective record for each
// id, PLUS that id's highest-ranked rationale-bearing record — for ANY effective
// status, not only an open one, and only when that record's justification is not
// already the effective record's.
//
// EXACTLY ONE superseded rationale survives. Where several superseded records
// each carry a distinct --reason, highestRankedTerminalIndex picks one and the
// rest are dropped: two `attempts-exhausted` rounds followed by a `wontfix` keep
// the second round's reason and destroy the first. That is a retention bound
// doing its job, not an oversight, but it is narrower than "no --reason is ever
// destroyed" — see TD-051 for the multi-round question.
//
// The second half exists because resolution became re-openable. Before that a
// terminal record always won its fold group, so compaction could keep the fold
// alone and lose nothing. Now a regressed id folds to the newer OPEN record, and
// keeping only that would permanently delete the superseded resolution — along
// with its ResolvedAt and, decisively, the Justification holding the human-typed
// `--resolve --reason` text, which exists nowhere else in the tree. Compaction is
// meant to bound growth by dropping SUPERSEDED occurrences, not to erase the
// record that a human once closed this finding and why.
//
// Retention is bounded at FOUR records per id, so growth stays O(live
// findings): the effective record, at most one superseded rationale, one donor —
// the most recent record that carries model attribution, when it is not already
// one of the others — and — when the
// effective record is a re-detection and attempts-exhausted is in play — the
// latest closed record. Two is the ordinary case and three or four the narrow
// ones; the rationale and the donor are distinct records only
// when the highest-RANKED rationale and the most recent MODEL-carrier are
// different rows, and collapse to one whenever they coincide.
//
// That wording is deliberately identical to doc.go's and to the published bound
// in docs/technical-debt.md. Three surfaces stating one bound in three different
// framings ("two, and three in one case" / "three, keeps up to two beyond the
// effective one" / a doc that named only two of the three) is how a reader came
// away with a different number depending on which one they opened.
//
// The donor is NOT gated on producesQualitySignal(eff.Status); do not add such a
// gate back, see modelDonorIndex.
//
// It is also fold-stable and idempotent — FoldRecords over {open(t3),
// resolved(t2)} still selects open(t3), so every reader sees exactly what it saw
// before compaction.
//
// Convergence is at the SECOND pass, not the first, and the claim is deliberately
// stated that weakly. Two things move between pass 1 and pass 2: aggregateCounters
// stamps CountedThrough on the effective record the first time it is folded as a
// carrier (Occurrences itself is stable from pass 1), and a donor retained as a
// distinct record in pass 1 can collapse into the trail slot in pass 2, because
// pass 1's OUTPUT ORDER can hand it the trail's rank/timestamp tie. So pass 2 can
// retain one fewer record than pass 1. From pass 2 the output is a true fixed
// point. Do not strengthen this to "the same records from the first pass" — that
// is measurably false.
//
// Fold stability assumes WELL-FORMED RFC3339 timestamps, and the caveat is
// stronger than "the effective record may move". A timestamp that cannot be
// ordered makes latestIndex's precedence non-transitive, so dropping any record
// — which compaction does by design — can change the sequential maximum. Measured
// over 200k random malformed-mix corpora: the effective record moves in ~1.8% of
// ids, the reported outcome changes in ~1.5%, and in ~0.5% compaction FABRICATES
// a quality-signal row for an id that produced none before. Row creation is the
// one a reader will not infer from "may move", so it is named here.
//
// No in-repo writer can produce such a record — every one stamps
// time.Now().UTC().Format(time.RFC3339) — so this needs a hand-edited, imported
// or third-party store. The emit order below is nonetheless the best of the six
// possible permutations on this input too, by an order of magnitude. Tracked as
// sprint 36.0 TD-013; fixing it means changing the fold's tie-break for malformed
// input, which is a read-path behaviour change for every existing store.
//
// A SETTLED effective record gets the same treatment as any other, and used to
// get its own shorter branch that kept only the donor and eff. That branch's
// argument — "the effective record IS the resolution, so there is no rationale
// to preserve" — was true only while every rationale-bearing status was also
// settled. Story 36.0 split the two apart, and `attempts-exhausted` superseded
// by a settled close is a DESIGNED one-step workflow (the skill calls it "a
// checkpoint, not a closure"), so the shorter branch deleted a mandatory
// --reason on a path an operator is told to walk. Phase 6 gate finding
// CRITICAL-1. One branch also means one copy of the precedence rule, which is
// the property cli/debt_resolve.go's invariant asks for.
func retainForCompaction(recs []Record) []Record {
	effective, byID := foldWithGroups(recs)
	out := make([]Record, 0, len(effective))
	for _, eff := range effective {
		// RATIONALE-BEARING, not merely closed, on both sides. An effective
		// `deferred` record is not a resolution — it carries no justification, and
		// treating it as one would discard an earlier `resolved` record and the
		// --reason text only that record holds.
		//
		// The gate reads bearsRationale rather than IsSettledStatus because Story
		// 36.0 split those two apart: `attempts-exhausted` is unsettled (it stays
		// closeable) but its `--reason` is mandatory, so it is precisely the kind of
		// record this trail exists to preserve. See bearsRationale in record.go.
		//
		// EVERYTHING BELOW SELECTS BY INDEX, never by value. Records inside one id
		// group are not distinguishable by value: markDebtResolved derives RunID
		// from timestamp+status, so two records written in the same second with the
		// same status match on every field a comparison would naturally use while
		// differing in exactly the fields that matter here — Model and
		// Justification. A value-keyed exclusion therefore dropped the twin along
		// with the record it meant to exclude, deleting an attribution (the signal
		// row vanishes) or a rationale (the only copy of why a human closed it).
		// See latestIndex.
		group := byID[eff.ID]

		// The effective record's own position. A suppressing (wontfix) record now
		// reaches this line too, and it does NOT come from latestItem over the
		// whole group — the fold's rule 1 picks it from the suppressing records
		// alone. foldIndex is the same single implementation foldByID applied to
		// choose eff, so this is eff's index by construction, not a replay that
		// can drift from the fold.
		effIdx := -1
		if len(group) > 0 {
			effIdx = foldIndex(group)
		}

		// When eff itself bears rationale, a trail entry is owed only for text eff
		// does NOT already carry. Without that qualifier the five identical
		// `resolved` appends TestCompact writes would each keep a twin, doubling
		// retention for the commonest churn there is while preserving nothing.
		//
		// This compares Justification, which the rest of this block is at pains
		// not to do — but the question is different. The index rule exists so
		// "which record is eff" is never answered by value; this asks "is this
		// text already retained", and text is the only thing that can answer it.
		// A twin differing from eff ONLY in Model is not a rationale loss; the
		// donor selection below is what covers that.
		effBearsRationale := bearsRationale(eff.Status)
		var resolutions []Record
		var resolutionIdx []int
		for i, r := range group {
			if i == effIdx {
				continue // the effective record is not its own trail entry
			}
			if !bearsRationale(r.Status) {
				continue
			}
			if effBearsRationale && strings.TrimSpace(r.Justification) == strings.TrimSpace(eff.Justification) {
				continue // eff already carries this rationale verbatim
			}
			resolutions = append(resolutions, r)
			resolutionIdx = append(resolutionIdx, i)
		}

		// An UNSETTLED effective record can still produce a quality-signal row:
		// `attempts-exhausted` is deliberately not settled (it stays closeable)
		// yet it is a counted outcome. If it carries no Model, the signal
		// recovers one from an earlier same-id terminal record — so dropping
		// that donor here deletes the whole outcome from the signal, silently
		// and permanently, inside the reconcile that emits the signal.
		//
		// THE DONOR IS RETAINED UNCONDITIONALLY, and the gate that used to stand
		// here is TD-014's unsettled-branch defect rather than a safeguard.
		//
		// It asked producesQualitySignal(eff.Status), which is false for an OPEN
		// or `deferred` effective record — so the donor was dropped for the whole
		// interval an item sat open, and a later model-less terminal record then
		// had nothing to recover its attribution from. Measured on the
		// pre-fix code: {deferred@T1 m1, resolved@T2 m="", open@T3} plus a later
		// resolved@T4 m="" yields row {vera, m1} uncompacted and [] compacted.
		// The whole outcome vanishes from the ground-truth signal, silently and
		// permanently, inside the same reconcile that emits it.
		//
		// The gate was asking the wrong question. Whether the CURRENT effective
		// record produces a signal says nothing about whether a FUTURE append
		// will need this id's attribution — and an open item is precisely the one
		// most likely to be closed later. Retention has to serve the append that
		// has not happened yet.
		//
		// TD-014's other half, the settled branch, is closed the same way: the
		// donor is kept even when eff carries a Model (see modelDonorIndex). On an
		// EXACT timestamp tie between eff and the donor the two ordering rules
		// below conflict (eff must be emitted last to win its own fold; the donor
		// must be emitted last to win the donor slot). Ruled by Sam, 2026-09-24:
		// eff wins. A wrong status changes what `debt list` shows and what `debt
		// resolve` touches; a wrong model credit on an exact tie moves one trust
		// score. Pinned by TestCompactThenAppend_ExactTieKeepsTheEffectiveRecord.
		latestClosedIdx := -1
		if !IsClosedStatus(eff.Status) {
			var closedIdx []int
			var closed []Record
			for i, r := range group {
				if IsClosedStatus(r.Status) {
					closedIdx = append(closedIdx, i)
					closed = append(closed, r)
				}
			}
			if len(closed) > 0 {
				latestClosedIdx = closedIdx[latestIndex(closed)]
			}
		}
		donorIdx := modelDonorIndex(group)

		trailIdx := -1
		if len(resolutions) > 0 {
			trailIdx = resolutionIdx[highestRankedTerminalIndex(resolutions)]
		}
		// The trail may already BE the donor, in which case the attribution rides
		// along and nothing more is owed. Position, not value.
		if donorIdx >= 0 && (donorIdx == trailIdx || donorIdx == effIdx) {
			donorIdx = -1
		}

		// An OPEN effective record (a re-detection) reads a different closed
		// record than the trail does. foldTerminalByID's fallback takes the MOST
		// RECENT closed record (latestItem) and keeps the id's outcome only when
		// that record is attempts-exhausted; the trail is chosen by RANK. When the
		// two differ, retaining only the trail changes what the fallback reads, and
		// compaction adds or deletes an attempts-exhausted outcome. So keep the
		// latest closed record too, by the fallback's own rule.
		//
		// The fallback's answer is only "is it attempts-exhausted", so the record
		// matters only when it, or a retained record it would lose to, is
		// attempts-exhausted. Otherwise it reads "no" either way.
		isExhausted := func(i int) bool {
			return i >= 0 && normalizeStatus(group[i].Status) == StatusAttemptsExhausted
		}
		if latestClosedIdx == trailIdx || latestClosedIdx == donorIdx ||
			(!isExhausted(latestClosedIdx) && !isExhausted(trailIdx) && !isExhausted(donorIdx)) {
			latestClosedIdx = -1
		}

		// Every retained record that carries an annotation is given the id's newest
		// one, which eff carries from the fold. The newest annotated record itself
		// may be dropped here, and a retained record can be newer than eff (rule 1
		// lets an older suppressing record win), so a retained record still holding
		// an older verdict would otherwise win newestAnnotatedIndex after the rewrite.
		// The annotation is replaced, never removed: removing it could make the
		// record a sighting again (isSighting) and change the occurrence count.
		carryAnnotation := func(r *Record) {
			if r.ReconcilerFeedback != nil {
				r.ReconcilerFeedback = eff.ReconcilerFeedback
			}
		}

		// ORDER IS LOAD-BEARING TWICE OVER, and the two constraints point in
		// opposite directions. Emitting trail, then donor, then eff satisfies both.
		//
		// 1. eff LAST, so it wins its own fold. Every retained record for this id
		//    can tie eff on both timestamp and foldPrecedence, and latestItem
		//    breaks a full tie by APPEND ORDER, last wins; an unorderable
		//    timestamp (which the read path tolerates) hands the win to the later
		//    record outright. Anything emitted after eff can therefore seize the
		//    fold and become the effective record — flipping a live
		//    `attempts-exhausted` item to `deferred`, changing what `debt list`
		//    shows, whether debtIsLive counts it, whether `debt resolve` will touch
		//    it, and which outcome the signal reports.
		//
		// 2. donor AFTER trail, so the donor's Model wins the recovery.
		//    foldTerminalByID's donor index (qualitysignal.go) keeps the latest
		//    model-carrier with `>=`, i.e. LAST-WINS on a timestamp tie. When the
		//    trail also carries a Model and ties the donor on timestamp, emitting
		//    the donor first lets the trail overwrite it, and the outcome is
		//    credited to the WRONG model after compaction — falsifying modelDonor's
		//    own guarantee that the recovery returns the same model before and
		//    after. Phase 4's durable lens score keys on (persona, model), so a
		//    silent misattribution there is worse than a missing row.
		//
		// The two are compatible only in this order. Do not "simplify" by moving
		// the donor next to its comment or by grouping the two trail writes.
		if trailIdx >= 0 {
			trail := group[trailIdx]
			carryAnnotation(&trail)
			// A trail entry is not an occurrence: the id's aggregate counters live
			// solely on the effective record, or a second carrier would let the fold
			// count part of the history twice (aggregateCounters). Zeroing FirstSeen
			// is safe because the aggregation skips empty values rather than
			// comparing them.
			trail.Occurrences = 0
			trail.FirstSeen = ""
			trail.CountedThrough = ""
			out = append(out, trail)
		}
		// The latest closed record goes AFTER the trail, so it keeps winning a
		// full tie in the fallback's latestItem (append order, last wins), and
		// BEFORE the donor. A donor that ties it on timestamp came later in the
		// original stream (the donor rule is last-wins), so latestIndex could
		// only have preferred this record on foldPrecedence, which order cannot
		// change; emitting it after the donor would instead let it take the
		// donor slot when it also carries a Model.
		if latestClosedIdx >= 0 {
			latest := group[latestClosedIdx]
			carryAnnotation(&latest)
			latest.Occurrences = 0
			latest.FirstSeen = ""
			latest.CountedThrough = ""
			out = append(out, latest)
		}
		if donorIdx >= 0 {
			donor := group[donorIdx]
			carryAnnotation(&donor)
			donor.Occurrences = 0
			donor.FirstSeen = ""
			donor.CountedThrough = ""
			out = append(out, donor)
		}
		// Retention is bounded at FOUR records per id, and only when all four are
		// genuinely distinct: the effective record, the highest-ranked rationale,
		// the latest closed record when the effective record is open (see
		// latestClosedIdx), and — when the most recent model-carrier is not
		// already one of those — the attribution donor. The trail and the donor
		// cannot be collapsed: the trail is chosen by RANK so the human-typed
		// rationale survives, while the donor is chosen by RECENCY AMONG
		// MODEL-CARRIERS so the recovered Model matches what the signal read
		// before compaction. Picking one record for both jobs would silently
		// sacrifice whichever property lost the tie. Growth stays O(1) per live
		// finding, which is what the bound exists to protect.
		out = append(out, eff)
	}
	return out
}

// modelDonorIndex returns the INDEX, within this id's group, of the terminal
// record whose Model AggregateQualitySignal would recover for the id — or -1
// when no donor exists.
//
// Selection matches foldTerminalByID's donor index (qualitysignal.go) exactly —
// the most recent terminal record with a non-empty Model, last-wins on ties —
// because the point is that the recovery returns the SAME model before and after
// compaction. A different rule here would make the signal depend on whether the
// store had been compacted yet.
//
// It returns an index rather than a record because the caller must compare the
// donor's position against the resolution trail's: see latestIndex for why value
// identity is not usable inside one id group. A modelDonor wrapper returning the
// record itself served the old settled-only branch and went with it when the two
// branches merged.
//
// It is called UNCONDITIONALLY, for every effective status, and the gate that
// used to stand in front of it is not a safeguard worth restoring. "Only a
// settled effective record can produce a signal row" WAS the argument for one,
// and Story 36.0 falsified it — `attempts-exhausted` is a counted outcome that
// is deliberately not settled. Even producesQualitySignal(eff.Status) is the
// wrong question: whether the CURRENT effective record emits a row says nothing
// about whether a FUTURE append will need this id's attribution, and an open
// item is precisely the one most likely to be closed later. A no-op call for an
// id with nothing to lose costs one comparison.
//
// For the same reason it no longer returns -1 when the effective record carries
// a Model (TD-014's settled-branch half). eff's own Model covers eff, but a later
// model-less terminal append recovers from the most recent model-carrier, which
// can be a NEWER record than eff: {wontfix@T1 m2, resolved@T2 m3} must keep m3,
// or the later append is credited to m2.
func modelDonorIndex(group []Record) int {
	best := -1
	for i := range group {
		r := group[i]
		if !IsClosedStatus(r.Status) || strings.TrimSpace(r.Model) == "" {
			continue
		}
		if best < 0 || r.Timestamp >= group[best].Timestamp {
			best = i
		}
	}
	return best
}

// highestRankedTerminalIndex picks which terminal record to retain for an id whose
// effective record is open: rank first, recency only as a tiebreak — the inverse
// of latestRecord's ordering, and deliberately so. The point of retention is the
// resolution trail, and a `resolved` record can carry a human-typed --reason
// while a `deferred` one cannot (nothing writes a justification with it), so a
// later deferral must not displace an earlier resolution and its rationale.
//
// ClosedStatusRank is that criterion made explicit, and Story 36.0 extended it
// rather than bolting two statuses onto the end. `unreproducible` and
// `attempts-exhausted` both REQUIRE --reason where `resolved` does not, so they
// rank above it: the record most certain to carry a rationale wins the retention
// slot. See ClosedStatusRank's own comment for the full chain.
func highestRankedTerminalIndex(terminals []Record) int {
	best := 0
	for i := 1; i < len(terminals); i++ {
		r, cur := terminals[i], terminals[best]
		switch {
		case ClosedStatusRank(r.Status) > ClosedStatusRank(cur.Status):
			best = i
		case ClosedStatusRank(r.Status) == ClosedStatusRank(cur.Status) && r.Timestamp >= cur.Timestamp:
			best = i
		}
	}
	return best
}

// latestItem picks the effective item from a non-empty fold group: the latest
// timestamp wins; an equal timestamp is broken by foldPrecedence so a terminal
// record outranks an open one (rank 0), and a full tie by append order (the last
// wins). Recency first, rank only as a tiebreak — the inverse of
// highestRankedTerminalIndex.
//
// Timestamps are compared as strings; see FoldRecords' "Timestamp comparison"
// section for why that is sound and what breaks it.
func latestItem[T foldable](group []T) T {
	return group[latestIndex(group)]
}

// latestIndex is latestItem's selection rule, returning the winner's INDEX in
// group rather than a copy of it.
//
// The index is what callers need when they must then say "every record EXCEPT
// the one that won". A copy cannot answer that: records in one id group are not
// distinguishable by value, because RunID is derived from timestamp+status
// (markDebtResolved stamps it as ts+"-"+status), so two records written in the
// same second with the same status are identical on every field a comparison
// would naturally reach for while differing in Model or Justification. Excluding
// "the effective record" by value therefore excluded its twin as well, silently
// dropping the twin's rationale or attribution. Identity here is position.
func latestIndex[T foldable](group []T) int {
	best := 0
	for i := 1; i < len(group); i++ {
		it, cur := group[i], group[best]
		switch {
		case !orderableTimestamps(it.foldTimestamp(), cur.foldTimestamp()):
			// One side's timestamp cannot be ordered, so there is nothing to compare
			// and append order decides — the same rule a full tie already uses.
			best = i
		case it.foldTimestamp() > cur.foldTimestamp():
			best = i
		case it.foldTimestamp() == cur.foldTimestamp() && foldPrecedence(it.foldStatus()) > foldPrecedence(cur.foldStatus()):
			best = i
		case it.foldTimestamp() == cur.foldTimestamp() && foldPrecedence(it.foldStatus()) == foldPrecedence(cur.foldStatus()):
			best = i // full tie: append order, last wins
		}
	}
	return best
}

// orderableTimestamps reports whether both values are RFC3339 and can therefore be
// compared as strings the way the fold does.
//
// The fold's precedence is a lexicographic compare, which makes ts load-bearing for
// correctness — while decodeRecord validates only schema_version, run_id and id. A
// record with ts:"" or a non-RFC3339 value decodes cleanly, renders everywhere, and
// then sorts arbitrarily: "" below every sibling (so it can never be selected in a
// mixed group), "not-a-timestamp" above every sibling (so it always wins). Neither is
// an ordering (TD internal/localdebt/store.go:433).
//
// Falling back to append order rather than rejecting the record at decode time is
// deliberate: the value is unusable for SORTING, which is not a reason to make a
// hand-edited or third-party ts drop a finding out of the backlog entirely. Both
// callers of the fold reach this through the one generic, so the record path and the
// streaming summary path cannot disagree about it.
func orderableTimestamps(a, b string) bool {
	if _, err := time.Parse(time.RFC3339, a); err != nil {
		return false
	}
	_, err := time.Parse(time.RFC3339, b)
	return err == nil
}

// sweepStaleTemps removes compaction temp files (.<month>.jsonl.tmp-*) leaked by a
// Compact killed between CreateTemp and rename (a SIGKILL skips the deferred
// os.Remove). It runs at the start of every Compact — under the same cross-process
// lock and before any new temp is created — so crash debris is reaped by the next
// run instead of accumulating in the store dir. Removal is best-effort: a failed
// remove is retried by the next Compact, and ReadAll ignores the temps regardless
// (they lack the .jsonl suffix), so a sweep failure never blocks compaction.
func sweepStaleTemps(s *rootedStore) {
	entries, err := s.ReadDir("")
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if name := e.Name(); strings.HasPrefix(name, ".") && strings.Contains(name, ".jsonl.tmp-") {
			_ = s.Remove(name)
		}
	}
}

// CompactResult reports what a Compact call did so a caller can tell a real fold
// from a no-op.
//
// StoreFound answers ONE question — is there a store here — and is true whenever
// the directory holds at least one record file (a month shard or an event file),
// whatever this binary could make of its contents. It used to be false for a
// store that existed and held records (all newer-schema, or all malformed),
// which forced every caller to special-case
// the other counts to avoid printing "no store" over existing records. Whether
// anything was FOLDABLE is RecordsBefore's question, and what could not be
// decoded is Preserved's; an empty directory holds no records either way, so it
// is not found.
//
// RecordsBefore is the total records read;
// RecordsAfter is the number of records the store holds afterwards — the folded
// (live) count, plus the full history of any id anchored to a shard this run could
// not rewrite, whether that history was written back or simply left in the frozen
// shard it already occupied (planCompaction, compactionCounts); Dropped is
// RecordsBefore-RecordsAfter, the superseded records removed. Preserved counts forward-incompatible lines
// carried through untouched — they are not records this binary can fold, so they
// are excluded from the other three counts and explain any gap between the reported
// fold and the store's actual on-disk size. All counts are zero on a no-op except
// Preserved, which is reported even then.
type CompactResult struct {
	StoreFound    bool
	RecordsBefore int
	RecordsAfter  int
	Dropped       int
	Preserved     int
	// EventRecords counts the records read from event files (events.go). They are
	// included in RecordsBefore and RecordsAfter, and never rewritten or removed:
	// compaction folds month shards only, so on an event-only store it is a no-op
	// with EventRecords == RecordsBefore.
	EventRecords int
	// Malformed counts the undecodable lines the rewrite drops (or, from
	// CompactPlan, would drop). Lines in a shard compaction leaves whole are
	// not counted. Zero when nothing is rewritten.
	Malformed int
}

// hasShardFiles reports whether dir holds at least one record file: a .jsonl shard
// or an event file. It answers
// CompactResult.StoreFound, so it deliberately does not parse anything: a shard
// this binary cannot decode is still a store, and reporting otherwise is what let
// a caller print "No local TD store" over records sitting on disk. A missing or
// unreadable directory is simply not a store.
//
// An event file counts too: an event-only store is a store, and compacting it is an
// explained no-op, not "no store".
func hasShardFiles(dir string) bool {
	files, err := RecordFiles(dir)
	return err == nil && len(files) > 0
}

// storeAbsent reports that dir holds no record files and no pending conversion,
// so Compact, CompactPlan and Convert return before withLock, which would create
// the directory, its lock and (for Compact) a watermark: a missing or mistyped
// store stays missing. A dir that cannot be listed, or whose conversion journal cannot be
// checked, is not absent; the locked path reports its error.
func storeAbsent(dir string) bool {
	files, err := RecordFiles(dir)
	if err != nil || len(files) > 0 {
		return false
	}
	pending, err := conversionPending(dir)
	return err == nil && !pending
}

// Compact reads all records in dir, folds them by ID to keep only the effective
// records (dropping superseded ones), and rewrites the sharded monthly JSONL
// files atomically. Shards that no longer have any active records are deleted.
// Event files (events.go) are read, so the fold is the store's whole fold, but never
// rewritten or removed; an id with an event record is not compacted (readAllPreserving).
// Compact runs within a cross-process lock to prevent races with concurrent Appends.
//
// # Forward-incompatible records are preserved, never destroyed
//
// A rewrite-from-what-we-could-read is destructive by construction: every line the
// read path skipped would vanish, so an older binary compacting a store written by
// a newer one would permanently delete the newer records rather than merely failing
// to display them — and would delete outright any shard holding only such records.
// Compact therefore reads per shard, retaining forward-incompatible lines verbatim
// (including keys this binary has no field for) and writing them back into the shard
// they came from. A shard is removed only when it holds neither folded records nor
// preserved lines.
//
// A shard containing a line too long to buffer (> maxLineBytes) is a third case:
// the line cannot be captured without abandoning the memory bound that cap exists to
// enforce, so instead the whole shard is left untouched — neither rewritten nor
// removed. It simply goes uncompacted. That costs disk; rewriting it would cost
// data, and a future schema embedding a blob, diff, or log makes oversized records
// ordinary rather than exotic.
//
// A fourth case follows from the third: an id with ANY record inside such a shard is
// not compacted at all. Writing the fold would drop the aggregate counters that live
// only on the folded record, or leave that fold beside a surviving original, so every
// record of that id is instead left exactly where it is — written back unchanged when
// it lives in a rewritable shard, untouched when it lives in the frozen one — and the
// next read recomputes the identical fold (planCompaction). Such an id retains its
// full history, not the usual at-most-two records, until the oversized line leaves
// the store.
//
// That retention-bound exemption is the SETTLED contract, reviewed and kept as-is
// (TD internal/localdebt/store.go:742). The alternative — streaming an over-long line
// through a rewrite verbatim so a protected shard could be rebuilt — would remove the
// concept and the exemption together, but it restructures the stage/publish split and
// reaches into the CountedThrough accounting that exists precisely to keep this case
// correct. That is a large change against a rare, LOW-severity condition.
//
// How rare, precisely: `atcr debt add` and `atcr debt resolve` both reject a record
// whose encoded line would exceed MaxRecordBytes before appending, so neither can
// create the condition. PersistForReconcile does NOT — it copies a reviewer's
// Problem/Fix text verbatim with no length bound, and appendBatch/appendLocked do not
// check either — and that is the store's dominant writer, every reconcile and every
// MCP review. So the guard holds on two of three writers, not all three: a
// sufficiently verbose finding can still produce an oversized line. Bounding the
// reconcile path is the follow-up worth filing if this ever shows up in practice.
//
// Membership in that fourth case is decided by the PHYSICAL file a record was read
// from, never by the month derived from its run_id. The two disagree for a
// hand-edited store, an external writer, or a rename, and judging by the derived
// month is what wrote a second copy of such a record while the original survived
// (TD internal/localdebt/store.go:774). A non-month .jsonl file is frozen for the
// same reason: Compact never rewrites one, so re-emitting its records into their
// run_id month shard left them on disk twice (TD internal/localdebt/store.go:298).
//
// Malformed lines are deliberately NOT preserved. A forward-incompatible or
// over-long line is valid data this version cannot interpret or even buffer; a
// corrupt line is corrupt, and compaction remains where it is cleaned up. Carrying
// corrupt bytes forward would grow the store without bound.
//
// Preserved lines are appended after the folded records within their shard rather
// than at their original offsets. Compaction already reorders records (the fold is
// global while the write is per-month), so within-shard position is not a contract;
// what is guaranteed is that the bytes survive and stay in their own relative order.
// CompactPlan reports what Compact WOULD do, writing nothing. The fold is pure —
// it is a read, a group-by-id, and a count — so the preview is the same
// computation the real run performs, not a re-derivation that could disagree with
// it. `atcr debt compact --dry-run` is the caller: compaction is the only
// irreversible operation in the debt namespace and its multi-shard rewrite is
// acknowledged non-atomic, so a user needs a way to see what a run would drop
// before it drops it.
//
// It takes the same lock as Compact, so the counts cannot be torn by a concurrent
// append, and reads through the same rootedStore, so it counts the tree Compact
// would rewrite.
func CompactPlan(dir string, opts ReadOpts) (CompactResult, error) {
	var result CompactResult
	storeFound := hasShardFiles(dir)
	if storeAbsent(dir) {
		return CompactResult{}, nil
	}
	err := withRootedStore(dir, "compact-plan", func(s *rootedStore) error {
		result.StoreFound = storeFound
		// A dry run may not finish a committed conversion, and reading past one
		// would count its records twice.
		pending, err := conversionPendingIn(s)
		if err != nil {
			return err
		}
		if pending {
			return errConversionPending
		}
		read, err := readAllPreserving(s, opts)
		if err != nil {
			return err
		}
		for _, lines := range read.preserved {
			result.Preserved += len(lines)
		}
		result.EventRecords = read.eventRecords
		if len(read.records) == 0 {
			return nil
		}
		frozenMonth := func(month string) bool { return read.frozen[month+".jsonl"] }
		filed := filedCount(bucketByMonth(planCompaction(read), frozenMonth, io.Discard))
		result.RecordsBefore, result.RecordsAfter, result.Dropped = compactionCounts(read, filed)
		result.Malformed = read.malformed
		return nil
	})
	if err != nil {
		return CompactResult{}, err
	}
	return result, nil
}

// stagedShard is a fully-written replacement for one month shard, sitting in a temp
// file beside it and not yet visible to any reader.
//
// Staging is separated from publishing so a multi-shard rewrite writes EVERY shard
// before it replaces ANY (TD internal/localdebt/store.go:316). Interleaving the two
// meant a failure partway through — ENOSPC, EACCES, a destination that cannot be
// replaced — left some shards rewritten and others not, with the trailing
// empty-shard removal never running. Cross-shard atomicity is not reachable without
// a journal, but the exposure shrinks from "the whole rewrite" to "the rename
// sequence": any failure before the first publish leaves the store untouched.
//
// Both names are store-relative and resolve through s.
type stagedShard struct {
	s       *rootedStore
	tmpName string
	name    string
}

// publish swaps the staged content in. After it returns nil the temp no longer
// exists and discard must not be called for this shard.
func (s stagedShard) publish() error {
	if err := s.s.Rename(s.tmpName, s.name); err != nil {
		return fmt.Errorf("renaming compacted file: %w", basePathErr(err))
	}
	return nil
}

// discard removes an unpublished temp. Best-effort: a leftover temp is inert to
// every read path (it carries no .jsonl suffix) and the next Compact's
// sweepStaleTemps reaps it.
func (s stagedShard) discard() {
	if s.tmpName != "" {
		_ = s.s.Remove(s.tmpName)
	}
}

// stageShard writes month's replacement content — the folded records followed by the
// forward-incompatible lines carried through verbatim — to a temp file beside the
// destination, and returns it unpublished.
//
// It is a function rather than an inlined loop body so its file handle and its
// failure paths are scoped to ONE shard: the previous inline version deferred its
// cleanup to the end of the whole compaction closure, so every shard's temp handle
// accumulated until the last one finished.
// The content is STREAMED to the file through a bufio.Writer rather than accumulated
// in a bytes.Buffer and written once (TD internal/localdebt/store.go:1064). Buffering
// the shard put a whole month's encoded bytes on the heap — plus the growth doubling
// a bytes.Buffer pays getting there — on top of the records already materialized by
// the read, inside `atcr reconcile` and inside a long-lived MCP server process. Peak
// heap for the write is now one fixed buffer plus one marshaled record.
func stageShard(s *rootedStore, month string, recs []Record, preserved [][]byte) (stagedShard, error) {
	tmp, tmpName, err := s.CreateTemp("", "."+month+".jsonl.tmp-*")
	if err != nil {
		return stagedShard{}, fmt.Errorf("creating temp file for compaction: %w", basePathErr(err))
	}
	staged := stagedShard{s: s, tmpName: tmpName, name: month + ".jsonl"}
	fail := func(what string, err error) (stagedShard, error) {
		_ = tmp.Close()
		staged.discard()
		return stagedShard{}, fmt.Errorf("%s: %w", what, basePathErr(err))
	}

	bw := bufio.NewWriter(tmp)
	enc := json.NewEncoder(bw) // one compact line plus its newline per record
	for _, r := range recs {
		if err := enc.Encode(r); err != nil {
			return fail("writing compacted records", err)
		}
	}
	// Carry forward-incompatible lines through byte-for-byte. They are never
	// re-marshaled: this binary's Record cannot round-trip fields it does not
	// declare, so marshaling a decoded copy is precisely how the data would be lost.
	for _, line := range preserved {
		if _, err := bw.Write(line); err != nil {
			return fail("writing compacted records", err)
		}
		if err := bw.WriteByte('\n'); err != nil {
			return fail("writing compacted records", err)
		}
	}
	if err := bw.Flush(); err != nil {
		return fail("writing compacted records", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fail("setting compacted file permissions", err)
	}
	if err := tmp.Close(); err != nil {
		staged.discard()
		return stagedShard{}, fmt.Errorf("closing compacted temp file: %w", basePathErr(err))
	}
	return staged, nil
}

func Compact(dir string, opts ReadOpts) (CompactResult, error) {
	var result CompactResult
	// Presence is sampled BEFORE the lock: withLock MkdirAlls the store directory,
	// so inside it every store exists and StoreFound could only ever mean
	// "something was foldable" — the ambiguity this contract had.
	storeFound := hasShardFiles(dir)
	if storeAbsent(dir) {
		return CompactResult{}, nil
	}
	err := withRootedStore(dir, "compact", func(s *rootedStore) error {
		result.StoreFound = storeFound
		// The conversion is finished before the sweep: one that cannot be finished
		// fails the run, and a failed run rewrites nothing, debris included.
		if err := finishPendingConversionIn(s); err != nil {
			return err
		}
		sweepStaleTemps(s)
		read, err := readAllPreserving(s, opts)
		if err != nil {
			return err
		}
		recs, preservedByShard := read.records, read.preserved
		// Frozen is keyed by physical FILE; the destination checks below ask about a
		// MONTH, so translate once here rather than at each use.
		frozenMonth := func(month string) bool { return read.frozen[month+".jsonl"] }
		preservedCount := 0
		for _, lines := range preservedByShard {
			preservedCount += len(lines)
		}
		if len(recs) == 0 {
			// Nothing foldable. Report any preserved lines so the caller can explain
			// the no-op, but touch no file: rewriting from an empty fold is exactly
			// the destruction this guard exists to prevent. RecordsBefore stays 0 —
			// that, not StoreFound, is what says "nothing was folded".
			result.Preserved = preservedCount
			return nil
		}

		byMonth := bucketByMonth(planCompaction(read), frozenMonth, diagWriter(opts.Writer))
		result = CompactResult{
			StoreFound:   storeFound,
			Preserved:    preservedCount,
			EventRecords: read.eventRecords,
			Malformed:    read.malformed,
		}
		result.RecordsBefore, result.RecordsAfter, result.Dropped = compactionCounts(read, filedCount(byMonth))

		// A shard with only preserved lines still has to be rewritten (rather than
		// skipped and later removed), so seed it with an empty record set.
		for month := range preservedByShard {
			if frozenMonth(month) {
				continue
			}
			if _, ok := byMonth[month]; !ok {
				byMonth[month] = nil
			}
		}

		entries, err := s.ReadDir("")
		if err != nil {
			return fmt.Errorf("reading localdebt dir for compaction: %w", basePathErr(err))
		}
		existingMonths := map[string]bool{}
		for _, e := range entries {
			if IsShardEntry(e) {
				month := strings.TrimSuffix(e.Name(), ".jsonl")
				// A frozen shard is never a removal candidate: it is excluded here
				// rather than deleted from the set later, so no path can reach os.Remove
				// for it.
				if monthRe.MatchString(month) && !frozenMonth(month) {
					existingMonths[month] = true
				}
			}
		}

		// Phase 1: stage every shard. Nothing on disk changes yet, so a failure here
		// leaves the store exactly as it was.
		staged := make([]stagedShard, 0, len(byMonth))
		months := make([]string, 0, len(byMonth))
		for month, monthRecs := range byMonth {
			shard, err := stageShard(s, month, monthRecs, preservedByShard[month])
			if err != nil {
				for _, done := range staged {
					done.discard()
				}
				return err
			}
			staged = append(staged, shard)
			months = append(months, month)
		}

		// Phase 2: publish. A failure here can still leave a partial rewrite — that
		// is irreducible without a journal — but every shard's content is already on
		// disk, so the window is a sequence of renames rather than the whole rewrite.
		for i, shard := range staged {
			if err := shard.publish(); err != nil {
				for _, rest := range staged[i:] {
					rest.discard()
				}
				return err
			}
			delete(existingMonths, months[i])
		}

		for month := range existingMonths {
			name := month + ".jsonl"
			if err := s.Remove(name); err != nil && !os.IsNotExist(err) {
				// basePathErr redacts the wrapped *os.PathError, and only the bare
				// shard name is quoted (SECURITY contract, store.go:26-31).
				return fmt.Errorf("removing empty shard file %s: %w", name, basePathErr(err))
			}
		}

		return nil
	})
	if err != nil {
		// Report nothing. The counts describe a fold that was planned, not one that
		// landed, and a caller reading RecordsBefore/Dropped off a failed run reads
		// them as work that happened (TD internal/localdebt/store.go:316). CompactPlan
		// already zeroes on error; this is the same contract for the real thing.
		return CompactResult{}, err
	}

	// Record what this compaction left behind, so the automatic trigger has a
	// baseline to measure growth against (see MaybeCompact).
	//
	// It lives HERE, not in MaybeCompact, for three reasons. A manual
	// `atcr debt compact` refreshes the baseline too, so it cannot leave a stale
	// watermark that provokes a redundant automatic compaction moments later. A
	// no-op fold (StoreFound false — a store of only malformed or
	// forward-incompatible lines) still establishes a baseline, without which
	// the trigger re-fires on every append forever. And the measurement is taken
	// on the same terms the trigger uses: real on-disk lines and bytes via
	// StoreStats, not the semantic fold count, which excludes lines left in
	// protected shards and would make the two disagree.
	//
	// Best-effort, and measured OUTSIDE the lock: the rewrite has already
	// committed, and the no-op-fold path returns early from the locked closure,
	// so writing here covers both exits with one statement. A concurrent Append
	// between the unlock and the stat INFLATES the recorded baseline, and the
	// growth gate then asks for 50% growth past an inflated number — so the
	// effect is a DELAYED compaction, not a spurious one. It is self-correcting:
	// the next compaction that does run rewrites the baseline accurately.
	if records, size, serr := StoreStats(dir); serr == nil {
		writeCompactWatermark(dir, compactWatermark{Records: records, Bytes: size}, opts.Writer)
	}
	return result, nil
}

// Automatic-compaction thresholds. Compaction is what bounds the store's growth —
// month sharding buys file-size hygiene and archival boundaries but no bound, since
// every operation reads every shard. Leaving compaction manual (`atcr debt compact`)
// means an unattended repo that only ever runs `atcr reconcile` grows without limit.
//
// The values are sized on Plan 35.13 Decision 5: with the minimal-decode streaming
// read (streaming.go) a store at either threshold is a sub-second scan, and one
// compaction returns it to live-findings scale — bounded by real debt, not by
// history.
const (
	DefaultAutoCompactMaxRecords = 100_000
	DefaultAutoCompactMaxBytes   = 100 << 20 // 100 MiB
)

// autoCompactGrowthNum / autoCompactGrowthDen express the growth a store must show
// past its last post-compaction watermark before automatic compaction fires again:
// 3/2, i.e. 50%.
//
// This is the damping the thresholds alone cannot provide. Compact retains up to
// FOUR records per id (retainForCompaction: the effective record, the highest-ranked
// superseded rationale, the attribution donor, and a re-detection's latest closed record), so a store's post-compaction floor can sit
// above an absolute threshold — and then every single append re-trips it, taking
// the cross-process lock and rewriting every shard to drop nothing, forever. The
// watermark turns "above the threshold" into "above the threshold AND materially
// bigger than last time it was compacted", which is the condition that actually
// predicts there is something to drop.
//
// Why 3/2 survives the THREE-records-per-id bound without a per-bound
// re-derivation: the watermark is written from StoreStats AFTER the rewrite (a
// self-referential reset — see the writeCompactWatermark call in Compact), so it
// always measures the store's actual post-compaction size, whatever that pass
// retained. That measured size is at or above the retention floor for ANY bound
// (the floor is B records per id; the watermark counts what is really on disk,
// including the pass-1 retention surplus retainForCompaction admits to — a
// non-fixed-point that only ever over-states the floor, which delays a
// compaction rather than tripping one spuriously). Growth past 1.5x the
// watermark is therefore append-driven by construction: the floor the previous
// compaction produced is already inside the number being compared against, so
// no bound change can turn floor churn into a gate trip. Raising the bound
// raises the floor and the watermark together and leaves the margin's meaning —
// half of measured reality — untouched, which is why the ratio is a damping
// constant and not a derived quantity to re-litigate at the next bound change.
const (
	autoCompactGrowthNum = 3
	autoCompactGrowthDen = 2
)

// CompactPolicy bounds a store before automatic compaction runs. A zero value means
// the production defaults, so a caller that has no opinion passes CompactPolicy{}.
// Tests shrink it instead of writing 100k records; a separate assertion pins the
// defaults so a shrunken policy cannot mask a wrong production constant.
type CompactPolicy struct {
	MaxRecords int   // <= 0 uses DefaultAutoCompactMaxRecords
	MaxBytes   int64 // <= 0 uses DefaultAutoCompactMaxBytes
}

func (p CompactPolicy) maxRecords() int {
	if p.MaxRecords <= 0 {
		return DefaultAutoCompactMaxRecords
	}
	return p.MaxRecords
}

func (p CompactPolicy) maxBytes() int64 {
	if p.MaxBytes <= 0 {
		return DefaultAutoCompactMaxBytes
	}
	return p.MaxBytes
}

// shardPaths lists the store's *.jsonl shards and their total size on disk, using
// the same filter and order as ReadAll's month-shard half. Event files are left out
// on purpose: this feeds the automatic-compaction trigger, which must measure only
// what compaction can shrink, or an event-heavy store re-trips it on no-op runs. A
// missing directory is the "no backlog yet"
// state: no shards, no bytes, no error.
func shardPaths(dir string) ([]string, int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("reading localdebt dir: %w", basePathErr(err))
	}
	var paths []string
	var size int64
	for _, e := range entries {
		if !IsShardEntry(e) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			if os.IsNotExist(err) {
				continue // shard removed between ReadDir and stat
			}
			return nil, 0, fmt.Errorf("stating localdebt shard: %w", basePathErr(err))
		}
		paths = append(paths, filepath.Join(dir, e.Name()))
		size += info.Size()
	}
	return paths, size, nil
}

// minBytesPerRecord is a conservative floor on one encoded record's size on disk: the
// required fields alone (schema_version, id, run_id, ts) plus their JSON punctuation
// and the trailing newline exceed this, and a real record — which also carries
// severity, file, problem and fix — is several times larger. It is deliberately far
// below the true minimum, because the only thing that depends on it is whether an
// EXACT count is needed, and underestimating merely means counting when counting was
// not strictly necessary.
const minBytesPerRecord = 64

// needsExactLineCount reports whether the store's size on disk leaves the record
// threshold genuinely in doubt.
//
// The record threshold is a LINE count, and counting lines is O(store bytes): every
// shard opened and read end to end. The byte threshold short-circuits that scan only
// when it TRIPS, so for every store under it — the overwhelmingly common case — the
// scan ran in full on every append-bearing reconcile just to conclude there was
// nothing to do, on top of the read the reconcile already performed
// (TD internal/localdebt/store.go:1388).
//
// A store holding N lines is at least N*minBytesPerRecord bytes, so a store smaller
// than maxRecords*minBytesPerRecord cannot hold maxRecords lines and the count cannot
// change the answer. Only near the boundary is it consulted.
func needsExactLineCount(size int64, policy CompactPolicy) bool {
	return size >= int64(policy.maxRecords())*minBytesPerRecord
}

// countLines counts '\n' bytes across the given shards with one reusable buffer and
// no decode, so the threshold check never pays for JSON parsing.
func countLines(paths []string) (int, error) {
	buf := make([]byte, 64<<10)
	total := 0
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return total, fmt.Errorf("reading localdebt shard: %w", basePathErr(err))
		}
		for {
			n, rerr := f.Read(buf)
			total += bytes.Count(buf[:n], []byte{'\n'})
			if rerr != nil {
				_ = f.Close()
				if rerr == io.EOF {
					break
				}
				return total, fmt.Errorf("reading localdebt shard: %w", basePathErr(rerr))
			}
		}
	}
	return total, nil
}

// StoreStats reports the store's size: the number of newline-terminated lines
// across every *.jsonl shard, and their total bytes on disk. Event files are not
// counted; see shardPaths.
//
// This is a SIZE HEURISTIC, not a semantic record count. It counts lines, so
// malformed and forward-incompatible lines are included — which is what an
// automatic-compaction trigger wants, since those bytes are on disk regardless of
// whether this binary can interpret them. It performs no JSON decode.
//
// A missing directory returns (0, 0, nil), matching ReadAll's "no backlog yet".
func StoreStats(dir string) (records int, size int64, err error) {
	paths, size, err := shardPaths(dir)
	if err != nil {
		return 0, 0, err
	}
	records, err = countLines(paths)
	if err != nil {
		return records, size, err
	}
	return records, size, nil
}

// compactWatermarkFile is the store-local record of what the last compaction left
// behind. The name deliberately carries no .jsonl suffix, so ReadAll, Compact's
// shard enumeration, and readAllPreserving all skip it; and it does not match
// sweepStaleTemps' ".jsonl.tmp-" pattern, so crash-debris reaping leaves it alone.
const compactWatermarkFile = ".compact-watermark"

// compactWatermark is the store's size immediately after the last successful
// automatic compaction — the baseline the growth gate measures against.
type compactWatermark struct {
	Records int   `json:"records"`
	Bytes   int64 `json:"bytes"`
}

// recentWatermarks remembers, per store directory, what the last compaction IN THIS
// PROCESS left behind. It is a fallback for the on-disk watermark, not a replacement:
// the file is what survives a restart and what a second process can see.
//
// It exists because the on-disk watermark's failure mode is the opposite of what its
// design assumed (TD internal/localdebt/store.go:1310). A zero watermark makes
// grewPast pass unconditionally, so a watermark that cannot be WRITTEN — a read-only
// .atcr/, a StoreStats error, a concurrent sweep, a corrupt body — turns "compact
// when the store has grown 50%" into "compact on every single append", each run
// taking the cross-process lock and rewriting every shard to drop nothing. The
// long-lived callers this damping exists for (the MCP server, a repeated reconcile
// loop) are exactly the ones a per-process memory covers.
var recentWatermarks sync.Map // absolute store dir -> compactWatermark

// readCompactWatermark loads the watermark: the file when it is readable and sane,
// otherwise this process's memory of its own last compaction, otherwise zero.
//
// Zero still means "the thresholds alone decide", so the guard can delay a redundant
// compaction but never prevent a needed one. What changed is that zero is now reached
// only when NEITHER source knows anything, rather than whenever the file is missing.
func readCompactWatermark(dir string) compactWatermark {
	if w, ok := readCompactWatermarkFile(dir); ok {
		return w
	}
	if w, ok := recentWatermarks.Load(watermarkKey(dir)); ok {
		return w.(compactWatermark)
	}
	return compactWatermark{}
}

func readCompactWatermarkFile(dir string) (compactWatermark, bool) {
	var w compactWatermark
	b, err := os.ReadFile(filepath.Join(dir, compactWatermarkFile))
	if err != nil {
		return compactWatermark{}, false
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return compactWatermark{}, false
	}
	if w.Records < 0 || w.Bytes < 0 {
		return compactWatermark{}, false
	}
	return w, true
}

// watermarkKey normalizes the store dir so the in-process fallback is keyed by the
// directory itself rather than by however a caller spelled it.
func watermarkKey(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(dir)
}

// writeCompactWatermark records the store's post-compaction size. It is
// best-effort: a failure is reported to the caller's diagnostics sink and never
// fails the compaction that already succeeded, because the only consequence is that
// the next append re-evaluates the thresholds without a baseline.
func writeCompactWatermark(dir string, w compactWatermark, diag io.Writer) {
	// Record it in memory FIRST, so a store whose watermark file cannot be written
	// still damps its own re-compaction for the life of this process.
	recentWatermarks.Store(watermarkKey(dir), w)
	b, err := json.Marshal(w)
	if err != nil {
		return
	}
	// Written outside the lock (see Compact), so it opens its own rootedStore: a
	// project-tier root re-pointed since cannot move the file.
	s, err := openRootedStore(dir)
	if err == nil {
		defer s.Close()
		err = s.WriteFile(compactWatermarkFile, b, 0o600)
	}
	if err != nil {
		_, _ = fmt.Fprintf(diagWriter(diag), "localdebt: could not record compaction watermark: %v\n", basePathErr(err))
	}
}

// grewPast reports whether a measured dimension has grown at least 50% past its
// watermark. A zero watermark (never compacted, or an unreadable one) always
// passes, so a first-ever compaction fires at the threshold exactly.
//
// The comparison is cross-multiplied rather than dividing the watermark: integer
// division truncates, which at small watermarks demands materially more than 50%
// growth (a watermark of 3 would not fire until 5, i.e. 66%). Irrelevant at the
// production threshold, but every test policy lives in exactly that regime, so a
// test expectation would otherwise hinge on truncation instead of the documented
// rule. int64 operands make overflow unreachable at any real store size.
func grewPast(current, watermark int64) bool {
	if watermark <= 0 {
		return current > 0
	}
	return current*autoCompactGrowthDen > watermark*autoCompactGrowthNum
}

// MaybeCompact compacts dir when the store has outgrown policy, and reports whether
// it did. It is the automatic counterpart to the manual `atcr debt compact`; Compact
// itself is unchanged and does all the rewriting.
//
// Two conditions must both hold:
//
//  1. A THRESHOLD is tripped — policy.MaxRecords lines or policy.MaxBytes bytes,
//     whichever trips first. Both are decided from stat alone whenever that is
//     possible: the byte check trips outright, and the record check is skipped
//     entirely for a store too small to hold maxRecords lines (needsExactLineCount).
//     The O(store bytes) line scan runs only near the record boundary.
//  2. The store has GROWN at least 50% past the watermark the last compaction left
//     (see autoCompactGrowthNum). Without this, a store whose post-compaction floor
//     already exceeds the threshold re-compacts on every single append forever,
//     dropping nothing each time.
//
// # Locking
//
// MaybeCompact takes NO lock, and the stats read runs outside any lock. Compact
// acquires withLock internally, and withLock is not reentrant — a
// nested acquire would spin for the full lockWait and then fail, turning every
// over-threshold reconcile into a multi-second stall. A benign stats race just means
// compaction happens one run later.
func MaybeCompact(dir string, policy CompactPolicy, opts ReadOpts) (CompactResult, bool, error) {
	paths, size, err := shardPaths(dir)
	if err != nil {
		return CompactResult{}, false, err
	}

	// records stays -1 when the line scan is skipped — because the byte threshold
	// tripped first, or because the store is too small to reach the record threshold
	// at all — and the growth gate then measures the dimension it actually has.
	records := -1
	tripped := size >= policy.maxBytes()
	if !tripped && needsExactLineCount(size, policy) {
		records, err = countLines(paths)
		if err != nil {
			return CompactResult{}, false, err
		}
		tripped = records >= policy.maxRecords()
	}
	if !tripped {
		return CompactResult{}, false, nil
	}

	// Growth is measured in the dimension that actually tripped, not in either —
	// a store can double in bytes while barely moving in records (and vice versa),
	// and unlocking on the untripped dimension would defeat the damping.
	w := readCompactWatermark(dir)
	grew := grewPast(size, w.Bytes)
	if records >= 0 {
		grew = grewPast(int64(records), int64(w.Records))
	}
	if !grew {
		return CompactResult{}, false, nil
	}

	res, err := Compact(dir, opts)
	if err != nil {
		return res, true, err
	}
	return res, true, nil
}
