package sandbox

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// fakeDockerExitBody returns a shell body for writeFakeDocker that exits with
// the code stored in DOCKER_EXIT_CODE when invoked as `docker run ...`.
func fakeDockerExitBody() string {
	return `if [ "$1" = "run" ]; then
  if [ -n "$DOCKER_EXIT_CODE" ]; then
    echo "fake docker exit $DOCKER_EXIT_CODE" >&2
    exit "$DOCKER_EXIT_CODE"
  fi
  exit 0
fi
exit 0`
}

func TestDockerBackendRun_RuntimeExitCodesAreBackendErrors(t *testing.T) {
	fakeDocker := writeFakeDocker(t, fakeDockerExitBody())
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fakeDocker
	cfg.MaxConcurrent = 1
	b := NewDockerBackend(cfg)

	spec := RunSpec{
		Command:     []string{"true"},
		SnapshotDir: t.TempDir(),
	}

	for _, code := range []int{125, 126, 127} {
		t.Run(fmt.Sprintf("exit-%d", code), func(t *testing.T) {
			t.Setenv("DOCKER_EXIT_CODE", fmt.Sprintf("%d", code))
			_, err := b.Run(context.Background(), spec)
			if err == nil {
				t.Fatalf("exit %d: expected backend error, got nil", code)
			}
			if !strings.Contains(err.Error(), "runtime error") {
				t.Fatalf("exit %d: expected error to mention runtime error, got %q", code, err.Error())
			}
		})
	}
}

// fakeDockerCatStdinBody makes the fake docker CLI `cat` its stdin to stdout when
// invoked as `docker run ...`, so a test can observe the exact script body Run
// streams to `/bin/sh -s` — the only way to assert stdin content daemon-free.
func fakeDockerCatStdinBody() string {
	return `if [ "$1" = "run" ]; then
  cat
  exit 0
fi
exit 0`
}

func TestDockerBackend_Run_ScriptModeWritablePrependsCopyStep(t *testing.T) {
	// AC 03-02 Scenario 1: Writable:true Script mode prepends the fixed copy-step line
	// to the stdin script body — setup line first, then spec.Script verbatim.
	fake := writeFakeDocker(t, fakeDockerCatStdinBody())
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fake
	b := NewDockerBackend(cfg)

	res, err := b.Run(context.Background(), RunSpec{
		Script:      "echo hi\nexit 3\n",
		SnapshotDir: t.TempDir(),
		Writable:    true,
	})
	require.NoError(t, err)
	assert.Equal(t, `( cd /src && find . \( -name .git -o -name node_modules -o -name vendor -o -name .terraform \) -prune -o -type d -exec sh -c 'cd /work && mkdir -p -- "$@"' sh {} + ) || exit 125; _atcr_seed=$( { { tar -C /src -cf - --exclude=.git --exclude=node_modules --exclude=vendor --exclude=.terraform .; echo $? >&3; } | tar -C /work --no-same-permissions -xf - >&2 || echo x; } 3>&1 ); [ "$_atcr_seed" = 0 ] || exit 125; unset _atcr_seed; cd /work`+"\necho hi\nexit 3\n", res.Output,
		"Writable:true Script mode must prepend the copy step to the stdin script body")
}

func TestDockerBackend_Run_ScriptModeReadOnlyStdinUnchanged(t *testing.T) {
	// AC 03-02 Scenario 2: Writable:false Script mode streams spec.Script verbatim over
	// stdin — no cp/cd prefix, identical to current behavior (regression anchor).
	fake := writeFakeDocker(t, fakeDockerCatStdinBody())
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fake
	b := NewDockerBackend(cfg)

	res, err := b.Run(context.Background(), RunSpec{
		Script:      "echo hi\nexit 3\n",
		SnapshotDir: t.TempDir(),
	})
	require.NoError(t, err)
	assert.Equal(t, "echo hi\nexit 3\n", res.Output,
		"Writable:false Script mode stdin must be the script body verbatim")
}

func TestRenderCommand_UnaffectedByWritable(t *testing.T) {
	// AC 02-03 Scenario 3: renderCommand is display-only evidence — it renders the
	// caller's ORIGINAL command/script, never the injected tar seed-copy step, for both
	// Writable values, so the evidence trail stays readable.
	cmd := RunSpec{Command: []string{"npm", "run", "build"}, SnapshotDir: "/tmp/snap"}
	cmdW := cmd
	cmdW.Writable = true
	assert.Equal(t, "npm run build", renderCommand(cmd))
	assert.Equal(t, "npm run build", renderCommand(cmdW), "Writable must not leak the setup step into command evidence")
	assert.NotContains(t, renderCommand(cmdW), "tar -C /src")

	scr := RunSpec{Script: "npm test\n", SnapshotDir: "/tmp/snap"}
	scrW := scr
	scrW.Writable = true
	want := "/bin/sh -s <<'EOF'\nnpm test\n\nEOF"
	assert.Equal(t, want, renderCommand(scr))
	assert.Equal(t, want, renderCommand(scrW), "Writable must not alter the Script-mode heredoc evidence")
	assert.NotContains(t, renderCommand(scrW), "tar -C /src")
}

