package commands

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"

	"github.com/covoyage/covonaut/tui/component"

	"github.com/covoyage/covo-agent/internal/i18n"
	"github.com/covoyage/covo-agent/internal/safego"
)

var externalEditorOpen atomic.Bool

// parseEditorCommand splits an $EDITOR/$VISUAL string (for example
// `code --wait` or `"/path/with spaces/nvim" -u NONE`) into binary + args.
func parseEditorCommand(raw string) []string {
	var args []string
	var cur strings.Builder
	inSingle, inDouble, escaped := false, false, false
	flush := func() {
		if cur.Len() > 0 {
			args = append(args, cur.String())
			cur.Reset()
		}
	}
	for _, r := range raw {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case r == '\\' && !inSingle:
			escaped = true
		case r == '\'' && !inDouble:
			inSingle = !inSingle
		case r == '"' && !inSingle:
			inDouble = !inDouble
		case (r == ' ' || r == '\t') && !inSingle && !inDouble:
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return args
}

// openExternalEditor opens the current editor content in $EDITOR (or vi/nvim
// as fallback), suspending the TUI terminal cleanly while the external editor
// owns stdin/stdout, then reads back the modified content.
func openExternalEditor(editor *component.Editor) {
	if editor == nil {
		return
	}
	if !externalEditorOpen.CompareAndSwap(false, true) {
		return
	}
	safego.SafeGo(func() {
		defer externalEditorOpen.Store(false)
		runExternalEditorSync(editor)
	}, nil)
}

func runExternalEditorSync(editor *component.Editor) {
	f, err := os.CreateTemp("", "covo-edit-*.md")
	if err != nil {
		loadUIBus().PrintError(fmt.Errorf("create temp file: %w", err))
		return
	}
	tmpPath := f.Name()

	current := editor.GetValue()
	if _, err := f.WriteString(current); err != nil {
		f.Close()
		os.Remove(tmpPath)
		loadUIBus().PrintError(fmt.Errorf("write temp file: %w", err))
		return
	}
	f.Close()
	defer os.Remove(tmpPath)

	editorSpec := strings.TrimSpace(os.Getenv("EDITOR"))
	if editorSpec == "" {
		editorSpec = strings.TrimSpace(os.Getenv("VISUAL"))
	}
	var argv []string
	if editorSpec != "" {
		argv = parseEditorCommand(editorSpec)
	}
	if len(argv) == 0 {
		for _, candidate := range []string{"nvim", "vim", "vi", "nano"} {
			if _, err := exec.LookPath(candidate); err == nil {
				argv = []string{candidate}
				break
			}
		}
	}
	if len(argv) == 0 {
		loadUIBus().PrintSystem(i18n.T("external_editor.not_found"))
		return
	}

	loadUIBus().PrintSystem(i18n.T("external_editor.opening", "editor", argv[0]))

	cmdArgs := append(append([]string(nil), argv[1:]...), tmpPath)
	cmd := exec.Command(argv[0], cmdArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	// Interactive mode redirects os.Stderr to the log file; attach /dev/tty
	// when available so terminal editors keep a working stderr.
	var ttyFile *os.File
	if f, ttyErr := os.OpenFile("/dev/tty", os.O_RDWR, 0); ttyErr == nil {
		ttyFile = f
		cmd.Stderr = ttyFile
		defer ttyFile.Close()
	} else {
		cmd.Stderr = os.Stderr
	}

	type suspendHost interface {
		RunSuspended(func() error) error
	}
	runCmd := func() error { return cmd.Run() }
	var runErr error
	if host := loadUIBus().Host(); host != nil {
		if sh, ok := any(host).(suspendHost); ok {
			runErr = sh.RunSuspended(runCmd)
		} else {
			runErr = runCmd()
		}
	} else {
		runErr = runCmd()
	}
	if runErr != nil {
		loadUIBus().PrintError(fmt.Errorf("editor %s: %w", argv[0], runErr))
		return
	}

	content, err := os.ReadFile(tmpPath)
	if err != nil {
		loadUIBus().PrintError(fmt.Errorf("read temp file: %w", err))
		return
	}

	newText := string(content)
	if newText != current {
		editor.SetValue(newText)
		loadUIBus().PrintSystem(i18n.T("external_editor.updated"))
	} else {
		loadUIBus().PrintSystem(i18n.T("external_editor.unchanged"))
	}
	if host := loadUIBus().Host(); host != nil {
		host.RequestRender()
	}
}
