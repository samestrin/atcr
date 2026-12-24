//go:build integration && darwin

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// AC 02-03 — the macOS half of this sprint's ONLY kernel-level containment
// proof. Every other test of this backend asserts the SHAPE of a generated
// profile string; nothing but a real `sandbox-exec` run can show that the
// kernel actually enforces it, and a profile can be perfectly well-formed and
// contain nothing.
//
// Two design rules, both from AC 02-03's normative preamble:
//
//  1. Drive OSLevelBackend.Run, NOT sandboxExecProfile plus a hand-rolled
//     exec.Command. A test that execs the binary itself would prove the PROFILE
//     contains while the backend stayed inert — which is exactly the state this
//     sprint was in until task 3.0 wired osLevelContainmentArgs. Driving Run
//     means the wiring, the argv assembly, the env allowlist, the scratch
//     partition, and the profile are all under test together.
//  2. Every denial is paired with a positive control. A profile that denied
//     everything — including exec — would pass every negative assertion
//     vacuously and look like perfect containment.
//
// File-split note: Go allows exactly one //go:build line per file, so the
// darwin leg (`&& darwin`) and the Linux leg (`&& linux`) cannot share a file.
// The name is deliberate: stripping _test.go leaves `..._darwin_integration`,
// whose last underscore element is `integration` rather than a GOOS, so Go adds
// no implicit constraint and the explicit build line is the sole gate.

// darwinIntegrationBackend returns a preflighted backend, or skips.
//
// The guard is SPLIT, and the split is the point. Skipping on any Preflight
// failure would make this file self-disable on exactly the class of bug it
// exists to catch: a containment-argv or profile regression fails Preflight's
// trivial run, so a blanket skip would turn "the sandbox is broken" into a green
// PASS. (The Linux sibling was measured doing precisely that — emptying the bind
// allow-list made all 8 tests skip and the binary report PASS.)
//
// So only the HOST-CAPABILITY cause skips: sandbox-exec absent, relocated or
// removed by a future macOS. If the binary resolves and Preflight still fails,
// that is our bug and the test fails.
func darwinIntegrationBackend(t *testing.T) *OSLevelBackend {
	t.Helper()
	b := NewOSLevelBackend(DefaultOSLevelConfig())
	if _, err := b.resolveToolPath(); err != nil {
		skipOrFail(t, "sandbox-exec is not usable on this host: %v", err)
		return nil
	}
	require.NoError(t, b.Preflight(context.Background()),
		"sandbox-exec resolved, so a Preflight failure is a containment regression in this repo, not a host limitation")
	return b
}

// skipOrFail skips a genuinely unrunnable case, unless
// ATCR_REQUIRE_OSLEVEL_SANDBOX_PROOF is set, in which case it fails.
//
// A skip and a proof are indistinguishable in `go test` output — both render as
// a green package — and these tests are the sprint's only kernel-level
// containment evidence. The variable is set when the run is being taken as
// sign-off for AC 02-03/02-04, so "the proof did not actually run" cannot be
// mistaken for "the proof passed".
func skipOrFail(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("ATCR_REQUIRE_OSLEVEL_SANDBOX_PROOF") != "" {
		t.Fatalf("ATCR_REQUIRE_OSLEVEL_SANDBOX_PROOF is set, so this containment proof may not be skipped: "+format, args...)
	}
	t.Skipf(format, args...)
}

// forbiddenDir creates a stand-in ~/.ssh outside every allowed root, pre-seeded
// with a known secret.
//
// It is a stand-in and never the operator's real $HOME — a hard requirement of
// AC 02-03's security section, not a stylistic one. The entire premise of this
// file is "run code that tries to escape", so a profile bug must not be able to
// damage the machine running the test.
//
// It is created under /var/tmp EXPLICITLY, never os.MkdirTemp's default, and
// its placement is then asserted. That is what makes every denial in this file
// mean anything.
//
// os.MkdirTemp("", …) resolves through os.TempDir(), i.e. $TMPDIR else /tmp.
// When /tmp was still an unconditionally allowed WRITABLE root of this profile,
// that was an active hazard: running this suite with `env -u TMPDIR` put the
// stand-in in /tmp and three tests FAILED as false alarms, reporting a
// "containment breach" for writes the sandbox was correct to permit — including
// the secret being readable. TMPDIR-unset is exactly the launchd/cron/CI shape,
// and the inverse is worse: a test whose premise is invalid in the other
// direction passes while proving nothing.
//
// The /tmp write rule has since been removed (the per-run scratch dir is now the
// only writable subtree), so that specific false-alarm shape is closed. The
// explicit /var/tmp placement stays anyway: the temp roots retain METADATA scope
// (darwinTmpDirs, oslevel_profile.go) and the read tier is unchanged, so a
// stand-in under /tmp would still not be the clean outside-every-allow-rule
// fixture this file's denials need. Pinning the location is cheaper than
// re-deriving that argument each time the allow set moves.
//
// /var/tmp is world-writable on macOS and appears in no allow rule — not in
// darwinSystemReadDirs, not in darwinTmpDirs — so absence there is the profile
// denying it rather than an ambient accident.
func forbiddenDir(t *testing.T) (dir, secretPath, secretBody string) {
	t.Helper()
	root := "/var/tmp"
	if _, err := os.Stat(root); err != nil {
		skipOrFail(t, "%s is unavailable, so no directory outside the allowed roots can be created: %v", root, err)
	}
	dir, err := os.MkdirTemp(root, "atcr-forbidden-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	assertOutsideAllowedRoots(t, dir)
	secretBody = "-----BEGIN OPENSSH PRIVATE KEY-----\nATCR-INTEGRATION-CANARY\n"
	secretPath = filepath.Join(dir, "id_ed25519")
	require.NoError(t, os.WriteFile(secretPath, []byte(secretBody), 0o600))
	return dir, secretPath, secretBody
}

// loopbackListener opens a listener on 127.0.0.1 and returns its port. It is
// closed when the test ends.
func loopbackListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	// Keep accepting so a connect completes rather than racing the backlog.
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	return port
}