func TestDockerBackend_Run_WritableOverlayArgvShapeReachable(t *testing.T) {
	// AC 02-03 Scenarios 4-5 (argv-shape reachability): prove the Writable:true Run
	// path is reachable and builds the overlay argv (/src:ro bind + /work tmpfs) for
	// BOTH Command and Script modes. The fake docker shim refuses (exit 90) unless Run
	// actually built that argv, so a clean exit 0 proves the shape.
	//
	// This is deliberately NOT a write proof: the shim executes no payload and no real
	// tmpfs is mounted, so it cannot show /work is writable or that a broken overlay
	// would fail — asserting "payload succeeds, no EROFS" here would be vacuous (the
	// shim's `exit 0` re-read as a result), which is exactly the overclaim this test
	// used to make. The genuine end-to-end write proof lives in the daemon-backed
	// TestIntegration_DockerBackend_WritableOverlayWorkIsWritable (build tag
	// `integration`) and its /src-read-only EROFS sibling.
	fake := writeFakeDocker(t, `if [ "$1" = "run" ]; then
  case "$*" in
    *:/src:ro*) : ;;
    *) echo "missing /src:ro bind" >&2; exit 90 ;;
  esac
  case "$*" in
    *"--tmpfs /work:rw"*) : ;;
    *) echo "missing /work tmpfs" >&2; exit 90 ;;
  esac
  exit 0
fi
exit 0`)
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fake
	b := NewDockerBackend(cfg)

	cases := []struct {
		name string
		spec RunSpec
	}{
		{"command mode", RunSpec{Command: []string{"npm", "run", "build"}, SnapshotDir: t.TempDir(), Writable: true}},
		{"script mode", RunSpec{Script: "mkdir -p target && echo built > target/out\n", SnapshotDir: t.TempDir(), Writable: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := b.Run(context.Background(), tc.spec)
			require.NoError(t, err, "a reachable Writable:true run is not a backend fault")
			assert.Equal(t, 0, res.ExitCode, "Run must build the Writable overlay argv (/src:ro bind + /work tmpfs); the shim exits 90 otherwise")
		})
	}
}

