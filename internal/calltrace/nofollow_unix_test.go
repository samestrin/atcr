//go:build !windows

package calltrace

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/calllog"
)

// planted returns what can stand where the log should be, each as a function
// that makes it at path. The links lead to a log whose one agent is "victim".
func planted(t *testing.T, dir string) map[string]func(path string) error {
	t.Helper()
	victim := line(t, calllog.Record{Seq: 1, Agent: "victim"})
	outside := filepath.Join(writeLog(t, victim), FileName)
	inside := filepath.Join(dir, "other.jsonl")
	require.NoError(t, os.WriteFile(inside, []byte(victim+"\n"), 0o600))
	return map[string]func(string) error{
		"link inside the folder":  func(path string) error { return os.Symlink(filepath.Base(inside), path) },
		"link outside the folder": func(path string) error { return os.Symlink(outside, path) },
		"dangling link":           func(path string) error { return os.Symlink(outside+".gone", path) },
		"fifo":                    func(path string) error { return syscall.Mkfifo(path, 0o600) },
	}
}

// within fails the test when f, which a FIFO could block, does not return.
func within(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("reading the log blocked")
	}
}

func TestRead_RefusesALinkOrFIFO(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	for name, plant := range planted(t, dir) {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, plant(path))
			defer func() { require.NoError(t, os.Remove(path)) }()
			within(t, func() {
				_, err := Read(dir, "rev")
				assert.ErrorContains(t, err, "not a regular file")
			})
		})
	}
}

// TestRead_RefusesASwap replaces the log while it is read, over and over: no
// moment between a check and the open lets a link be followed or a FIFO block.
func TestRead_RefusesASwap(t *testing.T) {
	const swaps = 2000
	log := []byte(line(t, calllog.Record{Seq: 1, Agent: "a"}) + "\n")
	for name := range planted(t, t.TempDir()) {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path, next := filepath.Join(dir, FileName), filepath.Join(dir, "next")
			plant := planted(t, dir)[name]
			writeFile := func(path string) error { return os.WriteFile(path, log, 0o600) }
			require.NoError(t, writeFile(path))

			swapped := make(chan error, 1)
			go func() {
				var err error
				for i := 0; i < 2*swaps && err == nil; i++ {
					put := plant
					if i%2 == 1 {
						put = writeFile
					}
					if err = put(next); err == nil {
						err = os.Rename(next, path)
					}
				}
				swapped <- err
			}()
			followed := 0
			within(t, func() {
				for {
					tr, err := Read(dir, "rev")
					if err != nil && !strings.Contains(err.Error(), "not a regular file") {
						t.Error(err)
					}
					if len(tr.Agents) > 0 && tr.Agents[0].Agent != "a" {
						followed++
					}
					select {
					case err := <-swapped:
						assert.NoError(t, err)
						return
					default:
					}
				}
			})
			assert.Zero(t, followed, "reads that followed the link")
		})
	}
}