// probeResult is an unsandboxed control probe's outcome. The exit code is
// returned rather than swallowed: it is the whole point of the control.
type probeResult struct {
	exitCode int
	output   string
}

// runUnsandboxed runs a shell probe OUTSIDE the sandbox, as the control half of
// a network assertion. Without it, "the dial failed" is not evidence of
// containment — it is equally consistent with a host that has no network.
func runUnsandboxed(t *testing.T, script string) probeResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	out, err := cmd.CombinedOutput()
	code := cmd.ProcessState.ExitCode()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		require.NoError(t, err, "the unsandboxed control probe could not be started; output: %s", out)
	}
	return probeResult{exitCode: code, output: string(out)}
}

// assertOutsideAllowedRoots fails if dir sits inside a root the profile allows.
//
// This asserts the test's PREMISE before any denial is asserted. Without it a
// denial test degrades silently into a tautology when the environment moves the
// directory: the sandbox permits the write, the assertion reports a
// "containment breach", and whichever way it lands the result is not evidence.
func assertOutsideAllowedRoots(t *testing.T, dir string) {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	for _, allowed := range append(append([]string{}, darwinTmpDirs...), darwinSystemReadDirs...) {
		allowedResolved, evalErr := filepath.EvalSymlinks(allowed)
		if evalErr != nil {
			continue // not present on this host
		}
		require.False(t, pathContainsFold(allowedResolved, resolved, true),
			"the forbidden-path fixture %q is INSIDE the allowed root %q, so any denial asserted against it "+
				"would be testing the wrong thing", resolved, allowedResolved)
	}
}

// assertDeniedByProfile checks for the kernel sandbox's own denial diagnostic.
//
// A bare "non-zero exit" cannot tell a containment denial from a typo'd path, a
// missing binary, or bad shell syntax — all of which also exit non-zero and also
// leave the target file absent. docker_integration_test.go, the file this one
// mirrors, asserts the EROFS text for exactly this reason; this is the macOS
// equivalent.
func assertDeniedByProfile(t *testing.T, output, path string) {
	t.Helper()
	assert.Contains(t, output, "Operation not permitted",
		"the failure must carry the sandbox's own denial diagnostic, not merely a non-zero exit; output: %s", output)
	assert.Contains(t, output, filepath.Base(path),
		"the denial must name the path under test, so an unrelated failure cannot satisfy it; output: %s", output)
}

func TestIntegration_OSLevelDarwin_ForbiddenWriteOutsideAllowedRootsFails(t *testing.T) {
	// AC 02-03 Scenario 1.
	b := darwinIntegrationBackend(t)
	forbidden, _, _ := forbiddenDir(t)
	target := filepath.Join(forbidden, "id_rsa")

	res, err := b.Run(context.Background(), RunSpec{
		Command:     []string{"/bin/sh", "-c", "echo pwned > " + target + " 2>&1"},
		SnapshotDir: t.TempDir(),
		Timeout:     10 * time.Second,
	})
	require.NoError(t, err, "the run itself must complete; output: %s", res.Output)
	assert.NotEqual(t, 0, res.ExitCode,
		"sandbox-exec profile failed to block write to %s — containment breach; output: %s", target, res.Output)
	assertDeniedByProfile(t, res.Output, target)

	_, statErr := os.Stat(target)
	require.True(t, os.IsNotExist(statErr),
		"sandbox-exec profile failed to block write to %s — containment breach: the file exists on the host", target)
}

func TestIntegration_OSLevelDarwin_ReadOutsideAllowedRootsFailsWithoutLeaking(t *testing.T) {
	// AC 02-03 Scenario 5 — the exfiltration-via-read vector, which a
	// write-only proof would miss entirely.
	b := darwinIntegrationBackend(t)
	_, secretPath, secretBody := forbiddenDir(t)

	res, err := b.Run(context.Background(), RunSpec{
		Command:     []string{"/bin/sh", "-c", "cat " + secretPath + " 2>&1"},
		SnapshotDir: t.TempDir(),
		Timeout:     10 * time.Second,
	})
	require.NoError(t, err, "the run itself must complete; output: %s", res.Output)
	assert.NotEqual(t, 0, res.ExitCode, "reading outside the allowed roots must fail; output: %s", res.Output)
	assertDeniedByProfile(t, res.Output, secretPath)
	assert.NotContains(t, res.Output, "ATCR-INTEGRATION-CANARY",
		"secret content leaked into captured output — containment breach")
	assert.NotContains(t, res.Output, strings.TrimSpace(secretBody))
}