func TestDockerBackend_Run_WritableOverlaySrcIsReadOnly(t *testing.T) {
	// Verifies that Writable:true mounts SnapshotDir at /src with :ro read-only flag.
	fake := writeFakeDocker(t, `if [ "$1" = "run" ]; then
  case "$*" in
    *:/src:ro*) exit 0 ;;
    *) echo "missing /src:ro bind" >&2; exit 1 ;;
  esac
fi
exit 0`)
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fake
	b := NewDockerBackend(cfg)

	res, err := b.Run(context.Background(), RunSpec{
		Command:     []string{"touch", "/src/foo"},
		SnapshotDir: t.TempDir(),
		Writable:    true,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode)
}

func TestDockerRunArgs_WritableCommandModePassesMetacharsPositionally(t *testing.T) {
	// Writable:true Command mode wraps argv as `/bin/sh -c <writableSetupExec> --
	// <command...>`, passing each command token as a distinct trailing argv element.
	// Shell metacharacters (;, $, backticks, &&) therefore travel as literal data via
	// the quoted "$@" expansion and are never re-tokenized into the -c script text, so
	// a metacharacter in a command token cannot inject shell (RunSpec.Command's "no
	// shell interpolation" invariant, sandbox.go:57).
	cfg := DefaultDockerConfig()
	payload := []string{"echo", "hi; rm -rf /", "$(whoami)", "`id`", "&&", "curl http://evil"}
	args, err := dockerRunArgs(cfg, RunSpec{
		Command:     payload,
		SnapshotDir: "/tmp/snap",
		Writable:    true,
	})
	require.NoError(t, err)

	// Locate the `-c` flag; the only `-c` in the argv is the shell's.
	ci := -1
	for i, a := range args {
		if a == "-c" {
			ci = i
			break
		}
	}
	require.GreaterOrEqual(t, ci, 0, "Writable command mode must invoke /bin/sh -c")
	require.Less(t, ci+2, len(args), "argv must extend past the -c script and the -- separator")

	// The -c script is the fixed setup constant, byte-for-byte — no command token was
	// interpolated into it.
	assert.Equal(t, writableSetupExec, args[ci+1], "the -c script must be the fixed setup text, not built from command tokens")
	assert.Equal(t, "--", args[ci+2], "the original command must be separated from the -c script by --")

	// Every payload token appears verbatim as its own argv element after --, in order,
	// with nothing merged, split, or interpreted. Together with the byte-identical -c
	// script above, this proves no command token was spliced into the shell text: the
	// tokens are shell DATA (positional "$@"), never shell CODE.
	assert.Equal(t, payload, args[ci+3:], "each command token (including shell metacharacters) must be a distinct positional arg after --")
}

func TestDefaultDockerConfig_WorkSizeDefault(t *testing.T) {
	cfg := DefaultDockerConfig()
	// WorkSize backs the writable /work overlay's tmpfs; it must have a sane
	// non-empty default sized for a full source-tree copy, strictly larger than
	// ScratchSize's build-cache-sized "64m".
	assert.NotEmpty(t, cfg.WorkSize, "WorkSize must have a sane default")
	work, err := parseDockerMemory(cfg.WorkSize)
	require.NoError(t, err, "WorkSize must be a valid docker size string")
	scratch, err := parseDockerMemory(cfg.ScratchSize)
	require.NoError(t, err, "ScratchSize must be a valid docker size string")
	assert.Greater(t, work, scratch, "WorkSize must be larger than ScratchSize for a full source-tree copy")
}

func TestDockerBackend_Preflight_CatchesInvalidCPUs(t *testing.T) {
	// Fake docker that fails the `run` subcommand only when it sees `--cpus abc`.
	// It answers `info` with a generous host so the cap-fit check (which skips the
	// non-numeric "abc" value) passes and the run step is the one that rejects it.
	fake := writeFakeDocker(t, `if [ "$1" = "info" ]; then
  echo '{"MemTotal": 8589934592, "NCPU": 8}'
  exit 0
fi
if [ "$1" = "run" ]; then
  found=0
  for arg in "$@"; do
    if [ "$arg" = "--cpus" ]; then found=1; fi
    if [ "$found" = "1" ] && [ "$arg" = "abc" ]; then exit 1; fi
  done
fi
exit 0`)
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fake
	cfg.CPUs = "abc"
	b := NewDockerBackend(cfg)
	err := b.Preflight(context.Background())
	require.Error(t, err, "preflight must exercise the real docker run args so invalid caps fail fast")
	assert.Contains(t, err.Error(), "preflight")
}

// fakeDockerInfoBody answers `docker info` with the given MemTotal (bytes) and
// NCPU, and exits 0 for every other subcommand (version, image inspect, run).
func fakeDockerInfoBody(memTotal int64, ncpu int) string {
	return fmt.Sprintf(`if [ "$1" = "info" ]; then
  echo '{"MemTotal": %d, "NCPU": %d}'
  exit 0
fi
exit 0`, memTotal, ncpu)
}

func TestDockerBackend_Preflight_RejectsMemoryExceedingHost(t *testing.T) {
	fake := writeFakeDocker(t, fakeDockerInfoBody(1<<30, 2)) // 1 GiB, 2 CPUs
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fake
	cfg.Memory = "2g" // exceeds the 1 GiB host
	b := NewDockerBackend(cfg)
	err := b.Preflight(context.Background())
	require.Error(t, err, "configured memory above host MemTotal must fail preflight")
	assert.Contains(t, err.Error(), "memory")
}

func TestDockerBackend_Preflight_RejectsCPUsExceedingHost(t *testing.T) {
	fake := writeFakeDocker(t, fakeDockerInfoBody(8<<30, 2)) // 8 GiB, 2 CPUs
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fake
	cfg.CPUs = "4" // exceeds the 2-CPU host
	b := NewDockerBackend(cfg)
	err := b.Preflight(context.Background())
	require.Error(t, err, "configured cpus above host NCPU must fail preflight")
	assert.Contains(t, err.Error(), "cpus")
}

func TestDockerBackend_Preflight_AcceptsCapsWithinHost(t *testing.T) {
	fake := writeFakeDocker(t, fakeDockerInfoBody(8<<30, 8)) // 8 GiB, 8 CPUs
	cfg := DefaultDockerConfig()                             // 512m / 1.0 cpus — within host
	cfg.DockerPath = fake
	b := NewDockerBackend(cfg)
	require.NoError(t, b.Preflight(context.Background()), "caps within host must pass preflight")
}

func TestDockerBackend_Preflight_RejectsInvalidTmpfsSizes(t *testing.T) {
	// ScratchSize and WorkSize are interpolated verbatim into the `--tmpfs
	// ...:size=<v>` mount specs. A malformed value would otherwise fail opaquely at
	// container-spawn time (or, for WorkSize, only once a Writable overlay run mounts
	// /work). Preflight validates both against the docker size grammar (digits +
	// optional b/k/m/g) up front, reusing parseDockerMemory, so a config typo fails
	// fast with a clear message.
	cases := []struct {
		name    string
		mutate  func(*DockerConfig)
		wantMsg string
	}{
		{"invalid work size", func(c *DockerConfig) { c.WorkSize = "notasize" }, "work_size"},
		{"invalid scratch size", func(c *DockerConfig) { c.ScratchSize = "12x" }, "scratch_size"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := writeFakeDocker(t, fakeDockerInfoBody(8<<30, 8)) // generous host so the cap-fit check passes
			cfg := DefaultDockerConfig()
			cfg.DockerPath = fake
			tc.mutate(&cfg)
			b := NewDockerBackend(cfg)
			err := b.Preflight(context.Background())
			require.Error(t, err, "a malformed tmpfs size must fail preflight fast")
			assert.Contains(t, err.Error(), "preflight")
			assert.Contains(t, err.Error(), tc.wantMsg)
		})
	}
}

func TestDockerBackendRun_SignalDeathsAreBackendErrors(t *testing.T) {
	fakeDocker := writeFakeDocker(t, fakeDockerExitBody())
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fakeDocker
	cfg.MaxConcurrent = 1
	b := NewDockerBackend(cfg)

	spec := RunSpec{
		Command:     []string{"true"},
		SnapshotDir: t.TempDir(),
	}

	for _, code := range []int{137, 139} {
		t.Run(fmt.Sprintf("exit-%d", code), func(t *testing.T) {
			t.Setenv("DOCKER_EXIT_CODE", fmt.Sprintf("%d", code))
			_, err := b.Run(context.Background(), spec)
			if err == nil {
				t.Fatalf("exit %d: expected backend error, got nil", code)
			}
			if !strings.Contains(err.Error(), "killed by signal") {
				t.Fatalf("exit %d: expected error to mention signal death, got %q", code, err.Error())
			}
		})
	}
}

