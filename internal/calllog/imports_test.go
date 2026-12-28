package calllog

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const hookobsPath = "github.com/samestrin/atcr/internal/hookobs"

// TestPackageHasNoNetworkCode reads the import graph. hookobs, whose Observer
// this package implements, decorates the model client and so reaches net/http
// itself. That one edge is therefore held to types: every other import must have
// no network package anywhere below it, and nothing but a type may be used from
// hookobs.
func TestPackageHasNoNetworkCode(t *testing.T) {
	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	imports := map[string]bool{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), e.Name(), nil, 0)
		require.NoError(t, err)
		for _, spec := range f.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			require.NoError(t, err)
			require.Nil(t, spec.Name, "%s: a renamed import would hide from this check", path)
			imports[path] = true
		}
		types := map[string]bool{"Observer": true, "Invocation": true, "Message": true, "ToolCall": true}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "hookobs" {
				assert.True(t, types[sel.Sel.Name], "hookobs.%s is not a plain type", sel.Sel.Name)
			}
			return true
		})
	}
	require.True(t, imports[hookobsPath], "the check must have read the package")
	delete(imports, hookobsPath)

	args := []string{"list", "-deps"}
	for path := range imports {
		args = append(args, path)
	}
	out, err := exec.Command("go", args...).Output()
	require.NoError(t, err)
	deps := strings.Fields(string(out))
	require.Contains(t, deps, "encoding/json")
	for _, dep := range deps {
		assert.NotEqual(t, "net", dep)
		assert.False(t, dep == "net/http" || strings.HasPrefix(dep, "net/http/"), dep)
	}
}