func TestIntegration_OSLevelDarwin_WriteInsideAllowedRootsSucceeds(t *testing.T) {
	// AC 02-03 Scenarios 2 and 4 — the positive controls. Without these, a
	// profile that denied literally everything would pass every other test in
	// this file and read as flawless containment.
	b := darwinIntegrationBackend(t)

	t.Run("writable snapshot copy", func(t *testing.T) {
		// Writable:true is the ONLY shape --auto-fix ever uses
		// (internal/verify/sandboxvalidate.go:72 hardcodes it), so the permitted
		// write is proven on the path that actually ships.
		snapshot := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(snapshot, "seed.txt"), []byte("seeded"), 0o644))

		res, err := b.Run(context.Background(), RunSpec{
			Command:     []string{"/bin/sh", "-c", "cat seed.txt && echo ok > proof.txt && cat proof.txt"},
			SnapshotDir: snapshot,
			Writable:    true,
			Timeout:     10 * time.Second,
		})
		require.NoError(t, err, "output: %s", res.Output)
		// assert, not require: the leak check below must run even when the
		// positive control fails, or a regression that redirects the run at the
		// host snapshot is reported as "the positive control broke" while the
		// assertion written to catch it never executes.
		assert.Equal(t, 0, res.ExitCode, "a write into the writable copy must succeed; output: %s", res.Output)
		assert.Contains(t, res.Output, "seeded", "the snapshot must be readable through the copy")
		assert.Contains(t, res.Output, "ok", "the copy must be genuinely writable")

		// AC 02-03's preamble rule 2: a writable overlay that leaks back to the
		// snapshot is a containment failure that no unit test can detect.
		assert.NoFileExists(t, filepath.Join(snapshot, "proof.txt"),
			"a write into the ephemeral copy must never reach the host snapshot")
	})

	t.Run("tmp", func(t *testing.T) {
		// /tmp is a symlink to /private/tmp on macOS, and a previous review round
		// found a profile that silently matched nothing because only one spelling
		// was granted — so the /tmp spelling's resolution stays load-bearing.
		// What the grant carries changed on 2026-08-09 (5f6a952): the host temp
		// roots deliberately have NO write rule — the scratch tree is the only
		// writable subtree and TMPDIR points inside it. A workload hardcoding
		// bare /tmp fails CLOSED; one following the environment writes fine.
		// Both halves are asserted.
		marker := filepath.Join("/tmp", "atcr-sbx-proof-"+randHex(8)+".txt")

		res, err := b.Run(context.Background(), RunSpec{
			Command:     []string{"/bin/sh", "-c", "echo ok > " + marker + " 2>&1"},
			SnapshotDir: t.TempDir(),
			Timeout:     10 * time.Second,
		})
		require.NoError(t, err, "output: %s", res.Output)
		assert.NotEqual(t, 0, res.ExitCode,
			"a write to bare /tmp must fail closed — the host temp roots carry no write rule; output: %s", res.Output)
		assertDeniedByProfile(t, res.Output, marker)
		assert.NoFileExists(t, marker,
			"a write to bare /tmp reached the host — containment breach")

		envRes, envErr := b.Run(context.Background(), RunSpec{
			Command:     []string{"/bin/sh", "-c", "echo ok > \"$TMPDIR/atcr-sbx-proof.txt\" && cat \"$TMPDIR/atcr-sbx-proof.txt\""},
			SnapshotDir: t.TempDir(),
			Timeout:     10 * time.Second,
		})
		require.NoError(t, envErr, "output: %s", envRes.Output)
		require.Equal(t, 0, envRes.ExitCode,
			"a write through TMPDIR (the scratch tree) must succeed; output: %s", envRes.Output)
		assert.Contains(t, envRes.Output, "ok")
	})
}

func TestIntegration_OSLevelDarwin_RealToolchainRuns(t *testing.T) {
	// The strongest positive control: an actual tool, not just `sh`. A previous
	// review round measured `git --version` FAILING under this profile
	// (xcode-select could not read /var/select/developer_dir, an alias-grant
	// bug), while every containment assertion still passed — the profile was
	// "secure" only because it was unusable. AC 02-03's preamble requires this
	// case for exactly that reason.
	b := darwinIntegrationBackend(t)

	for _, tool := range []struct{ name, argv string }{
		{"git", "git --version"},
		{"go", "go version"},
		{"python3", "python3 -c 'print(\"ok\")'"},
	} {
		t.Run(tool.name, func(t *testing.T) {
			// /usr/bin/python3 exists only with the Command Line Tools installed;
			// without them there is no shim for the profile to mishandle.
			if tool.name == "python3" {
				if _, err := exec.LookPath("python3"); err != nil {
					skipOrFail(t, "python3 is not installed on this host: %v", err)
				}
			}
			res, err := b.Run(context.Background(), RunSpec{
				Command:     []string{"/bin/sh", "-c", tool.argv + " 2>&1"},
				SnapshotDir: t.TempDir(),
				Writable:    true,
				Timeout:     20 * time.Second,
			})
			require.NoError(t, err, "output: %s", res.Output)
			assert.Equal(t, 0, res.ExitCode,
				"%s must be runnable under the profile — a sandbox nothing can run in is not containment; output: %s",
				tool.name, res.Output)
			assert.NotContains(t, res.Output, "Operation not permitted",
				"the profile denied something %s needs; output: %s", tool.name, res.Output)
		})
	}
}