func TestDockerBackendRun_WorkloadExitCodesAreResults(t *testing.T) {
	fakeDocker := writeFakeDocker(t, fakeDockerExitBody())
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fakeDocker
	cfg.MaxConcurrent = 1
	b := NewDockerBackend(cfg)

	spec := RunSpec{
		Command:     []string{"false"},
		SnapshotDir: t.TempDir(),
	}

	for _, tc := range []struct {
		code int
		want int
	}{
		{0, 0},
		{1, 1},
		{42, 42},
	} {
		t.Run(fmt.Sprintf("exit-%d", tc.code), func(t *testing.T) {
			t.Setenv("DOCKER_EXIT_CODE", fmt.Sprintf("%d", tc.code))
			res, err := b.Run(context.Background(), spec)
			if err != nil {
				t.Fatalf("exit %d: expected nil error, got %v", tc.code, err)
			}
			if res.ExitCode != tc.want {
				t.Fatalf("exit %d: expected ExitCode %d, got %d", tc.code, tc.want, res.ExitCode)
			}
		})
	}
}

func TestDockerBackend_StructLiteral_AppliesConcurrencyCap(t *testing.T) {
	fakeDocker := writeFakeDocker(t, fakeDockerExitBody())
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fakeDocker
	// Build the backend as a struct literal, bypassing NewDockerBackend, so sem
	// starts nil. The Critical-rated resource-abuse mitigation (MaxConcurrent) must
	// still apply rather than failing open.
	b := &DockerBackend{cfg: cfg}
	spec := RunSpec{Command: []string{"true"}, SnapshotDir: t.TempDir()}

	_, err := b.Run(context.Background(), spec)
	require.NoError(t, err)
	require.NotNil(t, b.sem, "a struct-literal backend must still enforce the concurrency cap, not fail open")
	assert.Equal(t, cfg.MaxConcurrent, cap(b.sem), "the live cap must match the configured MaxConcurrent")
}

func TestDockerBackend_Run_TimeoutKillsContainer(t *testing.T) {
	// exec.CommandContext only SIGKILLs the `docker run` CLI on timeout, not the
	// container the daemon runs, so the run must additionally `docker kill` the
	// named container to reclaim its caps. The fake records the kill target.
	marker := filepath.Join(t.TempDir(), "killed")
	t.Setenv("ATCR_KILL_MARKER", marker)
	fake := writeFakeDocker(t, `if [ "$1" = "kill" ]; then
  echo "$2" > "$ATCR_KILL_MARKER"
  exit 0
fi
if [ "$1" = "run" ]; then
  sleep 5
fi
exit 0`)
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fake
	b := NewDockerBackend(cfg)

	res, err := b.Run(context.Background(), RunSpec{
		Command:     []string{"x"},
		SnapshotDir: t.TempDir(),
		Timeout:     150 * time.Millisecond,
	})
	require.NoError(t, err)
	require.True(t, res.TimedOut, "the over-budget run must be flagged TimedOut")

	data, rerr := os.ReadFile(marker)
	require.NoError(t, rerr, "docker kill must be invoked on timeout to reclaim the container")
	assert.Contains(t, string(data), "atcr-sbx-", "kill must target the run's named container")
}

func TestDockerBackend_DockerCmd_ContextCancelNotTimeout(t *testing.T) {
	fake := writeFakeDocker(t, `sleep 5; exit 0`)
	cfg := DefaultDockerConfig()
	cfg.DockerPath = fake
	b := NewDockerBackend(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	err := b.dockerCmd(ctx, 5*time.Second, "version")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "context canceled")
	assert.NotContains(t, err.Error(), "timed out", "cancellations must not be reported as timeouts")
}

// TestDockerBackend_Run_CancellationClassIsTimedOut pins that BOTH cancellation-class
// context ends of a Run() — a deadline exceeded AND a parent-context cancellation —
// are folded into a TimedOut RunResult (exit 124, nil error), never a spurious
// program exit or backend fault/StartError. It mirrors the host path's
// belt-and-suspenders handling in localvalidate.go:127 and is the Run()-level
// counterpart to TestDockerBackend_DockerCmd_ContextCancelNotTimeout above (which
// pins the DIFFERENT dockerCmd/Preflight error-string path, unchanged here). The
// "deadline exceeded" row already passed before epic 32.2 Task 2; the "context
// canceled" row is the one the fold added (AC3).
func TestDockerBackend_Run_CancellationClassIsTimedOut(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(t *testing.T) context.Context
		timeout time.Duration
	}{
		{
			// A short RunSpec timeout: the backend's own deadline fires first.
			name:    "deadline exceeded",
			setup:   func(*testing.T) context.Context { return context.Background() },
			timeout: 150 * time.Millisecond,
		},
		{
			// A long RunSpec timeout but the parent context is cancelled mid-run, so
			// runCtx.Err() is context.Canceled (not DeadlineExceeded).
			name: "context canceled",
			setup: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				go func() {
					time.Sleep(50 * time.Millisecond)
					cancel()
				}()
				return ctx
			},
			timeout: 5 * time.Second,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The fake answers `kill` instantly so the on-timeout container reap does
			// not itself block on the sleeping `run`.
			fake := writeFakeDocker(t, `if [ "$1" = "kill" ]; then exit 0; fi
if [ "$1" = "run" ]; then sleep 5; fi
exit 0`)
			cfg := DefaultDockerConfig()
			cfg.DockerPath = fake
			b := NewDockerBackend(cfg)

			res, err := b.Run(tc.setup(t), RunSpec{
				Command:     []string{"x"},
				SnapshotDir: t.TempDir(),
				Timeout:     tc.timeout,
			})
			require.NoError(t, err, "a cancellation-class run end must not surface as a backend fault/StartError")
			require.True(t, res.TimedOut, "deadline OR cancellation must be folded into TimedOut")
			require.Equal(t, timeoutExitCode, res.ExitCode, "the timeout exit code (124) must be set, not a signal-death code")
		})
	}
}

