// Tests for run.sh, the on-demand grounding-spike runner.
//
// The script drives docker, nvidia-smi and pgrep. None of those can be used
// for real in CI (no GPU, and the test must never start a real container), so
// each test puts stubs for all three first on PATH. The docker stub keeps the
// names of the containers it "created" in a state file, which stands in for
// `docker ps -a`: a test that ends with that file non-empty has left a
// container behind.
package groundingspike

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

const dockerStub = `#!/usr/bin/env bash
# Records every call, and tracks created containers in $STUB_STATE.
printf '%s\n' "$*" >>"$STUB_LOG"
cmd=$1; shift
case "$cmd" in
  build) exit "${STUB_BUILD_EXIT:-0}" ;;
  rm)
    for a in "$@"; do
      case "$a" in -*) ;; *) grep -vxF -- "$a" "$STUB_STATE" >"$STUB_STATE.new" || true; mv "$STUB_STATE.new" "$STUB_STATE" ;; esac
    done
    exit 0 ;;
  ps) cat "$STUB_STATE"; exit 0 ;;
  run)
    name="" rm=0 prev=""
    for a in "$@"; do
      [ "$prev" = "--name" ] && name=$a
      [ "$a" = "--rm" ] && rm=1
      case "$a" in --name=*) name=${a#--name=} ;; esac
      prev=$a
    done
    [ -n "$name" ] && echo "$name" >>"$STUB_STATE"
    rc=0
    case "$*" in
      *get_device_capability*) printf '%s\n' "${STUB_SMOKE_OUT-(6, 1) 2.0}"; rc=${STUB_SMOKE_EXIT:-0} ;;
      *)
        if [ -n "${STUB_RUN_HANG:-}" ]; then
          touch "$STUB_RUN_HANG"
          sleep 60   # killed by the runner's trap; --rm never runs, like a killed client
          exit 137
        fi
        rc=${STUB_RUN_EXIT:-0} ;;
    esac
    # A client that exits normally removes its --rm container.
    if [ "$rm" = 1 ] && [ -n "$name" ]; then
      grep -vxF -- "$name" "$STUB_STATE" >"$STUB_STATE.new" || true; mv "$STUB_STATE.new" "$STUB_STATE"
    fi
    exit "$rc" ;;
esac
exit 0
`

const nvidiaSmiStub = `#!/usr/bin/env bash
printf 'nvidia-smi %s\n' "$*" >>"$STUB_LOG"
[ -n "${STUB_NVSMI_FAIL:-}" ] && { echo "NVIDIA-SMI has failed" >&2; exit 9; }
# STUB_GPU_FREE_MIB_LATER: what every call after the first reports.
if [ -n "${STUB_GPU_FREE_MIB_LATER:-}" ] && [ "$(grep -c '^nvidia-smi ' "$STUB_LOG")" -gt 1 ]; then
  echo "$STUB_GPU_FREE_MIB_LATER"; exit 0
fi
echo "${STUB_GPU_FREE_MIB-9000}"
`

const pgrepStub = `#!/usr/bin/env bash
printf 'pgrep %s\n' "$*" >>"$STUB_LOG"
n=${STUB_RUNNERS:-0}
# STUB_RUNNERS_LATER: what every call after the first reports.
if [ -n "${STUB_RUNNERS_LATER:-}" ] && [ "$(grep -c '^pgrep ' "$STUB_LOG")" -gt 1 ]; then
  n=$STUB_RUNNERS_LATER
fi
echo "$n"
[ "$n" -gt 0 ]
`

type env struct {
	dir, log, state, results string
	extra                    []string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"docker": dockerStub, "nvidia-smi": nvidiaSmiStub, "pgrep": pgrepStub} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e := &env{
		dir:     dir,
		log:     filepath.Join(dir, "calls.log"),
		state:   filepath.Join(dir, "containers"),
		results: filepath.Join(dir, "results"),
	}
	for _, f := range []string{e.log, e.state} {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e.extra = []string{
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"STUB_LOG=" + e.log,
		"STUB_STATE=" + e.state,
		"GROUNDING_RESULTS_DIR=" + e.results,
	}
	return e
}

func (e *env) set(kv ...string) { e.extra = append(e.extra, kv...) }

func (e *env) cmd(args ...string) *exec.Cmd {
	c := exec.Command("bash", append([]string{"run.sh"}, args...)...)
	c.Env = append(os.Environ(), e.extra...)
	return c
}

