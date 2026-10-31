package agent

import (
	"fmt"
	"html"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	projectInstructionBytes = 16000
	instructionFileBytes    = 8000
	memoryInstructionBytes  = 12000
	instructionTruncation   = "\n\n[...truncated by instruction byte budget]"
)

// InstructionSourceInspect contains accounting only, never source contents.
type InstructionSourceInspect struct {
	Source        string
	Name          string
	Status        string
	Reason        string
	OriginalBytes int
	IncludedBytes int
	RenderedBytes int
	LimitBytes    int
	Delivery      string
}

type instructionSource struct {
	info          InstructionSourceInspect
	body          string
	softTruncated bool
}

func readInstructionSource(source, name, path string) (instructionSource, bool) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return instructionSource{}, false
	}
	if err != nil || !info.Mode().IsRegular() {
		if err == nil {
			err = fmt.Errorf("instruction source is not a regular file")
		}
		slog.Warn("instruction source could not be read", "path", path, "error", err)
		return instructionSource{info: InstructionSourceInspect{Source: source, Name: name, Status: "read_error", Reason: err.Error()}}, true
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return instructionSource{}, false
	}
	s := instructionSource{info: InstructionSourceInspect{Source: source, Name: name, OriginalBytes: len(data)}}
	if err != nil {
		s.info.Status, s.info.Reason = "read_error", err.Error()
		slog.Warn("instruction source could not be read", "path", path, "error", err)
		return s, true
	}
	if !utf8.Valid(data) || !utf8.ValidString(name) {
		s.info.Status, s.info.Reason = "invalid_utf8", "invalid UTF-8; source skipped"
		if !utf8.ValidString(name) {
			s.info.Name = strconv.QuoteToASCII(name)
		}
		slog.Warn("instruction source skipped: invalid UTF-8", "path", path)
		return s, true
	}
	s.body = strings.TrimSpace(string(data))
	if s.body == "" {
		s.info.Status, s.info.Reason = "empty", "empty source"
	}
	return s, true
}

func utf8BytePrefix(s string, n int) string {
	n = max(0, min(n, len(s)))
	for n > 0 && n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// The predicate measures the final representation, including any escaping.
func fitInstruction(body string, wrap func(string) string, fits func(string) bool) (string, int, bool) {
	if full := wrap(body); fits(full) {
		return full, len(body), false
	}
	if !fits(wrap(instructionTruncation)) {
		return "", 0, true
	}
	lo, hi := 0, len(body)
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if fits(wrap(utf8BytePrefix(body, mid) + instructionTruncation)) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	prefix := utf8BytePrefix(body, lo)
	return wrap(prefix + instructionTruncation), len(prefix), true
}

func projectInstructionFrame(name, body string) string {
	name = html.EscapeString(name)
	name = strings.NewReplacer("\n", "&#10;", "\r", "&#13;", "\t", "&#9;").Replace(name)
	body = strings.ReplaceAll(body, "</project_context>", `<\/project_context>`)
	return fmt.Sprintf("<project_context file=\"%s\">\n%s\n</project_context>", name, body)
}

// outer is used by runtime hints to count the complete JSON data envelope.
func renderInstructionSources(sources []instructionSource, total, perFile int,
	frame func(string, string) string, outer func(string) string,
) ([]string, []InstructionSourceInspect) {
	var parts []string
	reports := make([]InstructionSourceInspect, 0, len(sources))
	for _, source := range sources {
		info := source.info
		if !utf8.ValidString(info.Name) {
			info.Name = strconv.QuoteToASCII(info.Name)
			info.Status, info.Reason = "invalid_utf8", "invalid UTF-8 source label; source skipped"
		}
		info.LimitBytes = perFile
		if info.Status == "empty" {
			reports = append(reports, info)
			continue
		}
		body := source.body
		if info.Status != "" {
			// Error details belong in diagnostics, not the model prompt.
			body = fmt.Sprintf("[instruction source skipped: %s]", info.Status)
		}
		part, included, truncated := fitInstruction(body, func(body string) string {
			return frame(info.Name, body)
		}, func(part string) bool {
			candidate := strings.Join(append(append([]string(nil), parts...), part), "\n\n")
			return len(part) <= perFile && len(outer(candidate)) <= total
		})
		info.RenderedBytes = len(part)
		if info.Status == "" {
			info.IncludedBytes = included
			switch {
			case part == "":
				info.Status, info.Reason = "omitted", "rendered byte budget exhausted"
			case truncated:
				info.Status, info.Reason = "truncated", "rendered byte budget"
			default:
				info.Status = "included"
			}
			if source.softTruncated && info.Status == "included" {
				info.Status, info.Reason = "truncated", "section-aware memory budget"
			}
		}
		if part != "" {
			parts = append(parts, part)
		}
		reports = append(reports, info)
	}
	return parts, reports
}

func identityInstructionFrame(_, body string) string { return body }
func identityInstructionOuter(body string) string    { return body }