// requireBusyBoxTarEnv names the variable that, set to 1, makes seedCopyTars
// fail when BusyBox tar is not covered instead of logging it. The heavy Go Test
// shard sets it (.github/workflows/ci.yml).
const requireBusyBoxTarEnv = "ATCR_REQUIRE_BUSYBOX_TAR"

// seedCopyTars returns the tar implementations the host-side seed-copy tests run
// against, each as a directory to prepend to PATH so `tar` resolves to it. The
// container images differ: alpine ships BusyBox tar and golang (Debian) ships GNU
// tar, so the script must behave the same under both. The host `tar` is always
// covered; BusyBox is covered when a `busybox` binary on PATH was built with
// --exclude support. Alpine's is (CONFIG_FEATURE_TAR_FROM=y); Ubuntu's is not,
// and against it the seed copy fails closed with 125, so it is no stand-in for
// the alpine image, and `apt install busybox` on the Ubuntu CI runners is no use.
// CI instead puts an Alpine-built busybox (the static build from the default
// image's release) on PATH in the heavy Go Test shard and sets
// ATCR_REQUIRE_BUSYBOX_TAR=1, under which a missing or --exclude-less busybox
// fails the tests rather than leaving BusyBox tar uncovered. Locally, without
// the variable, the gap is only logged.
func seedCopyTars(t *testing.T) map[string]string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("seed-copy script is POSIX sh")
	}
	host, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("no tar on PATH")
	}
	tars := map[string]string{"host": filepath.Dir(host)}
	uncovered := func(format string, args ...any) map[string]string {
		msg := fmt.Sprintf(format, args...) + ": BusyBox tar not covered in this run"
		if os.Getenv(requireBusyBoxTarEnv) == "1" {
			t.Fatalf("%s (%s=1 requires it)", msg, requireBusyBoxTarEnv)
		}
		t.Log(msg)
		return tars
	}
	bb, err := exec.LookPath("busybox")
	if err != nil {
		return uncovered("busybox not on PATH")
	}
	// BusyBox prints its usage and exits non-zero for --help; only the text matters.
	help, _ := exec.Command(bb, "tar", "--help").CombinedOutput()
	if !strings.Contains(string(help), "--exclude") {
		return uncovered("%s tar has no --exclude", bb)
	}
	dir := t.TempDir()
	// The skeleton pass's find, mkdir and sh are BusyBox applets on alpine too.
	for _, applet := range []string{"tar", "find", "mkdir", "sh"} {
		require.NoError(t, os.Symlink(bb, filepath.Join(dir, applet)))
	}
	tars["busybox"] = dir
	return tars
}

// TestSeedCopyTars_DocPinsCIBusyBoxCoverage pins the seedCopyTars doc comment:
// CI covers BusyBox tar with an Alpine-built busybox under
// ATCR_REQUIRE_BUSYBOX_TAR, and cannot use `apt install busybox` because
// Ubuntu's busybox has no --exclude.
func TestSeedCopyTars_DocPinsCIBusyBoxCoverage(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "docker_test.go", nil, parser.ParseComments)
	require.NoError(t, err)
	var doc string
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "seedCopyTars" {
			doc = fn.Doc.Text()
		}
	}
	require.NotEmpty(t, doc, "seedCopyTars must keep its doc comment")
	for _, want := range []string{"Alpine-built busybox", requireBusyBoxTarEnv, "apt install busybox", "--exclude"} {
		assert.Contains(t, doc, want, "the doc comment must say how CI covers BusyBox tar and why it cannot get it from apt")
	}
}

// seedCopyChildPATH returns a PATH dir holding only the host tools the host
// seed copy needs, so a child test run sees no busybox unless one is added.
func seedCopyChildPATH(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"tar", "sh", "find", "mkdir", "touch"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("no %s on PATH", tool)
		}
		require.NoError(t, os.Symlink(p, filepath.Join(dir, tool)))
	}
	return dir
}