func (e *env) run(t *testing.T, args ...string) (string, int) {
	t.Helper()
	out, err := e.cmd(args...).CombinedOutput()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run.sh %v: %v", args, err)
		}
		code = ee.ExitCode()
	}
	return string(out), code
}

func (e *env) calls(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(e.log)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// dockerCalls returns only the docker invocations, one per line.
func (e *env) dockerCalls(t *testing.T) []string {
	var out []string
	for _, l := range strings.Split(e.calls(t), "\n") {
		if l != "" && !strings.HasPrefix(l, "nvidia-smi ") && !strings.HasPrefix(l, "pgrep ") {
			out = append(out, l)
		}
	}
	return out
}

// assertNoContainer is the `docker ps -a` check from the task's "Done when".
func (e *env) assertNoContainer(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile(e.state)
	if err != nil {
		t.Fatal(err)
	}
	if s := strings.TrimSpace(string(b)); s != "" {
		t.Fatalf("containers left behind: %q", s)
	}
}

// assertNothingStarted: no image build, no container run.
func (e *env) assertNothingStarted(t *testing.T) {
	t.Helper()
	for _, c := range e.dockerCalls(t) {
		if strings.HasPrefix(c, "build") || strings.HasPrefix(c, "run") {
			t.Fatalf("started something before refusing: %q", c)
		}
	}
	e.assertNoContainer(t)
}

func runCalls(t *testing.T, e *env) []string {
	var out []string
	for _, c := range e.dockerCalls(t) {
		if strings.HasPrefix(c, "run ") {
			out = append(out, c)
		}
	}
	return out
}

func TestDryRunPrintsStepsForEachHost(t *testing.T) {
	e := newEnv(t)
	out, code := e.run(t, "--dry-run")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{
		"host: orchestrator", "host: gauntlet",
		"nvidia-smi", "4096", "get_device_capability", "(6, 1) 2.0",
		"--gpus", "GROUNDING_GPU_MEMORY_FRACTION=0.25", "GROUNDING_DTYPE=float32",
		"Runner.Worker", "nice -n 19", "--cpus=8", "--memory=16g",
		"Dockerfile.gpu", "Dockerfile.cpu", "score.py", "docker rm -f",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dry-run output lacks %q:\n%s", want, out)
		}
	}
	if c := e.calls(t); c != "" {
		t.Fatalf("dry-run ran commands: %q", c)
	}
}

func TestDryRunSingleHost(t *testing.T) {
	for host, absent := range map[string]string{"orchestrator": "--cpus=8", "gauntlet": "--gpus"} {
		e := newEnv(t)
		out, code := e.run(t, "--host", host, "--dry-run")
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", host, code, out)
		}
		if !strings.Contains(out, "host: "+host) || strings.Contains(out, absent) {
			t.Errorf("%s dry-run wrong:\n%s", host, out)
		}
		if c := e.calls(t); c != "" {
			t.Fatalf("dry-run ran commands: %q", c)
		}
	}
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{{}, {"--host", "elsewhere"}, {"--host"}, {"--bogus"}} {
		e := newEnv(t)
		out, code := e.run(t, args...)
		if code != 2 {
			t.Errorf("%v: exit %d, want 2: %s", args, code, out)
		}
		e.assertNothingStarted(t)
	}
}

func TestOrchestratorRefusesLowGPUMemory(t *testing.T) {
	e := newEnv(t)
	e.set("STUB_GPU_FREE_MIB=4095")
	out, code := e.run(t, "--host", "orchestrator")
	if code == 0 {
		t.Fatalf("started with 4095 MiB free: %s", out)
	}
	if !strings.Contains(out, "4095") {
		t.Errorf("message does not report free memory: %s", out)
	}
	e.assertNothingStarted(t)
}

func TestOrchestratorRefusesUnreadableGPUMemory(t *testing.T) {
	for _, kv := range []string{"STUB_NVSMI_FAIL=1", "STUB_GPU_FREE_MIB=[N/A]", "STUB_GPU_FREE_MIB="} {
		e := newEnv(t)
		e.set(kv)
		out, code := e.run(t, "--host", "orchestrator")
		if code == 0 {
			t.Fatalf("%s: started anyway: %s", kv, out)
		}
		e.assertNothingStarted(t)
	}
}