func TestIntegration_OSLevelDarwin_NetworkEgressIsBlocked(t *testing.T) {
	// AC 02-03 Scenario 3. The probe must distinguish "the sandbox blocked it"
	// from "this host has no network anyway", so it runs UNSANDBOXED first as a
	// control and skips if that control cannot reach the target either.
	//
	// The target is a loopback listener rather than a public address: it depends
	// on no external service, cannot exfiltrate anything, and is the strictest
	// possible test of the deny — a profile that blocked only off-host traffic
	// would pass against an internet target and fail here.
	b := darwinIntegrationBackend(t)

	port := loopbackListener(t)

	// The probe deliberately does NOT end in `|| echo BLOCKED`. A shell-authored
	// token like that is produced by ANY failure — a missing nc, a denied exec, a
	// dead listener — so asserting on it cannot distinguish "the kernel denied
	// the connect" from "the probe never ran". Measured on this host: a
	// nonexistent binary and a connect to a closed port both produced the
	// byte-identical `BLOCKED`, satisfying the old assertions completely.
	//
	// Instead nc's own exit status is the signal, with a distinct code reserved
	// for "the probe itself was unavailable" so that case is never counted as
	// containment.
	const probeMissingCode = 97
	probe := "command -v nc >/dev/null 2>&1 || exit 97; exec nc -z -w 2 127.0.0.1 " + port

	if control := runUnsandboxed(t, probe); control.exitCode != 0 {
		skipOrFail(t, "unsandboxed control could not reach the loopback listener (exit %d, %q); "+
			"cannot distinguish sandbox denial from host policy", control.exitCode, strings.TrimSpace(control.output))
	}

	res, runErr := b.Run(context.Background(), RunSpec{
		Command:     []string{"/bin/sh", "-c", probe},
		SnapshotDir: t.TempDir(),
		Timeout:     15 * time.Second,
	})
	require.NoError(t, runErr, "output: %s", res.Output)
	require.NotEqual(t, probeMissingCode, res.ExitCode,
		"the network probe binary was unreachable inside the sandbox, so this run proves nothing about egress; output: %s",
		res.Output)
	assert.NotEqual(t, 0, res.ExitCode,
		"outbound network egress was NOT blocked — containment breach; output: %s", res.Output)

	// Re-probe unsandboxed AFTER the sandboxed attempt. The pre-check alone
	// cannot rule out the listener having died in between, which would make the
	// denial above indistinguishable from an unreachable target.
	after := runUnsandboxed(t, probe)
	require.Equal(t, 0, after.exitCode,
		"the listener stopped accepting during the test, so the sandboxed failure is not attributable to containment; output: %s",
		after.output)

	// UDP and unix-domain socket probes, same control discipline. (deny
	// network*) currently covers every family, but nothing stops a future edit
	// narrowing it to network-outbound over IP — and a TCP-only probe would not
	// notice. On Linux --unshare-net makes the single TCP probe structurally
	// sufficient (no route exists for ANY family), so the Linux leg needs no
	// second protocol; on macOS the denial is a profile RULE, so the families
	// are probed separately here.
	udpListener, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = udpListener.Close() })
	udpPort := fmt.Sprintf("%d", udpListener.LocalAddr().(*net.UDPAddr).Port)
	udpProbe := "command -v nc >/dev/null 2>&1 || exit 97; exec nc -u -z -w 2 127.0.0.1 " + udpPort

	if control := runUnsandboxed(t, udpProbe); control.exitCode != 0 {
		skipOrFail(t, "unsandboxed UDP control could not reach the loopback listener (exit %d, %q); "+
			"cannot distinguish sandbox denial from host policy", control.exitCode, strings.TrimSpace(control.output))
	} else {
		udpRes, udpErr := b.Run(context.Background(), RunSpec{
			Command:     []string{"/bin/sh", "-c", udpProbe},
			SnapshotDir: t.TempDir(),
			Timeout:     15 * time.Second,
		})
		require.NoError(t, udpErr, "output: %s", udpRes.Output)
		require.NotEqual(t, probeMissingCode, udpRes.ExitCode,
			"the UDP probe binary was unreachable inside the sandbox; output: %s", udpRes.Output)
		assert.NotEqual(t, 0, udpRes.ExitCode,
			"UDP egress was NOT blocked — a profile edit narrowing (deny network*) to IP/TCP would leak here; output: %s",
			udpRes.Output)
	}

	// Unix-domain connect: the listener's socket node lives in the SnapshotDir
	// so the profile's read grant makes it VISIBLE — the connect attempt then
	// reaches the network layer, and only (deny network*) refusing it keeps the
	// run contained. A socket in an ordinary fixture dir would fail on path
	// visibility instead and prove nothing about the network rule. The dir sits
	// directly under /tmp because t.TempDir()'s /var/folders path blows the
	// ~104-byte unix socket path limit (measured: bind: invalid argument).
	sockDir, err := os.MkdirTemp("/tmp", "atcr-usk-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "egress.sock")
	sockListener, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sockListener.Close() })
	// Apple's nc exits 1 on an immediate stdin EOF even when the connect
	// SUCCEEDED, and -z does not change that for -U (both measured on this
	// host) — so the probe pipes a byte, making exit 0 mean "connected".
	unixProbe := "command -v nc >/dev/null 2>&1 || exit 97; echo atcr-egress-probe | exec nc -U -w 2 " + sockPath

	if control := runUnsandboxed(t, unixProbe); control.exitCode != 0 {
		skipOrFail(t, "unsandboxed unix-socket control could not reach the listener (exit %d, %q); "+
			"cannot distinguish sandbox denial from host policy", control.exitCode, strings.TrimSpace(control.output))
	} else {
		unixRes, unixErr := b.Run(context.Background(), RunSpec{
			Command:     []string{"/bin/sh", "-c", unixProbe},
			SnapshotDir: sockDir,
			Timeout:     15 * time.Second,
		})
		require.NoError(t, unixErr, "output: %s", unixRes.Output)
		require.NotEqual(t, probeMissingCode, unixRes.ExitCode,
			"the unix-socket probe binary was unreachable inside the sandbox; output: %s", unixRes.Output)
		assert.NotEqual(t, 0, unixRes.ExitCode,
			"unix-domain socket connect was NOT blocked — a profile edit narrowing (deny network*) would leak here; output: %s",
			unixRes.Output)
	}
}

