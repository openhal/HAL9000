package main

import (
	"hash/fnv"
	"strconv"
	"strings"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
)

// markdown.go provides a HAL-themed markdown renderer built on charmbracelet/glamour.
//
// Glamour emits a self-contained ANSI string; we only consume that string, so it
// coexists fine with the project's charm.land/v2 modules (no type interop needed).
//
// CONCURRENCY INVARIANT: Bubble Tea runs Update and View on a single goroutine, so
// the renderer cache and render cache below are never touched concurrently. No mutex
// is required. If that ever changes, these globals must be guarded.

// ── HAL-themed glamour style ────────────────────────────────

func strPtr(s string) *string { return &s }
func uintPtr(u uint) *uint    { return &u }

// halStyleConfig starts from glamour's built-in dark style and overrides colors and
// spacing to match HAL's aesthetic: orange/red headings, cyan inline code, muted-gray
// table borders, no left gutter (we add our own indent), and no global background.
var halStyleConfig = buildHALStyle()

func buildHALStyle() ansi.StyleConfig {
	c := styles.DarkStyleConfig // shallow copy; we reassign (never mutate through) pointers

	// Document: no extra block padding, no left margin/indent — we add our own indent.
	c.Document.BlockPrefix = ""
	c.Document.BlockSuffix = ""
	c.Document.Margin = uintPtr(0)
	c.Document.Indent = uintPtr(0)
	c.Document.Color = strPtr("#c8c8c8")

	// Headings → HAL orange/red.
	c.Heading.Color = strPtr("#ff6432")
	c.Heading.Bold = boolPtrMD(true)
	// H1: drop the inverted background block, use bright HAL orange.
	c.H1.Prefix = ""
	c.H1.Suffix = ""
	c.H1.BackgroundColor = nil
	c.H1.Color = strPtr("#ff6432")
	c.H1.Bold = boolPtrMD(true)
	c.H2.Prefix = "## "
	c.H2.Color = strPtr("#ff4614")
	c.H2.Bold = boolPtrMD(true)
	c.H3.Prefix = "### "
	c.H3.Color = strPtr("#e08c5a")
	c.H3.Bold = boolPtrMD(true)

	// Inline code → cyan, no background (terminal black bg).
	c.Code.Color = strPtr("#50dcdc")
	c.Code.BackgroundColor = nil
	c.Code.Prefix = ""
	c.Code.Suffix = ""

	// Code block: keep a subtle margin so the fenced block reads as a block.
	c.CodeBlock.Margin = uintPtr(1)

	// Bold/strong → HAL orange-red for emphasis.
	c.Strong.Color = strPtr("#ff6432")
	c.Strong.Bold = boolPtrMD(true)

	// Blockquote indent bar in muted gray.
	c.BlockQuote.Color = strPtr("#8c8c8c")

	// Horizontal rule in muted gray.
	c.HorizontalRule.Color = strPtr("#5a5a5a")

	// Table borders/separators in muted gray with box-drawing characters.
	c.Table.Color = strPtr("#8c8c8c")
	c.Table.CenterSeparator = strPtr("┼")
	c.Table.ColumnSeparator = strPtr("│")
	c.Table.RowSeparator = strPtr("─")

	// Links: keep readable cyan-ish, underlined.
	c.Link.Color = strPtr("#64b4ff")
	c.LinkText.Color = strPtr("#a0c8ff")

	return c
}

// boolPtrMD is a local bool pointer helper (separate name to avoid colliding with any
// existing helper in the package).
func boolPtrMD(b bool) *bool { return &b }

// ── Renderer cache (per width) ──────────────────────────────

// Word-wrap width is fixed at renderer creation, so we cache the renderer for the most
// recently used width only — renders for other widths are invalidated anyway.
var rendererCache = map[int]*glamour.TermRenderer{}

func rendererForWidth(width int) (*glamour.TermRenderer, error) {
	if r, ok := rendererCache[width]; ok {
		return r, nil
	}
	r, err := glamour.NewTermRenderer(
		glamour.WithStyles(halStyleConfig),
		glamour.WithWordWrap(width),
	)
	if err != nil {
		return nil, err
	}
	rendererCache = map[int]*glamour.TermRenderer{width: r}
	return r, nil
}

// ── Render cache (per width+text) ───────────────────────────

// renderCache maps a hash of (width, text) → rendered lines so repeated frames are
// O(1). A streaming HAL message whose text changes each frame will miss the cache and
// re-render every frame — acceptable, since it is a single message.
var renderCache = map[string][]string{}
var lastRenderWidth = -1

func cacheKey(width int, text string) string {
	h := fnv.New64a()
	h.Write([]byte(strconv.Itoa(width)))
	h.Write([]byte("\x00"))
	h.Write([]byte(text))
	return strconv.FormatUint(h.Sum64(), 16)
}

// renderMarkdownBlock renders markdown text with the width-appropriate renderer and
// returns the rendered lines (trailing blank lines trimmed) and true on success. On
// ANY error it returns (nil, false) so callers can fall back to plain rendering.
func renderMarkdownBlock(text string, width int) ([]string, bool) {
	// When width changes, wrapping changes, so previously cached renders are invalid.
	if width != lastRenderWidth {
		renderCache = map[string][]string{}
		lastRenderWidth = width
	}
	// Cap cache size: entries for messages dropped from history are never hit again.
	// A flush costs the same as the width-change flush above (at most ~maxMessages
	// re-renders on the next frame).
	if len(renderCache) > maxMessages*2 {
		renderCache = map[string][]string{}
	}

	key := cacheKey(width, text)
	if lines, ok := renderCache[key]; ok {
		return lines, true
	}

	r, err := rendererForWidth(width)
	if err != nil {
		return nil, false
	}
	out, err := r.Render(text)
	if err != nil {
		return nil, false
	}

	lines := strings.Split(out, "\n")
	// Trim trailing empty lines (glamour appends trailing newlines).
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return nil, false
	}

	renderCache[key] = lines
	return lines, true
}
