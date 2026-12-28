//go:build !windows

package calllog

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOpenAppend_RefusesALink covers a link swapped in after openLog's Lstat,
// which only the open itself can refuse. A dangling link counts too: following
// it would create the file it names.
func TestOpenAppend_RefusesALink(t *testing.T) {
	for _, exists := range []bool{true, false} {
		target, link := filepath.Join(t.TempDir(), "victim"), filepath.Join(t.TempDir(), FileName)
		if exists {
			require.NoError(t, os.WriteFile(target, []byte("keep\n"), 0o600))
		}
		require.NoError(t, os.Symlink(target, link))

		f, err := openAppend(link)
		if err == nil {
			_ = f.Close()
		}
		assert.ErrorIs(t, err, syscall.ELOOP, "target exists: %v", exists)
		if !exists {
			assert.NoFileExists(t, target)
		}
	}
}