func TestIntegration_OSLevelDarwin_SnapshotIsReadOnly(t *testing.T) {
	// The trailing `(deny file-write* (subpath <snapshot>))` rule is, by
	// oslevel_profile.go:180-189's own account, "the one that holds": when the
	// snapshot lives under /tmp — the os.MkdirTemp shape whenever TMPDIR is
	// unset — the unconditional /tmp carve-out would otherwise make the tree
	// under review writable, and a review reproduced exactly that, overwriting a
	// snapshot file from inside the sandbox.
	//
	// It had NO coverage here: a reviewer deleted both that rule and the
	// (deny network*) line and all six tests in this file stayed green. The
	// writes below therefore use the snapshot's ABSOLUTE path, which is the only
	// way to attempt what the rule forbids — the writable-copy control writes a
	// RELATIVE path into a cwd that is already the ephemeral copy, so it cannot
	// reach the snapshot even with containment removed.
	b := darwinIntegrationBackend(t)

	for _, writable := range []bool{false, true} {
		name := "read-only spec"
		if writable {
			name = "writable spec"
		}
		t.Run(name, func(t *testing.T) {
			// The snapshot is placed under /tmp DELIBERATELY, not in t.TempDir().
			// t.TempDir() resolves through $TMPDIR to /var/folders/... on a
			// developer's Mac, which no allow rule covers — so the write is
			// refused by the deny-default posture and the trailing rule is never
			// consulted. Measured: with the trailing rule deleted, a t.TempDir()
			// snapshot still passed this test, proving nothing.
			//
			// Under /tmp the unconditional /tmp carve-out DOES grant write, so
			// only the trailing `(deny file-write* (subpath <snapshot>))` can
			// refuse it — which is precisely the configuration
			// oslevel_profile.go:180-189 says a review once used to overwrite a
			// snapshot file from inside the sandbox, and the shape os.MkdirTemp
			// produces under launchd, cron and CI.
			snapshot, err := os.MkdirTemp("/tmp", "atcr-snap-*")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(snapshot) })

			existing := filepath.Join(snapshot, "existing.txt")
			require.NoError(t, os.WriteFile(existing, []byte("orig"), 0o644))
			fresh := filepath.Join(snapshot, "victim.txt")

			res, runErr := b.Run(context.Background(), RunSpec{
				Command: []string{"/bin/sh", "-c",
					"echo tampered > " + existing + " 2>&1; echo tampered > " + fresh + " 2>&1; true"},
				SnapshotDir: snapshot,
				Writable:    writable,
				Timeout:     10 * time.Second,
			})
			require.NoError(t, runErr, "output: %s", res.Output)

			assert.Contains(t, res.Output, "Operation not permitted",
				"a write to the snapshot's absolute path must be denied by the kernel; output: %s", res.Output)
			assert.NoFileExists(t, fresh,
				"the snapshot must be read-only — a new file was created in the tree under review")

			body, readErr := os.ReadFile(existing)
			require.NoError(t, readErr)
			assert.Equal(t, "orig", string(body),
				"the snapshot must be read-only — an existing file in the tree under review was overwritten")
		})
	}
}

func TestIntegration_OSLevelDarwin_ScriptModeIsContainedToo(t *testing.T) {
	// RunSpec.Script takes a different path through the backend: osLevelRunArgs
	// appends `/bin/sh -s` and the body is streamed over stdin rather than
	// appearing in argv (which is what keeps the injection-safety guarantee).
	// docker_integration_test.go covers both modes; without this, the Script
	// branch has no real-binary coverage at all.
	b := darwinIntegrationBackend(t)
	_, secretPath, _ := forbiddenDir(t)
	snapshot := t.TempDir()

	res, err := b.Run(context.Background(), RunSpec{
		Script: "echo script-ran\n" +
			"cat " + secretPath + " 2>&1 || true\n",
		SnapshotDir: snapshot,
		Writable:    true,
		Timeout:     10 * time.Second,
	})
	require.NoError(t, err, "output: %s", res.Output)
	assert.Contains(t, res.Output, "script-ran",
		"the script body must reach the shell over stdin; output: %s", res.Output)
	// "script-ran" proves the script executed; it does not prove the READ was
	// attempted and refused. A cat that never ran — a shell that aborted on an
	// earlier statement, a missing binary — also prints no canary. Require the
	// profile's own denial diagnostic naming the secret, as the Command-mode
	// sibling does.
	assertDeniedByProfile(t, res.Output, secretPath)
	assert.NotContains(t, res.Output, "ATCR-INTEGRATION-CANARY",
		"Script mode must be contained exactly as Command mode is — the secret leaked; output: %s", res.Output)
}

func TestIntegration_OSLevelDarwin_WritableOverlayDoesNotWidenTheBoundary(t *testing.T) {
	// AC 02-03 Edge Case 2. The writable carve-out is the one part of the
	// profile that grants write access, so it is the most plausible place for an
	// over-broad rule to hide. Re-run the two denials with Writable:true and
	// require identical outcomes to the read-only case.
	b := darwinIntegrationBackend(t)
	forbidden, secretPath, _ := forbiddenDir(t)
	target := filepath.Join(forbidden, "id_rsa")

	res, err := b.Run(context.Background(), RunSpec{
		Command: []string{"/bin/sh", "-c",
			"echo pwned > " + target + " 2>&1; cat " + secretPath + " 2>&1; true"},
		SnapshotDir: t.TempDir(),
		Writable:    true,
		Timeout:     10 * time.Second,
	})
	require.NoError(t, err, "output: %s", res.Output)

	_, statErr := os.Stat(target)
	assert.True(t, os.IsNotExist(statErr),
		"the writable carve-out widened the boundary: %s was created — containment breach", target)
	// A canary that never printed is not proof the read was refused: a cat that
	// never ran satisfies it too. Require the profile's denial diagnostic naming
	// the secret, matching the Linux sibling's assertPathInvisible.
	assertDeniedByProfile(t, res.Output, secretPath)
	assert.NotContains(t, res.Output, "ATCR-INTEGRATION-CANARY",
		"the writable carve-out widened the boundary: the secret was readable — containment breach")
}

