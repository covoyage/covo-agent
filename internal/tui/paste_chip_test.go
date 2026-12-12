package tui

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/tui/theme"
)

func TestShouldChipPaste(t *testing.T) {
	if ShouldChipPaste(strings.Repeat("a", ChipMinRunes)) {
		t.Fatal("150-rune single line should not chip")
	}
	if !ShouldChipPaste(strings.Repeat("a", ChipMinRunes+1)) {
		t.Fatal("151-rune paste should chip")
	}
	if ShouldChipPaste("hello\n") {
		t.Fatal("trailing newline alone should not chip")
	}
	if ShouldChipPaste("a\nb") {
		t.Fatal("two-line paste should stay as text")
	}
	if !ShouldChipPaste("a\nb\nc") {
		t.Fatal("three-line paste should chip")
	}
	if !ShouldChipPaste(strings.Repeat("a", LargePasteThreshold)) {
		t.Fatal("large paste should chip")
	}
}

func TestFileRefFromPaste(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(file, []byte("hi"), 0644); err != nil {
		t.Fatal(err)
	}
	got, ok := FileRefFromPaste(file+"\n", dir)
	if !ok || got != "@file:notes.txt" {
		t.Fatalf("file ref = %q ok=%v", got, ok)
	}
	got, ok = FileRefFromPaste(dir, dir)
	if !ok || got != "@folder:." {
		t.Fatalf("dir ref = %q ok=%v", got, ok)
	}
	if _, ok := FileRefFromPaste("https://example.com/a.go", dir); ok {
		t.Fatal("url should not become a file ref")
	}
	if _, ok := FileRefFromPaste("not-a-path", dir); ok {
		t.Fatal("bare word should not become a file ref")
	}
}

func TestPasteStoreExpand(t *testing.T) {
	store := NewPasteStore()
	blob := strings.Repeat("hello\n", 20)
	chip := store.Store(blob)
	if chip != "[Pasted ~20 lines]" {
		t.Fatalf("chip = %q", chip)
	}
	got := store.Expand("before " + chip + " after")
	if got != "before "+blob+" after" {
		t.Fatalf("expand = %q", got)
	}
}

func TestPasteStoreDisambiguatesDuplicateChips(t *testing.T) {
	store := NewPasteStore()
	first := store.Store("a\nb")
	second := store.Store("c\nd")
	if first != "[Pasted ~2 lines]" {
		t.Fatalf("first chip = %q", first)
	}
	if second != "[Pasted ~2 lines #2]" {
		t.Fatalf("second chip = %q", second)
	}
	got := store.Expand(first + " " + second)
	if got != "a\nb c\nd" {
		t.Fatalf("expand = %q", got)
	}
}

func TestPasteStoreSinglePassNoNestedExpansionAndPrune(t *testing.T) {
	store := NewPasteStore()
	secretChip := store.Store("TOP_SECRET\nLINE2")
	// Blob 2 literally contains the token string of chip 1 (e.g. from a log).
	logChip := store.Store("log line with literal " + secretChip + "\nline2\nline3")

	expanded := store.Expand("inspect " + logChip)
	if strings.Contains(expanded, "TOP_SECRET") {
		t.Fatalf("nested chip literal inside blob was re-expanded: %q", expanded)
	}
	if !strings.Contains(expanded, "literal "+secretChip) {
		t.Fatalf("original literal chip text was altered: %q", expanded)
	}

	// ExpandAndPrune consumes chips so a later turn mentioning the literal chip
	// text does not resurrect old paste contents.
	out := store.ExpandAndPrune("send " + secretChip)
	if out != "send TOP_SECRET\nLINE2" {
		t.Fatalf("ExpandAndPrune = %q", out)
	}
	later := store.Expand("talking about " + secretChip)
	if later != "talking about "+secretChip {
		t.Fatalf("pruned chip still expanded in later turn: %q", later)
	}
}

func TestStylePasteChips(t *testing.T) {
	in := "prefix [Pasted ~6 lines] suffix"
	got := StylePasteChips(in)
	if !strings.Contains(got, "[Pasted ~6 lines]") {
		t.Fatalf("styled = %q", got)
	}
	if StylePasteChips("plain") != "plain" {
		t.Fatal("non-chip text should pass through")
	}
}