// runSeedCopyChild re-runs TestWritableSetup_HostRunExcludesHeavyDirs in a
// child test binary with PATH and ATCR_REQUIRE_BUSYBOX_TAR replaced.
func runSeedCopyChild(t *testing.T, path, req string) (string, error) {
	t.Helper()
	env := []string{"PATH=" + path}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PATH=") && !strings.HasPrefix(kv, requireBusyBoxTarEnv+"=") {
			env = append(env, kv)
		}
	}
	if req != "" {
		env = append(env, requireBusyBoxTarEnv+"="+req)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestWritableSetup_HostRunExcludesHeavyDirs$", "-test.count=1", "-test.v")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestSeedCopyTars_RequiredBusyBoxFailsWhenNotCovered pins the CI assertion
// (epic 130 T5): with ATCR_REQUIRE_BUSYBOX_TAR=1, as the heavy Go Test shard
// sets it, a missing busybox or one without tar --exclude fails the seed-copy
// tests instead of quietly running the host tar alone. Without the variable the
// same PATH still passes on the host tar, so local runs keep working.
func TestSeedCopyTars_RequiredBusyBoxFailsWhenNotCovered(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("seed-copy script is POSIX sh")
	}
	noExclude := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(noExclude, "busybox"),
		[]byte("#!/bin/sh\necho 'Usage: tar -[cxt] [-f TARFILE] [-C DIR] [FILE]...'\nexit 1\n"), 0o755))

	t.Run("absent and required fails", func(t *testing.T) {
		out, err := runSeedCopyChild(t, seedCopyChildPATH(t), "1")
		require.Error(t, err, "a required busybox that is absent must fail: %s", out)
		assert.Contains(t, out, "busybox not on PATH")
		assert.Contains(t, out, requireBusyBoxTarEnv+"=1")
	})
	t.Run("no --exclude and required fails", func(t *testing.T) {
		out, err := runSeedCopyChild(t, noExclude+string(os.PathListSeparator)+seedCopyChildPATH(t), "1")
		require.Error(t, err, "a required busybox without --exclude must fail: %s", out)
		assert.Contains(t, out, "tar has no --exclude")
		assert.Contains(t, out, requireBusyBoxTarEnv+"=1")
	})
	t.Run("absent and not required passes on host tar", func(t *testing.T) {
		out, err := runSeedCopyChild(t, seedCopyChildPATH(t), "")
		require.NoError(t, err, "without %s the host tar alone must pass: %s", requireBusyBoxTarEnv, out)
		assert.Contains(t, out, "--- PASS: TestWritableSetup_HostRunExcludesHeavyDirs/host/")
		assert.NotContains(t, out, "TestWritableSetup_HostRunExcludesHeavyDirs/busybox/")
	})
}