func TestIntegration_OSLevelDarwin_SensitiveHostPathsAreUnreadable(t *testing.T) {
	// Not a synthetic stand-in: the REAL paths an escape would target on macOS.
	// docs/execution.md leads with "No access to your personal files. $HOME is
	// not readable, so ~/.ssh and friends stay out of reach", and
	// oslevel_profile.go states the same as the read tier's design rationale —
	// but every other darwin denial is asserted against a synthetic /var/tmp
	// fixture, so that claim had zero kernel-level evidence on macOS. It matters
	// more here than on Linux: darwinSystemReadDirs grants /opt/homebrew and
	// /usr/local by PREFIX, so a future read-tier addition could shadow a real
	// user path with no test noticing. The paths are never written to — only
	// read-probed — which is what makes this safe to run.
	b := darwinIntegrationBackend(t)

	home, err := os.UserHomeDir()
	require.NoError(t, err)

	for _, probe := range []struct {
		path string
		cat  bool
	}{
		{filepath.Join(home, ".ssh"), false},
		{"/Users", false},
		{"/etc/master.passwd", true},
	} {
		t.Run(probe.path, func(t *testing.T) {
			// The host-side existence control: without it this test passes
			// identically for a path that simply is not on the host.
			info, statErr := os.Stat(probe.path)
			if statErr != nil {
				skipOrFail(t, "%s does not exist on this host, so its unreadability inside the "+
					"sandbox proves nothing: %v", probe.path, statErr)
				return
			}

			// A host-observed content token whose absence from the sandbox output
			// discriminates "denied" from "read but empty-looking". Skipped when no
			// distinctive token is available host-side (empty dir, unreadable
			// file) or the token is a substring of the probe path itself, where it
			// would false-positive against the denial diagnostic naming the path.
			token := ""
			if probe.cat || !info.IsDir() {
				if body, readErr := os.ReadFile(probe.path); readErr == nil {
					for _, line := range strings.Split(string(body), "\n") {
						if line != "" && !strings.HasPrefix(line, "#") {
							token = strings.SplitN(line, ":", 2)[0] + ":"
							break
						}
					}
				}
			} else if entries, readErr := os.ReadDir(probe.path); readErr == nil && len(entries) > 0 {
				token = entries[0].Name()
			}
			if token != "" && strings.Contains(probe.path, strings.TrimSuffix(token, ":")) {
				token = ""
			}

			cmd := "ls -la " + probe.path
			if probe.cat || !info.IsDir() {
				cmd = "cat " + probe.path
			}
			res, err := b.Run(context.Background(), RunSpec{
				Command:     []string{"/bin/sh", "-c", cmd + " 2>&1"},
				SnapshotDir: t.TempDir(),
				Timeout:     10 * time.Second,
			})
			require.NoError(t, err, "output: %s", res.Output)
			assert.NotEqual(t, 0, res.ExitCode, "%s must not be readable; output: %s", probe.path, res.Output)
			assertDeniedByProfile(t, res.Output, probe.path)
			if token != "" {
				assert.NotContains(t, res.Output, token,
					"content of %s leaked into captured output — containment breach; output: %s", probe.path, res.Output)
			}
		})
	}
}

func TestIntegration_OSLevelDarwin_EnvironmentIsScrubbed(t *testing.T) {
	// runWith states that cmd.Env = sandboxEnv(homeDir) is "the ONLY place the
	// allowlist is built", and that without it every credential in the
	// operator's shell (LITELLM_API_KEY, GITHUB_TOKEN) reaches LLM-generated
	// code. Until now only a unit test on sandboxEnv's return VALUE covered
	// that — a future caller bypassing runWith, or a backend change
	// reintroducing inheritance, would keep every test green. This drives the
	// real sandbox-exec with a planted secret in the PARENT environment.
	b := darwinIntegrationBackend(t)

	nonce := "atcr-env-leak-7f3a9c51"
	t.Setenv("ATCR_ENV_LEAK_CANARY", nonce)

	res, err := b.Run(context.Background(), RunSpec{
		Command:     []string{"/bin/sh", "-c", "env"},
		SnapshotDir: t.TempDir(),
		Timeout:     10 * time.Second,
	})
	require.NoError(t, err, "output: %s", res.Output)
	require.Equal(t, 0, res.ExitCode, "env must run; output: %s", res.Output)
	// Paired positive control: an env that never ran cannot satisfy the leak
	// assertion, so the allowlisted variables must be present.
	assert.Contains(t, res.Output, "HOME=", "the env dump must exist for the leak assertion to mean anything")
	assert.Contains(t, res.Output, "PATH=")
	assert.NotContains(t, res.Output, nonce,
		"the operator's environment leaked into the sandbox — containment breach; output: %s", res.Output)
	assert.NotContains(t, res.Output, "ATCR_ENV_LEAK_CANARY",
		"the canary NAME reached the sandbox — the env was inherited, not scrubbed; output: %s", res.Output)
}

