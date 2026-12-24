package report

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAXICell_CutCarriesTruncatedAndFullSize is Exception 3 (axi.md principle
// 3): a cell over maxTextLen keeps its 497-rune prefix and ellipsis, then says
// it was cut and how long the whole text is, counted in runes of the sanitized
// text. full skips the cut.
func TestAXICell_CutCarriesTruncatedAndFullSize(t *testing.T) {
	long := strings.Repeat("é", 1847)
	got := AXICell(long, false)
	assert.Equal(t, strings.Repeat("é", 497)+"..."+" (truncated: true, full size: 1847 runes; --full prints it whole)", got)

	assert.Equal(t, long, AXICell(long, true), "--full prints the cell whole")

	exact := strings.Repeat("a", maxTextLen)
	assert.Equal(t, exact, AXICell(exact, false), "a cell of exactly maxTextLen runes is not cut")
	assert.NotContains(t, AXICell("short", false), "truncated")

	// The size counts the sanitized text: control bytes are not part of it.
	assert.Contains(t, AXICell(strings.Repeat("b", 600)+strings.Repeat("\x1b", 60), false), "full size: 600 runes")
	assert.Equal(t, "ab", AXICell("a\x1bb", true), "--full still sanitizes")
}

// TestAXICell_FullSizeNamesRunes: the hint's number counts runes and says so.
// A two-byte rune makes the rune and byte counts differ, so the hint must
// carry the rune count with the unit "runes", never the byte count.
func TestAXICell_FullSizeNamesRunes(t *testing.T) {
	long := strings.Repeat("é", 600)
	require.Equal(t, 1200, len(long), "é is two bytes, so bytes and runes differ")
	got := AXICell(long, false)
	assert.Contains(t, got, "full size: 600 runes;")
	assert.NotContains(t, got, "1200")
	assert.NotContains(t, got, "chars")
}

// TestRenderAXIPaginatedFull_RestoresLongFinding: a long problem is cut with its
// full size on the default path, and the --full entry point prints it whole.
func TestRenderAXIPaginatedFull_RestoresLongFinding(t *testing.T) {
	findings := withFindingIDs(sample())
	findings[0].Problem = strings.Repeat("p", 1200)

	var cut bytes.Buffer
	require.NoError(t, RenderAXIPaginated(&cut, findings, AXIMaxLinesDefault, Fields{}))
	row := decodeAXI(t, cut.Bytes()).Rows[0]
	assert.Equal(t, strings.Repeat("p", 497)+"... (truncated: true, full size: 1200 runes; --full prints it whole)", row["problem"])

	var whole bytes.Buffer
	require.NoError(t, RenderAXIPaginatedFull(&whole, findings, AXIMaxLinesDefault, Fields{}))
	assert.Equal(t, findings[0].Problem, decodeAXI(t, whole.Bytes()).Rows[0]["problem"])
	assert.NotContains(t, whole.String(), "full size:")
}

// TestRenderAXIPaginated_UncutCarriesNoCellHint: a report whose cells all fit
// carries no cell-cut hint anywhere.
func TestRenderAXIPaginated_UncutCarriesNoCellHint(t *testing.T) {
	var b bytes.Buffer
	require.NoError(t, RenderAXIPaginated(&b, withFindingIDs(sample()), AXIMaxLinesDefault, AllFields))
	assert.NotContains(t, b.String(), "truncated: true")
	assert.NotContains(t, b.String(), "full size:")
}

// TestAXIRowLimit is the row budget the paginated payload and the CLI's
// ATCR_AXI_MAX_LINES hint share: the header takes line 1, and a non-positive
// cap falls back to the default.
func TestAXIRowLimit(t *testing.T) {
	assert.Equal(t, 4, AXIRowLimit(5))
	assert.Equal(t, 0, AXIRowLimit(1))
	assert.Equal(t, AXIMaxLinesDefault-1, AXIRowLimit(0))
	assert.Equal(t, AXIMaxLinesDefault-1, AXIRowLimit(-3))
}