func TestGauntletRefusesBusyRunners(t *testing.T) {
	e := newEnv(t)
	e.set("STUB_RUNNERS=5")
	out, code := e.run(t, "--host", "gauntlet")
	if code == 0 {
		t.Fatalf("started with 5 runner jobs: %s", out)
	}
	if !strings.Contains(out, "5") {
		t.Errorf("message does not report runner count: %s", out)
	}
	e.assertNothingStarted(t)
}

func TestGauntletAcceptsFourRunners(t *testing.T) {
	e := newEnv(t)
	e.set("STUB_RUNNERS=4")
	out, code := e.run(t, "--host", "gauntlet")
	if code != 0 {
		t.Fatalf("exit %d with 4 runner jobs: %s", code, out)
	}
	if !strings.Contains(e.calls(t), "pgrep -c -x Runner.Worker") {
		t.Errorf("runner jobs not counted: %s", e.calls(t))
	}
	e.assertNoContainer(t)
}

// The image build can take minutes; a neighbour that grows meanwhile must
// still stop the run before the scorer container starts.
func TestRecheckBeforeScorer(t *testing.T) {
	for host, kv := range map[string]string{
		"orchestrator": "STUB_GPU_FREE_MIB_LATER=1000",
		"gauntlet":     "STUB_RUNNERS_LATER=6",
	} {
		e := newEnv(t)
		e.set(kv)
		out, code := e.run(t, "--host", host)
		if code == 0 {
			t.Fatalf("%s: scorer started after the recheck failed: %s", host, out)
		}
		for _, r := range runCalls(t, e) {
			if strings.Contains(r, "score.py") {
				t.Errorf("%s: scorer ran: %q", host, r)
			}
		}
		e.assertNoContainer(t)
	}
}

func TestOrchestratorHappyPath(t *testing.T) {
	e := newEnv(t)
	out, code := e.run(t, "--host", "orchestrator", "--", "--threshold", "0.5")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	runs := runCalls(t, e)
	if len(runs) != 2 {
		t.Fatalf("want smoke test then scorer, got %q", runs)
	}
	if !strings.Contains(runs[0], "get_device_capability") {
		t.Errorf("first run is not the smoke test: %q", runs[0])
	}
	s := runs[1]
	for _, want := range []string{
		"--gpus", "GROUNDING_GPU_MEMORY_FRACTION=0.25", "GROUNDING_DTYPE=float32",
		"GROUNDING_DEVICE=cuda", "atcr-grounding-spike:gpu",
		"scripts/grounding-spike/score.py --threshold 0.5", e.results + ":",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("scorer run lacks %q: %q", want, s)
		}
	}
	for _, bad := range []string{"--restart", "-p ", "--publish"} {
		if strings.Contains(s, bad) {
			t.Errorf("scorer run has %q: %q", bad, s)
		}
	}
	builds := 0
	for _, c := range e.dockerCalls(t) {
		if strings.HasPrefix(c, "build") {
			builds++
			if !strings.Contains(c, "Dockerfile.gpu") {
				t.Errorf("orchestrator builds the wrong image: %q", c)
			}
		}
	}
	if builds != 1 {
		t.Errorf("want one image build, got %d", builds)
	}
	if fi, err := os.Stat(e.results); err != nil || !fi.IsDir() {
		t.Errorf("results dir not created: %v", err)
	}
	e.assertNoContainer(t)
}

func TestGauntletHappyPath(t *testing.T) {
	e := newEnv(t)
	out, code := e.run(t, "--host", "gauntlet")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	runs := runCalls(t, e)
	if len(runs) != 1 {
		t.Fatalf("want only the scorer run on gauntlet, got %q", runs)
	}
	s := runs[0]
	for _, want := range []string{
		"--cpus=8", "--memory=16g", "nice -n 19 python", "GROUNDING_DEVICE=cpu",
		"GROUNDING_THREADS=8", "atcr-grounding-spike:cpu",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("scorer run lacks %q: %q", want, s)
		}
	}
	if strings.Contains(s, "--gpus") {
		t.Errorf("gauntlet run asks for a GPU: %q", s)
	}
	if strings.Contains(e.calls(t), "nvidia-smi") {
		t.Errorf("gauntlet queried the GPU")
	}
	e.assertNoContainer(t)
}