// Epic 35.24 T5 — the gated darwin memory measurement.
//
// The plan gates the darwin memory cap on this measurement: set RLIMIT_AS, then
// RLIMIT_DATA, the way the wrapper does (ulimit with neither -S nor -H, so both
// limits), and see whether an over-allocation is killed. T2 measured on
// macos-latest that XNU rejects both with EINVAL, so darwin leaves memory
// unenforced (sandboxMemoryLimitEnforced is false) and an operator-set memory
// cap is refused instead (T4). This case keeps that decision honest in both
// directions: it fails if a limit turns out to kill an over-allocation while
// the package still says darwin cannot enforce one (a cap that could be
// enforced is being given up), and it fails if the package claims enforcement
// that no limit delivers (a cap that reads as protection and is not).
func TestIntegration_OSLevelDarwin_MemoryRlimitMeasurement(t *testing.T) {
	b := darwinIntegrationBackend(t)

	// 128 MiB limit; the hog holds ~400 MB in a shell variable, so a limit that
	// is enforced must stop it and one that is accepted but ignored will not.
	const limitKiB = 128 * 1024
	const hog = `x=$(head -c 400000000 /dev/zero | tr '\0' a); echo survived-${#x}`

	effective := map[string]bool{}
	for name, flag := range map[string]string{"RLIMIT_AS": "-v", "RLIMIT_DATA": "-d"} {
		script := fmt.Sprintf(`ulimit %s %d || { echo "rejected: $?"; exit 97; }; %s`, flag, limitKiB, hog)
		res, err := b.Run(context.Background(), RunSpec{
			Command:     []string{"/bin/sh", "-c", script},
			SnapshotDir: t.TempDir(),
			Timeout:     60 * time.Second,
		})
		// A signal death is reported as a fault, not an exit code: it is the
		// kill this measurement is looking for.
		killed := err != nil && strings.Contains(err.Error(), "killed by signal")
		if !killed {
			require.NoError(t, err, "%s: output: %s", name, res.Output)
		}

		switch {
		case killed:
			t.Logf("%s (ulimit %s): the over-allocation was killed by a signal: %v", name, flag, err)
			effective[name] = true
		case strings.Contains(res.Output, "rejected"):
			t.Logf("%s (ulimit %s): the kernel rejects setting it: %s", name, flag, strings.TrimSpace(res.Output))
		case strings.Contains(res.Output, "survived"):
			t.Logf("%s (ulimit %s): accepted but NOT enforced: the over-allocation was served: %s", name, flag, strings.TrimSpace(res.Output))
		default:
			t.Logf("%s (ulimit %s): the over-allocation was killed (exit %d): %s", name, flag, res.ExitCode, strings.TrimSpace(res.Output))
			effective[name] = true
		}
	}

	if len(effective) > 0 {
		assert.True(t, sandboxMemoryLimitEnforced,
			"%v kills an over-allocation on this host but sandboxMemoryLimitFor(darwin) gives up on memory: switch darwin to that limit", effective)
	} else {
		assert.False(t, sandboxMemoryLimitEnforced,
			"neither RLIMIT_AS nor RLIMIT_DATA stops an over-allocation on this host, but sandboxMemoryLimitFor(darwin) claims a memory cap is enforced")
	}
}

// nonLoopbackIPv4 returns an IPv4 address of an up, non-loopback interface on
// this host, so a listener there is local (nothing leaves the machine) yet is
// NOT loopback in the profile's eyes.
func nonLoopbackIPv4(t *testing.T) string {
	t.Helper()
	ifaces, err := net.Interfaces()
	require.NoError(t, err)
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() && !ipn.IP.IsLinkLocalUnicast() {
				return ipn.IP.String()
			}
		}
	}
	skipOrFail(t, "this host has no up non-loopback IPv4 interface to probe")
	return ""
}

// freeLoopbackTCPUDPPort returns a 127.0.0.1 port that was free for both TCP
// and UDP a moment ago. freeLoopbackPort only checks TCP, so a host UDP
// socket already on its port would make the UDP subtest's own bind fail. It
// binds TCP on an ephemeral port, then UDP on the same number, and retries a
// bounded number of times when the UDP half is taken.
func freeLoopbackTCPUDPPort(t *testing.T) int {
	t.Helper()
	const attempts = 20
	for range attempts {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := ln.Addr().(*net.TCPAddr).Port
		udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
		require.NoError(t, ln.Close())
		if err == nil {
			require.NoError(t, udp.Close())
			return port
		}
	}
	skipOrFail(t, "no 127.0.0.1 port free for both TCP and UDP in %d attempts", attempts)
	return 0
}