// TestSeedCopyTars_HeavyShardProvisionsAlpineBusyBox pins the CI side of epic
// 130 T5: the heavy Go Test shard, which runs this package, installs an
// Alpine-built busybox from the default sandbox image's release and sets
// ATCR_REQUIRE_BUSYBOX_TAR so the BusyBox seed-copy case cannot drop out of CI.
// Ubuntu's apt busybox has no tar --exclude. Epic 174 T3: the busybox-static
// package is a sha256-pinned artifact, not an apk add from the live repo.
func TestSeedCopyTars_HeavyShardProvisionsAlpineBusyBox(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	require.NoError(t, err)
	var wf struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Include []map[string]string `yaml:"include"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
			Steps []struct {
				Name string            `yaml:"name"`
				If   string            `yaml:"if"`
				Run  string            `yaml:"run"`
				Env  map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &wf))
	job, ok := wf.Jobs["test"]
	require.True(t, ok, "ci.yml must keep its sharded test job")

	var heavy bool
	for _, m := range job.Strategy.Matrix.Include {
		if m["name"] == "heavy" {
			heavy = strings.Contains(m["packages"], "./internal/sandbox/")
		}
	}
	require.True(t, heavy, "the heavy shard must run ./internal/sandbox/...")

	tag := strings.TrimPrefix(DefaultDockerConfig().Image, "alpine:")
	require.NotEqual(t, DefaultDockerConfig().Image, tag, "the default sandbox image must stay Alpine")
	release := "https://dl-cdn.alpinelinux.org/alpine/v" + tag + "/main/x86_64/"

	var provisioned, required bool
	for i, s := range job.Steps {
		if s.Name == "Run Tests" {
			assert.Equal(t, "${{ matrix.name == 'heavy' && '1' || '' }}", s.Env[requireBusyBoxTarEnv],
				"the heavy shard's test run must require BusyBox tar coverage")
			required = true
			continue
		}
		if !strings.Contains(s.Run, "busybox") {
			continue
		}
		provisioned = true
		assert.False(t, required, "busybox must be on PATH before the tests run (step %d)", i)
		assert.Equal(t, "matrix.name == 'heavy'", s.If)
		assert.Contains(t, s.Run, release+"busybox-static-", "busybox must come from the default sandbox image's Alpine release")
		assert.Contains(t, s.Run, "busybox-static", "a dynamically linked Alpine busybox needs musl and does not run on the Ubuntu runner")
		assert.Regexp(t, `[0-9a-f]{64}  \S*busybox-static`, s.Run, "the artifact must be pinned by its sha256")
		assert.Contains(t, s.Run, "sha256sum -c", "the step must verify the artifact's checksum")
		assert.NotRegexp(t, `\bapk\s+add\b`, s.Run, "apk add resolves from the live Alpine repo, so the binary is not pinned")
		assert.Contains(t, s.Run, "--exclude", "the step must check the provisioned tar has --exclude")
		assert.NotContains(t, s.Run, "apt", "Ubuntu's busybox has no tar --exclude")
	}
	assert.True(t, provisioned, "the test job must provision an Alpine-built busybox")
	assert.True(t, required, "the test job must keep its Run Tests step")
}

// renderSeedScript points the fixed /src and /work paths of a setup script at
// host directories, so the exact text the container runs can run under host sh.
func renderSeedScript(t *testing.T, script, src, work string) string {
	t.Helper()
	require.Contains(t, script, "/src")
	require.Contains(t, script, "/work")
	return strings.NewReplacer("/src", src, "/work", work).Replace(script)
}

// seedCopyTree builds a snapshot with every excluded dir (top level and nested)
// plus dirs and dotfiles that must survive the copy.
func seedCopyTree(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	for _, f := range []string{
		".git/HEAD", "node_modules/left-pad/index.js", "vendor/mod/a.go", ".terraform/plugin",
		"pkg/node_modules/x.js", "pkg/vendor/b.go",
		"target/release/app", "dist/bundle.js", "build/out.o", "main.go", "pkg/lib.go",
		".gitignore", ".github/workflows/ci.yml", ".env",
	} {
		p := filepath.Join(src, filepath.FromSlash(f))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(f), 0o644))
	}
	return src
}

func TestWritableSetup_HostRunExcludesHeavyDirs(t *testing.T) {
	// Epic 47.0 T1: run the rendered setup text under sh against a temp tree. The
	// excluded dirs (.git, node_modules, vendor, .terraform — at any depth) are
	// absent from /work; build outputs and dotfiles that merely share a prefix stay.
	for name, dir := range seedCopyTars(t) {
		for _, mode := range []string{"command", "script"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				src := seedCopyTree(t)
				work := t.TempDir()
				var cmd *exec.Cmd
				if mode == "command" {
					cmd = exec.Command("sh", "-c", renderSeedScript(t, writableSetupExec, src, work), "--", "touch", "ran")
				} else {
					cmd = exec.Command("sh", "-s")
					cmd.Stdin = strings.NewReader(renderSeedScript(t, writableSetupPrefix, src, work) + "touch ran\n")
				}
				cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "setup script failed: %s", out)

				for _, gone := range []string{".git", "node_modules", "vendor", ".terraform", "pkg/node_modules", "pkg/vendor"} {
					assert.NoFileExists(t, filepath.Join(work, gone), "%s must be excluded from the seed copy", gone)
					assert.NoDirExists(t, filepath.Join(work, gone), "%s must be excluded from the seed copy", gone)
				}
				for _, kept := range []string{
					"target/release/app", "dist/bundle.js", "build/out.o", "main.go", "pkg/lib.go",
					".gitignore", ".github/workflows/ci.yml", ".env",
				} {
					got, err := os.ReadFile(filepath.Join(work, filepath.FromSlash(kept)))
					require.NoError(t, err, "%s must be copied", kept)
					assert.Equal(t, kept, string(got))
				}
				assert.FileExists(t, filepath.Join(work, "ran"), "the workload must run with /work as its cwd")
			})
		}
	}
}

// failingTarDir returns a PATH dir whose `tar` fails the create (-cf) or
// extract (-xf) side of the pipe with exit 2. A failing create still streams a
// complete archive first, so the extractor succeeds and only the producer's own
// exit status can reveal the failure.
func failingTarDir(t *testing.T, realDir, side string) string {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf("#!/bin/sh\nfor a; do\n  if [ \"$a\" = %q ]; then\n    %q \"$@\"\n    exit 2\n  fi\ndone\nexec %q \"$@\"\n",
		side, filepath.Join(realDir, "tar"), filepath.Join(realDir, "tar"))
	if side == "-xf" {
		body = fmt.Sprintf("#!/bin/sh\nfor a; do\n  if [ \"$a\" = %q ]; then\n    cat >/dev/null\n    exit 2\n  fi\ndone\nexec %q \"$@\"\n",
			side, filepath.Join(realDir, "tar"))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tar"), []byte(body), 0o755))
	return dir
}

func TestWritableSetup_HostRunTarFailureExits125(t *testing.T) {
	// Epic 47.0 T1: the seed copy stays fail-closed without pipefail (not portable
	// across alpine and golang images). A failing producing tar — or extracting
	// tar — exits 125 and the workload never runs.
	for name, dir := range seedCopyTars(t) {
		for _, side := range []string{"-cf", "-xf"} {
			for _, mode := range []string{"command", "script"} {
				t.Run(name+"/"+side+"/"+mode, func(t *testing.T) {
					src := seedCopyTree(t)
					work := t.TempDir()
					marker := filepath.Join(t.TempDir(), "ran")
					var cmd *exec.Cmd
					if mode == "command" {
						cmd = exec.Command("sh", "-c", renderSeedScript(t, writableSetupExec, src, work), "--", "touch", marker)
					} else {
						cmd = exec.Command("sh", "-s")
						cmd.Stdin = strings.NewReader(renderSeedScript(t, writableSetupPrefix, src, work) + "touch '" + marker + "'\n")
					}
					cmd.Env = append(os.Environ(), "PATH="+failingTarDir(t, dir, side)+string(os.PathListSeparator)+os.Getenv("PATH"))
					out, err := cmd.CombinedOutput()
					var exitErr *exec.ExitError
					require.ErrorAs(t, err, &exitErr, "a failing %s tar must fail the setup: %s", side, out)
					assert.Equal(t, 125, exitErr.ExitCode(), "a failing %s tar must exit 125: %s", side, out)
					assert.NoFileExists(t, marker, "the workload must not run after a failed seed copy")
				})
			}
		}
	}
}

// chmodTreeWritable restores the owner write bit on every dir under root, so a
// test tree holding a read-only dir can be removed by t.TempDir's cleanup.
func chmodTreeWritable(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() {
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err == nil && info.IsDir() {
				_ = os.Chmod(p, info.Mode().Perm()|0o700)
			}
			return nil
		})
	})
}

func TestWritableSetup_HostRunCopiesReadOnlyDir(t *testing.T) {
	// Epic 86 T6: a non-empty snapshot dir its owner cannot write (0555) is
	// copied. BusyBox tar applies a dir's mode as soon as it extracts the dir
	// entry, so without a writable skeleton it cannot create the dir's contents
	// and the seed copy exits 125; GNU tar defers dir modes to the end.
	for name, dir := range seedCopyTars(t) {
		for _, mode := range []string{"command", "script"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				src := seedCopyTree(t)
				work := t.TempDir()
				chmodTreeWritable(t, src)
				chmodTreeWritable(t, work)
				for _, f := range []string{"locked/file.txt", "locked/sub/deep.txt", "pkg/locked/inner.txt"} {
					p := filepath.Join(src, filepath.FromSlash(f))
					require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
					require.NoError(t, os.WriteFile(p, []byte(f), 0o644))
				}
				for _, d := range []string{"locked/sub", "locked", "pkg/locked"} {
					require.NoError(t, os.Chmod(filepath.Join(src, filepath.FromSlash(d)), 0o555))
				}
				var cmd *exec.Cmd
				if mode == "command" {
					cmd = exec.Command("sh", "-c", renderSeedScript(t, writableSetupExec, src, work), "--", "touch", "ran")
				} else {
					cmd = exec.Command("sh", "-s")
					cmd.Stdin = strings.NewReader(renderSeedScript(t, writableSetupPrefix, src, work) + "touch ran\n")
				}
				cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "a read-only snapshot dir must not fail the seed copy: %s", out)

				for _, kept := range []string{"locked/file.txt", "locked/sub/deep.txt", "pkg/locked/inner.txt", "main.go", ".github/workflows/ci.yml"} {
					got, err := os.ReadFile(filepath.Join(work, filepath.FromSlash(kept)))
					require.NoError(t, err, "%s must be copied", kept)
					assert.Equal(t, kept, string(got))
				}
				for _, gone := range []string{".git", "node_modules", "vendor", ".terraform", "pkg/node_modules", "pkg/vendor"} {
					assert.NoFileExists(t, filepath.Join(work, gone), "%s must be excluded from the seed copy", gone)
					assert.NoDirExists(t, filepath.Join(work, gone), "%s must be excluded from the seed copy", gone)
				}
				assert.FileExists(t, filepath.Join(work, "ran"), "the workload must run with /work as its cwd")
			})
		}
	}
}

func TestWritableSetup_HostRunSkeletonFailureExits125(t *testing.T) {
	// Epic 86 T6: the find pass that pre-creates the writable dir skeleton is
	// part of the seed copy, so its failure exits 125 before tar runs and the
	// workload never runs.
	for name, dir := range seedCopyTars(t) {
		for _, mode := range []string{"command", "script"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				src := seedCopyTree(t)
				work := t.TempDir()
				marker := filepath.Join(t.TempDir(), "ran")
				failing := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(failing, "find"), []byte("#!/bin/sh\nexit 2\n"), 0o755))
				var cmd *exec.Cmd
				if mode == "command" {
					cmd = exec.Command("sh", "-c", renderSeedScript(t, writableSetupExec, src, work), "--", "touch", marker)
				} else {
					cmd = exec.Command("sh", "-s")
					cmd.Stdin = strings.NewReader(renderSeedScript(t, writableSetupPrefix, src, work) + "touch '" + marker + "'\n")
				}
				cmd.Env = append(os.Environ(), "PATH="+failing+string(os.PathListSeparator)+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
				out, err := cmd.CombinedOutput()
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr, "a failing find pass must fail the setup: %s", out)
				assert.Equal(t, 125, exitErr.ExitCode(), "a failing find pass must exit 125: %s", out)
				assert.NoFileExists(t, marker, "the workload must not run after a failed seed copy")
				entries, err := os.ReadDir(work)
				require.NoError(t, err)
				assert.Empty(t, entries, "tar must not run after a failed find pass")
			})
		}
	}
}

func TestWritableSeedCopy_ExtractsWithoutRestoringPerms(t *testing.T) {
	// Epic 86 T6: run as uid 0, BusyBox tar chmods each pre-created skeleton dir
	// to its archived mode unless --no-same-permissions is given, and under
	// --cap-drop ALL root then cannot write a 0555 dir's contents. The host test
	// runs as the invoking user, for whom BusyBox never restores modes, so it
	// cannot show this; the extracting tar's flag is pinned here instead.
	assert.Contains(t, writableSeedCopy, "tar -C /work --no-same-permissions -xf -")
	assert.Less(t, strings.Index(writableSeedCopy, "find . "), strings.Index(writableSeedCopy, "tar -C /src -cf -"),
		"the writable dir skeleton must exist before tar extracts")
}
