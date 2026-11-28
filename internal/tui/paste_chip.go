package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/covoyage/covonaut/tui/theme"
)

// LargePasteThreshold is the byte size above which a single-line paste is
// stored as a chip instead of exploding the composer.
const LargePasteThreshold = 10 * 1024

// ChipMinLines / ChipMinRunes: two-line snippets stay as text; only
// larger pastes collapse to a chip.
const ChipMinLines = 3
const ChipMinRunes = 150

const pasteChipPrefix = "[Pasted ~"

var pasteChipRe = regexp.MustCompile(`\[Pasted ~[^\]]+\]`)

const maxStoredPastes = 64

// PasteStore holds pasted blobs keyed by the chip token shown in the editor.
type PasteStore struct {
	mu     sync.Mutex
	next   atomic.Int64
	pastes map[int]string
	chips  map[string]int
	order  []string
}

// NewPasteStore creates an empty paste store.
func NewPasteStore() *PasteStore {
	return &PasteStore{
		pastes: make(map[int]string),
		chips:  make(map[string]int),
	}
}

// Store records text and returns the chip token inserted into the editor.
func (s *PasteStore) Store(text string) string {
	if s == nil {
		return text
	}
	id := int(s.next.Add(1))
	label := pasteChipLabel(text)
	chip := fmt.Sprintf("[Pasted ~%s]", label)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.chips[chip]; exists {
		chip = fmt.Sprintf("[Pasted ~%s #%d]", label, id)
	}
	s.pastes[id] = text
	s.chips[chip] = id
	s.order = append(s.order, chip)
	for len(s.order) > maxStoredPastes {
		oldest := s.order[0]
		s.order = s.order[1:]
		if oldID, ok := s.chips[oldest]; ok {
			delete(s.pastes, oldID)
			delete(s.chips, oldest)
		}
	}
	return chip
}

// Expand replaces paste chips with the stored blobs in a single pass so
// expanded blobs are never re-scanned for nested chip tokens.
func (s *PasteStore) Expand(input string) string {
	return s.expand(input, false)
}

// ExpandAndPrune expands paste chips in a single pass and drops all stored
// paste blobs consumed (or abandoned) on submit to bound memory and prevent
// stale chip literals in later turns from expanding unexpectedly.
func (s *PasteStore) ExpandAndPrune(input string) string {
	return s.expand(input, true)
}

func (s *PasteStore) expand(input string, prune bool) string {
	if s == nil {
		return input
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := input
	if strings.Contains(input, pasteChipPrefix) && len(s.chips) > 0 {
		out = pasteChipRe.ReplaceAllStringFunc(input, func(tok string) string {
			if id, ok := s.chips[tok]; ok {
				return s.pastes[id]
			}
			return tok
		})
	}
	if prune {
		clear(s.pastes)
		clear(s.chips)
		s.order = nil
	}
	return out
}

// ShouldChip reports whether pasted text should be collapsed.
func ShouldChipPaste(text string) bool {
	t := strings.TrimRight(text, "\r\n")
	if t == "" {
		return false
	}
	if pasteLineCount(text) >= ChipMinLines {
		return true
	}
	return len([]rune(t)) > ChipMinRunes || len(text) >= LargePasteThreshold
}

// FileRefFromPaste returns an @file/@folder reference when the paste is a
// single existing local path. consume is false when the text should be
// inserted unchanged.
func FileRefFromPaste(text, cwd string) (string, bool) {
	path := pastedLocalPath(text)
	if path == "" {
		return "", false
	}
	resolved := path
	if cwd != "" && !filepath.IsAbs(resolved) {
		resolved = filepath.Join(cwd, resolved)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", false
	}
	kind := "file"
	if info.IsDir() {
		kind = "folder"
	}
	display := resolved
	if cwd != "" {
		if rel, err := filepath.Rel(cwd, resolved); err == nil && rel != "" && !strings.HasPrefix(rel, "..") {
			display = rel
		}
	}
	if strings.ContainsAny(display, " \t") {
		return "@" + kind + ":`" + display + "`", true
	}
	return "@" + kind + ":" + display, true
}

func pastedLocalPath(text string) string {
	t := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"))
	if t == "" || strings.Contains(t, "\n") {
		return ""
	}
	if strings.Contains(t, "://") {
		return ""
	}
	if strings.HasPrefix(t, "~") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		if t == "~" {
			return home
		}
		if strings.HasPrefix(t, "~/") {
			t = filepath.Join(home, t[2:])
		}
	}
	if !strings.ContainsAny(t, `/\`) && !filepath.IsAbs(t) {
		return ""
	}
	return t
}

// StylePasteChips wraps chip tokens in the composer using the active theme.
func StylePasteChips(s string) string {
	if !strings.Contains(s, pasteChipPrefix) {
		return s
	}
	st := pasteChipStyle(theme.CurrentPalette())
	return pasteChipRe.ReplaceAllStringFunc(s, func(chip string) string {
		return st.Render(chip)
	})
}

func pasteChipStyle(pal *theme.Palette) theme.Style {
	s := theme.NewStyle().Bold()
	if pal == nil {
		return s.Bg(theme.Yellow).WithFgParams(theme.FgParams("#000000", theme.DetectColorMode()))
	}
	bg := ""
	if pal.Semantic != nil {
		bg = pal.Semantic.Warning
		if bg == "" {
			bg = pal.Semantic.Accent
		}
	}
	if params := theme.BgParams(bg, pal.Mode); params != "" {
		s = s.WithBgParams(params)
	} else {
		s = s.Bg(theme.Yellow)
	}
	fg := contrastingChipFg(bg)
	if params := theme.FgParams(fg, pal.Mode); params != "" {
		s = s.WithFgParams(params)
	} else {
		// Fg(theme.Black) would emit a bare SGR 0, which resets every
		// attribute — including the background set just above.
		s = s.WithFgParams(theme.FgParams("#000000", pal.Mode))
	}
	return s
}

func contrastingChipFg(bg string) string {
	r, g, b, ok := chipHexRGB(bg)
	if !ok {
		if n, err := strconv.Atoi(strings.TrimSpace(bg)); err == nil && n >= 0 && n <= 255 {
			if n >= 244 || n == 7 || n == 15 {
				return "#1a1a1a"
			}
			return "#f4f4f4"
		}
		return "#1a1a1a"
	}
	luma := 0.2126*float64(r) + 0.7152*float64(g) + 0.0722*float64(b)
	if luma >= 140 {
		return "#1a1a1a"
	}
	return "#f4f4f4"
}

func chipHexRGB(hex string) (r, g, b int, ok bool) {
	h := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(hex)), "#")
	if len(h) != 6 {
		return 0, 0, 0, false
	}
	n, err := strconv.ParseUint(h, 16, 32)
	if err != nil {
		return 0, 0, 0, false
	}
	return int((n >> 16) & 0xff), int((n >> 8) & 0xff), int(n & 0xff), true
}

func pasteLineCount(text string) int {
	t := strings.TrimRight(text, "\r\n")
	if t == "" {
		return 0
	}
	return strings.Count(t, "\n") + 1
}

func pasteChipLabel(text string) string {
	n := len([]rune(text))
	lines := pasteLineCount(text)
	if lines <= 1 {
		return fmt.Sprintf("%d chars", n)
	}
	return fmt.Sprintf("%d lines", lines)
}