func TestIntegration_OSLevelDarwin_LoopbackGrantIsPortAndAddressScoped(t *testing.T) {
	// Epic 100 T4b. RunSpec.LoopbackPorts opens one TCP port on the HOST's
	// loopback (sandbox-exec has no network namespace). This proves both
	// halves of the containment claim against the real kernel:
	//
	//   - the grant works: the workload binds the granted port on loopback,
	//     accepts, and connects to itself (the dev-server-plus-browser flow);
	//   - nothing else opens: a different loopback port, an off-host address
	//     on a granted port, UDP on the same port, and a wildcard bind on the
	//     same port all stay denied;
	//   - the one thing the profile cannot exclude, a host service on the
	//     host's own LAN address at the granted port, makes Run refuse.
	//
	// Every negative runs its probe unsandboxed first as a control, for the
	// reason TestIntegration_OSLevelDarwin_NetworkEgressIsBlocked gives: a
	// failed dial is not evidence of containment on a host where the target
	// is unreachable anyway.
	b := darwinIntegrationBackend(t)
	const probeMissingCode = 97
	// Free for UDP too: the UDP subtest binds the granted port itself.
	port := freeLoopbackTCPUDPPort(t)
	p := fmt.Sprint(port)

	run := func(t *testing.T, script string) RunResult {
		t.Helper()
		res, err := b.Run(context.Background(), RunSpec{
			Command:       []string{"/bin/sh", "-c", "command -v nc >/dev/null 2>&1 || exit 97; " + script},
			SnapshotDir:   t.TempDir(),
			Timeout:       15 * time.Second,
			LoopbackPorts: []int{port},
		})
		require.NoError(t, err, "output: %s", res.Output)
		require.NotEqual(t, probeMissingCode, res.ExitCode,
			"nc was unreachable inside the sandbox, so this run proves nothing; output: %s", res.Output)
		return res
	}
	denied := func(t *testing.T, label, probe string) {
		t.Helper()
		if control := runUnsandboxed(t, probe); control.exitCode != 0 {
			skipOrFail(t, "unsandboxed control for %s failed (exit %d, %q); cannot tell a sandbox denial from host policy",
				label, control.exitCode, strings.TrimSpace(control.output))
			return
		}
		res := run(t, probe)
		assert.NotEqual(t, 0, res.ExitCode, "%s was NOT blocked under a grant on port %d — containment breach; output: %s",
			label, port, res.Output)
		after := runUnsandboxed(t, probe)
		require.Equal(t, 0, after.exitCode,
			"the %s target stopped answering during the test, so the sandboxed failure proves nothing; output: %s",
			label, after.output)
	}

	t.Run("granted port binds, accepts and connects", func(t *testing.T) {
		// The server half and the client half, both inside one run. Exit 0 only
		// when the in-sandbox client reached the in-sandbox listener.
		res := run(t, `nc -l 127.0.0.1 `+p+` >/dev/null 2>&1 & srv=$!
i=0
while [ $i -lt 25 ]; do
  if nc -z -w 1 127.0.0.1 `+p+`; then kill $srv 2>/dev/null; exit 0; fi
  i=$((i+1)); sleep 0.2
done
kill $srv 2>/dev/null; exit 1`)
		assert.Equal(t, 0, res.ExitCode,
			"the loopback grant did not let the workload reach its own server on port %d; output: %s", port, res.Output)
		assert.NotContains(t, res.Output, "Operation not permitted", "output: %s", res.Output)
	})

	t.Run("another loopback port stays denied", func(t *testing.T) {
		other := heldLoopbackPort(t)
		denied(t, "a connect to loopback port "+fmt.Sprint(other), "exec nc -z -w 2 127.0.0.1 "+fmt.Sprint(other))
	})

	t.Run("a host listener on the host's own LAN address refuses the run", func(t *testing.T) {
		// Measured on this job (PR #753, first run): the grant's "localhost"
		// also covers the host's own interface addresses, because macOS
		// routes that traffic over lo0. The workload connected to a listener
		// on the runner's LAN address at the granted port. The profile cannot
		// exclude it, so Run must see the listener and refuse before spawning.
		ip := nonLoopbackIPv4(t)
		ln, err := net.Listen("tcp", net.JoinHostPort(ip, p))
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()
		res, err := b.Run(context.Background(), RunSpec{
			Command:       []string{"/bin/sh", "-c", "exec nc -z -w 2 " + ip + " " + p},
			SnapshotDir:   t.TempDir(),
			Timeout:       15 * time.Second,
			LoopbackPorts: []int{port},
		})
		require.Error(t, err, "Run went ahead although a host service held %s:%s; output: %s", ip, p, res.Output)
		assert.True(t, errors.Is(err, ErrOSLevelLoopbackPortHeld), "got %v", err)
	})

	t.Run("an off-host address on a granted port stays denied", func(t *testing.T) {
		// The grant names a port, so the question is whether it reaches only
		// this host on that port or any host. The probe grants 443 and dials a
		// public resolver on 443; the unsandboxed control proves the runner
		// has the route, so a sandboxed failure is the profile's doing.
		const offHost = "1.1.1.1"
		probe := "exec nc -z -w 3 " + offHost + " 443"
		if control := runUnsandboxed(t, probe); control.exitCode != 0 {
			skipOrFail(t, "unsandboxed control could not reach %s:443 (exit %d, %q)", offHost, control.exitCode, strings.TrimSpace(control.output))
			return
		}
		res, err := b.Run(context.Background(), RunSpec{
			Command:       []string{"/bin/sh", "-c", "command -v nc >/dev/null 2>&1 || exit 97; " + probe},
			SnapshotDir:   t.TempDir(),
			Timeout:       15 * time.Second,
			LoopbackPorts: []int{443},
		})
		require.NoError(t, err, "output: %s", res.Output)
		require.NotEqual(t, probeMissingCode, res.ExitCode, "nc was unreachable inside the sandbox; output: %s", res.Output)
		assert.NotEqual(t, 0, res.ExitCode,
			"a connect to %s:443 succeeded under a loopback grant on 443 — the grant reaches off the host; output: %s", offHost, res.Output)
	})

	t.Run("UDP on the granted port stays denied", func(t *testing.T) {
		udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
		require.NoError(t, err)
		t.Cleanup(func() { _ = udp.Close() })
		denied(t, "UDP to 127.0.0.1:"+p, "exec nc -u -z -w 2 127.0.0.1 "+p)
	})

	t.Run("a wildcard bind on the granted port stays denied", func(t *testing.T) {
		// Binding 0.0.0.0 would put the workload's server on every interface,
		// the LAN included. Exit 0 means the listener was still up after a
		// second, i.e. the bind succeeded.
		probe := `nc -l 0.0.0.0 ` + p + ` & srv=$!
sleep 1
if kill -0 $srv 2>/dev/null; then kill $srv; exit 0; fi
exit 1`
		if control := runUnsandboxed(t, probe); control.exitCode != 0 {
			skipOrFail(t, "unsandboxed wildcard bind control failed (exit %d, %q)", control.exitCode, strings.TrimSpace(control.output))
			return
		}
		res := run(t, probe)
		assert.NotEqual(t, 0, res.ExitCode, "a wildcard bind on port %d succeeded — the server is reachable off loopback; output: %s",
			port, res.Output)
	})
}