func TestSmokeTestFailureStopsAndPointsAtGauntlet(t *testing.T) {
	for _, tc := range []struct{ name, out, exit string }{
		{"wrong capability", "(7, 5) 2.0", "0"},
		{"no kernel image", "RuntimeError: CUDA error: no kernel image is available for execution on the device", "1"},
		{"empty", "", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.set("STUB_SMOKE_OUT="+tc.out, "STUB_SMOKE_EXIT="+tc.exit)
			out, code := e.run(t, "--host", "orchestrator")
			if code == 0 {
				t.Fatalf("continued past a failed smoke test: %s", out)
			}
			if !strings.Contains(out, "smoke test failed") || !strings.Contains(out, "--host gauntlet") {
				t.Errorf("failure message does not point at gauntlet: %s", out)
			}
			if runs := runCalls(t, e); len(runs) != 1 {
				t.Errorf("scorer ran after a failed smoke test: %q", runs)
			}
			e.assertNoContainer(t)
		})
	}
}

func TestScorerFailureLeavesNoContainer(t *testing.T) {
	for _, host := range []string{"orchestrator", "gauntlet"} {
		e := newEnv(t)
		e.set("STUB_RUN_EXIT=7")
		out, code := e.run(t, "--host", host)
		if code != 7 {
			t.Errorf("%s: exit %d, want the scorer's 7: %s", host, code, out)
		}
		e.assertNoContainer(t)
	}
}

func TestBuildFailureStartsNothing(t *testing.T) {
	e := newEnv(t)
	e.set("STUB_BUILD_EXIT=1")
	out, code := e.run(t, "--host", "orchestrator")
	if code == 0 {
		t.Fatalf("continued past a failed build: %s", out)
	}
	if runs := runCalls(t, e); len(runs) != 0 {
		t.Errorf("ran a container after a failed build: %q", runs)
	}
	e.assertNoContainer(t)
}

func TestInterruptLeavesNoContainer(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		for _, host := range []string{"orchestrator", "gauntlet"} {
			e := newEnv(t)
			marker := filepath.Join(e.dir, "scorer-started")
			e.set("STUB_RUN_HANG=" + marker)
			c := e.cmd("--host", host)
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(20 * time.Second)
			for {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				if time.Now().After(deadline) {
					_ = c.Process.Kill()
					t.Fatalf("%s: scorer never started", host)
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err := c.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- c.Wait() }()
			select {
			case err := <-done:
				if err == nil {
					t.Errorf("%s %v: exit 0 after interrupt", host, sig)
				}
			case <-time.After(20 * time.Second):
				_ = c.Process.Kill()
				t.Fatalf("%s %v: runner did not exit after the signal", host, sig)
			}
			e.assertNoContainer(t)
		}
	}
}

// The committed runner names no internal host: host roles are the --host
// labels only, never a hostname. Probe targets come from the environment.
func TestCommittedFilesNameNoInternalHost(t *testing.T) {
	host := regexp.MustCompile(`(?i)\b[a-z0-9-]+\.(lan|local|internal|home\.arpa)\b|\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
	for _, f := range []string{"run.sh", "Dockerfile.gpu", "Dockerfile.cpu"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := host.FindString(string(b)); m != "" {
			t.Errorf("%s names a host: %q", f, m)
		}
	}
}

// Both images pin the same detector package and model revision.
func TestDockerfilesPinPackageAndModel(t *testing.T) {
	pins := []string{
		"lettucedetect==0.2.3",
		"KRLabsOrg/lettucedect-v2-mmbert-base",
		"e4b105921ef7e58340279ebd0b4d24af428ca197",
	}
	for _, f := range []string{"Dockerfile.gpu", "Dockerfile.cpu"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pins {
			if !strings.Contains(string(b), p) {
				t.Errorf("%s lacks pin %q", f, p)
			}
		}
		if !regexp.MustCompile(`(?m)^FROM \S+@sha256:[0-9a-f]{64}`).Match(b) {
			t.Errorf("%s base image is not pinned by digest", f)
		}
	}
	gpu, _ := os.ReadFile("Dockerfile.gpu")
	if !strings.Contains(string(gpu), "sm_61") || !strings.Contains(string(gpu), "+cu126") {
		t.Errorf("Dockerfile.gpu does not pin a cu126 build and check for sm_61")
	}
	cpu, _ := os.ReadFile("Dockerfile.cpu")
	if !strings.Contains(string(cpu), "+cpu") {
		t.Errorf("Dockerfile.cpu does not pin the CPU wheel")
	}
}