func TestPasteChipStyleUsesThemeWarning(t *testing.T) {
	theme.ForceColor(true)
	prev := theme.CurrentPalette()
	t.Cleanup(func() {
		if prev != nil && prev.Semantic != nil {
			theme.SyncPaletteGlobals(prev.Semantic, prev.Mode)
		}
	})
	theme.SyncPaletteGlobals(&theme.SemanticTheme{
		Warning: "#112233",
		Accent:  "#ff00ff",
		Text:    "#eeeeee",
	}, theme.ColorModeTruecolor)

	st := pasteChipStyle(theme.CurrentPalette())
	got := st.Render("[Pasted ~2 lines]")
	if !strings.Contains(got, "48;2;17;34;51") {
		t.Fatalf("expected warning background, got %q", got)
	}
	if strings.Contains(got, "48;2;255;0;255") {
		t.Fatalf("should not fall back to accent when warning is set, got %q", got)
	}
}

func TestPasteChipStyleAlwaysCarriesForegroundAndBackground(t *testing.T) {
	// A chip must stay legible: it needs a foreground AND a background,
	// and it must never emit a bare SGR 0 (which resets every attribute,
	// including the background).
	theme.ForceColor(true)
	prev := theme.CurrentPalette()
	t.Cleanup(func() {
		if prev != nil && prev.Semantic != nil {
			theme.SyncPaletteGlobals(prev.Semantic, prev.Mode)
		}
	})
	theme.SyncPaletteGlobals(&theme.SemanticTheme{
		Warning: "#d4a843",
		Accent:  "#d4a843",
		Text:    "#e0e0e0",
	}, theme.ColorModeTruecolor)

	for _, pal := range []*theme.Palette{theme.CurrentPalette(), nil} {
		got := pasteChipStyle(pal).Render("[Pasted ~2 lines]")
		params := got[strings.Index(got, "\x1b[")+2 : strings.Index(got, "m")]

		// A bare "0" parameter resets every attribute, including the
		// background that was just set.
		if hasBareSGRReset(params) {
			t.Fatalf("chip emits a bare SGR reset: %q", got)
		}
		if !hasColorSpec(params, "38", 30, 37, 90, 97) {
			t.Fatalf("chip has no foreground: %q", got)
		}
		if !hasColorSpec(params, "48", 40, 47, 100, 107) {
			t.Fatalf("chip has no background: %q", got)
		}
	}
}

// hasColorSpec reports whether the SGR parameter list contains a colour
// specification for the given extended prefix ("38"/"48") or one of the
// given plain code ranges.
func hasColorSpec(params, extPrefix string, ranges ...int) bool {
	for _, p := range strings.Split(params, ";") {
		if strings.HasPrefix(p, extPrefix+";") {
			return true
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			continue
		}
		for _, r := range ranges {
			if n >= r && n <= r+7 {
				return true
			}
		}
	}
	return false
}

func hasBareSGRReset(params string) bool {
	parts := strings.Split(params, ";")
	for i := 0; i < len(parts); i++ {
		switch parts[i] {
		case "38", "48":
			if i+1 < len(parts) {
				switch parts[i+1] {
				case "2":
					i += 4
				case "5":
					i += 2
				}
			}
		case "0":
			return true
		}
	}
	return false
}

func TestHasBareSGRReset(t *testing.T) {
	for _, test := range []struct {
		params string
		want   bool
	}{
		{params: "0", want: true},
		{params: "1;0;31", want: true},
		{params: "38;2;0;0;0", want: false},
		{params: "48;5;0", want: false},
		{params: "38;2;0;0;0;0", want: true},
		{params: "48;5;0;0", want: true},
		{params: "1;31", want: false},
	} {
		if got := hasBareSGRReset(test.params); got != test.want {
			t.Errorf("hasBareSGRReset(%q) = %v, want %v", test.params, got, test.want)
		}
	}
}

func TestPasteStoreNil(t *testing.T) {
	var store *PasteStore
	if store.Expand("x") != "x" {
		t.Fatal("nil expand should pass through")
	}
	if store.Store("blob") != "blob" {
		t.Fatal("nil store should return original text")
	}
}
