package tools

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

const computerUseFrameTTL = 30 * time.Second

// ComputerUsePolicy controls per-application allow/deny rules for desktop
// automation. Explicit DeniedApps always take precedence. When AllowedApps is
// non-empty or DefaultAppAccess is "deny", only matching apps are permitted.
type ComputerUsePolicy struct {
	DefaultAppAccess string   `yaml:"default_app_access,omitempty" json:"default_app_access,omitempty"` // ""|"allow"|"deny"
	AllowedApps      []string `yaml:"allowed_apps,omitempty" json:"allowed_apps,omitempty"`
	DeniedApps       []string `yaml:"denied_apps,omitempty" json:"denied_apps,omitempty"`
}

func (p *ComputerUsePolicy) CheckApp(app string) error {
	if p == nil {
		return nil
	}
	target := strings.ToLower(strings.TrimSpace(app))
	if target == "" {
		if p.restricted() {
			return fmt.Errorf("computer_use: foreground app is required by policy")
		}
		return nil
	}
	for _, denied := range p.DeniedApps {
		if appRuleMatches(target, denied) {
			return fmt.Errorf("computer_use: access to app %q is denied by policy", app)
		}
	}
	if len(p.AllowedApps) > 0 {
		for _, allowed := range p.AllowedApps {
			if appRuleMatches(target, allowed) {
				return nil
			}
		}
		return fmt.Errorf("computer_use: app %q is not in allowed_apps policy", app)
	}
	if strings.EqualFold(strings.TrimSpace(p.DefaultAppAccess), "deny") {
		return fmt.Errorf("computer_use: access to app %q is denied by default_app_access policy", app)
	}
	return nil
}

func (p *ComputerUsePolicy) restricted() bool {
	return p != nil && (len(p.AllowedApps) > 0 || len(p.DeniedApps) > 0 || strings.EqualFold(strings.TrimSpace(p.DefaultAppAccess), "deny"))
}

func appRuleMatches(target, rule string) bool {
	r := strings.ToLower(strings.TrimSpace(rule))
	if r == "" {
		return false
	}
	if r == "*" {
		return true
	}
	return target == r || strings.Contains(target, r)
}

var computerBlockedKeyCombos = map[string]string{
	"cmd+shift+backspace": "Empty Trash — blocked for safety",
	"alt+cmd+backspace":   "Force Delete — blocked for safety",
	"cmd+ctrl+q":          "Lock Screen — blocked for safety",
	"cmd+shift+q":         "Log Out — blocked for safety",
	"alt+cmd+shift+q":     "Force Log Out — blocked for safety",
	"super+r":             "Run dialog — blocked for safety",
	"ctrl+shift+escape":   "Task Manager — blocked for safety",
	"alt+ctrl+delete":     "System security/reboot screen — blocked for safety",
	"alt+f4":              "Close window — blocked for safety",
	"super+x":             "Power menu — blocked for safety",
	"alt+ctrl+f2":         "TTY switch — blocked for safety",
	"alt+f2":              "Run dialog — blocked for safety",
	"alt+ctrl+t":          "Terminal launch — blocked for safety",
}

var computerBlockedTextPatterns = []struct {
	re     *regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`(?i)curl\s+.*?\|\s*(?:ba|z|k)?sh\b`), "piped curl-to-shell execution"},
	{regexp.MustCompile(`(?i)wget\s+.*?\|\s*(?:ba|z|k)?sh\b`), "piped wget-to-shell execution"},
	{regexp.MustCompile(`(?i)sudo\s+rm\s+-[rfv]+\s+`), "destructive sudo rm"},
	{regexp.MustCompile(`(?i)\brm\s+-[rfv]+\s+/`), "root filesystem deletion"},
	{regexp.MustCompile(`:\(\s*\{[^}]*:[^}]*\}\s*;?\s*:`), "fork bomb"},
}

func normalizeKeyCombo(raw string) (mods []string, key string) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(raw)), "+")
	seen := make(map[string]bool)
	for i, part := range parts {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if i < len(parts)-1 {
			switch p {
			case "command", "cmd", "meta":
				p = "cmd"
			case "control", "ctrl":
				p = "ctrl"
			case "option", "opt", "alt":
				p = "alt"
			case "shift":
				p = "shift"
			case "win", "windows", "super":
				p = "super"
			}
			if !seen[p] {
				seen[p] = true
				mods = append(mods, p)
			}
			continue
		}
		switch p {
		case "esc":
			p = "escape"
		case "del":
			p = "delete"
		case "bs":
			p = "backspace"
		}
		key = p
	}
	sort.Strings(mods)
	return mods, key
}

func checkComputerBlockedKeyCombo(raw string) error {
	mods, key := normalizeKeyCombo(raw)
	if key == "" {
		return nil
	}
	canonical := key
	if len(mods) > 0 {
		canonical = strings.Join(mods, "+") + "+" + key
	}
	if reason, blocked := computerBlockedKeyCombos[canonical]; blocked {
		return fmt.Errorf("computer_use: blocked key combo %q (%s)", raw, reason)
	}
	return nil
}

func checkComputerBlockedText(text string) error {
	for _, pat := range computerBlockedTextPatterns {
		if pat.re.MatchString(text) {
			return fmt.Errorf("computer_use: blocked text input (%s)", pat.reason)
		}
	}
	return nil
}

type computerFrame struct {
	ID            string
	Path          string
	Width         int
	Height        int
	LogicalWidth  int
	LogicalHeight int
	ScaleX        float64
	ScaleY        float64
	Captured      time.Time
	App           string
}

func (f *computerFrame) toLogical(x, y int) (int, int) {
	if f == nil {
		return x, y
	}
	sx, sy := f.ScaleX, f.ScaleY
	if sx <= 0 {
		sx = 1
	}
	if sy <= 0 {
		sy = 1
	}
	return int(math.Round(float64(x) / sx)), int(math.Round(float64(y) / sy))
}

func (f *computerFrame) toLogicalDelta(dx, dy int) (int, int) {
	if f == nil {
		return dx, dy
	}
	sx, sy := f.ScaleX, f.ScaleY
	if sx <= 0 {
		sx = 1
	}
	if sy <= 0 {
		sy = 1
	}
	return int(math.Round(float64(dx) / sx)), int(math.Round(float64(dy) / sy))
}

type computerFrameStore struct {
	mu    sync.Mutex
	frame *computerFrame
}

func (s *computerFrameStore) set(f computerFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frame = &f
}

func (s *computerFrameStore) latest() *computerFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frame == nil {
		return nil
	}
	cp := *s.frame
	return &cp
}

func (s *computerFrameStore) require(frameID string) (*computerFrame, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frame == nil {
		return nil, fmt.Errorf("screenshot first")
	}
	if frameID != "" && frameID != s.frame.ID {
		return nil, fmt.Errorf("unknown frame_id %q; screenshot again", frameID)
	}
	if time.Since(s.frame.Captured) > computerUseFrameTTL {
		return nil, fmt.Errorf("frame stale; screenshot again")
	}
	cp := *s.frame
	return &cp, nil
}

var computerFrames = &computerFrameStore{}
var computerFrameSeq atomic.Uint64

// captureScreenshotFn and captureLogicalDisplaySizeFn are replaced in tests.
var captureScreenshotFn = captureScreenshotDefault
var captureLogicalDisplaySizeFn = captureLogicalDisplaySizeDefault
var foregroundAppFn = foregroundAppDefault

func buildComputerUseTool() *agentcore.Tool {
	return buildComputerUseToolWithStore(nil, computerFrames)
}

func buildComputerUseToolWithPolicy(policy *ComputerUsePolicy) *agentcore.Tool {
	return buildComputerUseToolWithStore(policy, computerFrames)
}

func buildComputerUseToolWithStore(policy *ComputerUsePolicy, frames *computerFrameStore) *agentcore.Tool {
	if frames == nil {
		frames = &computerFrameStore{}
	}
	return &agentcore.Tool{
		Name: "computer_use",
		Description: strings.Join([]string{
			"Control visible desktop apps via accessibility and native input APIs.",
			"Actions: screenshot, inspect_ui, wait, list_apps, get_app_state, focus_app, click, scroll, drag,",
			"type_text, press_key, set_value, secondary_action.",
			"",
			"For page content (navigate, click a link, fill a form) use browser, not this tool.",
			"Reserve computer_use for desktop chrome: address bar, permission prompts,",
			"extension popups, native dialogs, and anything on screen that is not page DOM.",
			"",
			"Call screenshot before click/drag/secondary_action. Coordinates are pixels",
			"in that screenshot (top-left origin); HiDPI/Retina scaling is converted automatically.",
			"Restrictive app policies also require a current screenshot frame for other input actions.",
			"Frames expire after 30s. Use inspect_ui on macOS to query accessibility elements with coordinates.",
			"",
			"macOS: cliclick/Quartz CGEvent/osascript. Linux: xdotool/ydotool/wmctrl. Windows: PowerShell/user32.",
		}, "\n"),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{
						"screenshot", "inspect_ui", "wait",
						"list_apps", "get_app_state", "focus_app", "click",
						"scroll", "drag", "type_text", "press_key",
						"set_value", "secondary_action",
					},
				},
				"app":          map[string]any{"type": "string", "description": "App name (get_app_state/focus_app/inspect_ui)."},
				"x":            map[string]any{"type": "integer", "description": "X coordinate in the last screenshot."},
				"y":            map[string]any{"type": "integer", "description": "Y coordinate in the last screenshot."},
				"text":         map[string]any{"type": "string", "description": "Text to type."},
				"key":          map[string]any{"type": "string", "description": "Key name or combo (e.g. return, cmd+c, ctrl+l)."},
				"value":        map[string]any{"type": "string", "description": "Value to set."},
				"dx":           map[string]any{"type": "integer", "description": "Drag delta X in screenshot pixels."},
				"dy":           map[string]any{"type": "integer", "description": "Drag delta Y in screenshot pixels."},
				"amount":       map[string]any{"type": "integer", "description": "Scroll amount (positive=up, negative=down)."},
				"frame_id":     map[string]any{"type": "string", "description": "Screenshot frame this action refers to."},
				"ms":           map[string]any{"type": "integer", "description": "Wait duration in milliseconds (action=wait, max 10000)."},
				"max_elements": map[string]any{"type": "integer", "description": "Maximum UI elements to return for inspect_ui (default 60, max 150)."},
			},
			"required": []string{"action"},
		},
		Func: func(ctx context.Context, args json.RawMessage) (any, error) {
			p, err := parseComputerUseArgs(args)
			if err != nil {
				return nil, err
			}
			requireInputFrame := func() (*computerFrame, error) {
				if !policy.restricted() {
					switch p.Action {
					case "click", "drag", "secondary_action":
						return frames.require(p.FrameID)
					default:
						return nil, nil
					}
				}
				frame, err := frames.require(p.FrameID)
				if err != nil {
					return nil, err
				}
				app, err := foregroundAppFn()
				if err != nil {
					return nil, fmt.Errorf("computer_use: cannot verify foreground app: %w", err)
				}
				if app == "" || !strings.EqualFold(strings.TrimSpace(app), strings.TrimSpace(frame.App)) {
					return nil, fmt.Errorf("computer_use: foreground app changed since screenshot; screenshot again")
				}
				if err := policy.CheckApp(app); err != nil {
					return nil, err
				}
				return frame, nil
			}
			switch p.Action {
			case "screenshot":
				return takeScreenshotWithStore(frames, policy)
			case "inspect_ui":
				if p.App != "" {
					if err := policy.CheckApp(p.App); err != nil {
						return nil, err
					}
				}
				if policy.restricted() {
					frame, err := requireInputFrame()
					if err != nil {
						return nil, err
					}
					if p.App == "" {
						p.App = frame.App
					}
				}
				return inspectUI(p.App, p.MaxElements, frames.latest())
			case "wait":
				return computerWait(p.MS)
			case "list_apps":
				return listApps()
			case "get_app_state":
				if err := policy.CheckApp(p.App); err != nil {
					return nil, err
				}
				return getAppState(p.App)
			case "focus_app":
				if err := policy.CheckApp(p.App); err != nil {
					return nil, err
				}
				return focusApp(p.App)
			case "click":
				frame, err := requireInputFrame()
				if err != nil {
					return nil, err
				}
				if frame != nil {
					p.X, p.Y = frame.toLogical(p.X, p.Y)
				}
				return click(p.X, p.Y)
			case "scroll":
				if _, err := requireInputFrame(); err != nil {
					return nil, err
				}
				return scroll(p.Amount)
			case "drag":
				frame, err := requireInputFrame()
				if err != nil {
					return nil, err
				}
				if frame != nil {
					p.X, p.Y = frame.toLogical(p.X, p.Y)
					p.DX, p.DY = frame.toLogicalDelta(p.DX, p.DY)
				}
				return drag(p.X, p.Y, p.DX, p.DY)
			case "type_text":
				if err := checkComputerBlockedText(p.Text); err != nil {
					return nil, err
				}
				if _, err := requireInputFrame(); err != nil {
					return nil, err
				}
				return typeTxt(p.Text)
			case "press_key":
				if err := checkComputerBlockedKeyCombo(p.Key); err != nil {
					return nil, err
				}
				if _, err := requireInputFrame(); err != nil {
					return nil, err
				}
				return pressK(p.Key)
			case "set_value":
				if err := checkComputerBlockedText(p.Value); err != nil {
					return nil, err
				}
				if _, err := requireInputFrame(); err != nil {
					return nil, err
				}
				return setVal(p.Value)
			case "secondary_action":
				frame, err := requireInputFrame()
				if err != nil {
					return nil, err
				}
				if frame != nil {
					p.X, p.Y = frame.toLogical(p.X, p.Y)
				}
				return rightClick(p.X, p.Y)
			default:
				return nil, fmt.Errorf("unknown action: %s", p.Action)
			}
		},
	}
}

type computerUseArgs struct {
	Action      string `json:"action"`
	App         string `json:"app"`
	X           int    `json:"x"`
	Y           int    `json:"y"`
	DX          int    `json:"dx"`
	DY          int    `json:"dy"`
	Amount      int    `json:"amount"`
	Text        string `json:"text"`
	Key         string `json:"key"`
	Value       string `json:"value"`
	FrameID     string `json:"frame_id"`
	MS          int    `json:"ms"`
	MaxElements int    `json:"max_elements"`
}

func parseComputerUseArgs(args json.RawMessage) (computerUseArgs, error) {
	var p computerUseArgs
	if err := json.Unmarshal(args, &p); err != nil {
		return p, fmt.Errorf("invalid arguments: %w", err)
	}
	if strings.TrimSpace(p.Action) == "" {
		return p, fmt.Errorf("action is required")
	}
	return p, nil
}

func takeScreenshot() (any, error) {
	return takeScreenshotWithStore(computerFrames, nil)
}

func takeScreenshotWithStore(frames *computerFrameStore, policy *ComputerUsePolicy) (any, error) {
	app := ""
	if policy.restricted() {
		var err error
		app, err = foregroundAppFn()
		if err != nil {
			return nil, fmt.Errorf("computer_use: cannot verify foreground app: %w", err)
		}
		if err := policy.CheckApp(app); err != nil {
			return nil, err
		}
	}
	dir := filepath.Join(os.TempDir(), "covo-computer")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("screenshot dir: %w", err)
	}
	id := fmt.Sprintf("f%d", computerFrameSeq.Add(1))
	path := filepath.Join(dir, "frame-"+id+".png")
	w, h, err := captureScreenshotFn(path)
	if err != nil {
		return nil, err
	}
	lw, lh := w, h
	scaleX, scaleY := 1.0, 1.0
	if dw, dh, ok := captureLogicalDisplaySizeFn(); ok && dw > 0 && dh > 0 && w > 0 && h > 0 {
		sx := float64(w) / float64(dw)
		sy := float64(h) / float64(dh)
		if sx >= 0.5 && sx <= 4.0 && sy >= 0.5 && sy <= 4.0 {
			lw, lh = dw, dh
			scaleX, scaleY = sx, sy
		}
	}
	if policy.restricted() {
		current, err := foregroundAppFn()
		if err != nil {
			return nil, fmt.Errorf("computer_use: cannot verify foreground app after screenshot: %w", err)
		}
		if current == "" || !strings.EqualFold(strings.TrimSpace(current), strings.TrimSpace(app)) {
			return nil, fmt.Errorf("computer_use: foreground app changed during screenshot")
		}
	}
	frames.set(computerFrame{
		ID:            id,
		Path:          path,
		Width:         w,
		Height:        h,
		LogicalWidth:  lw,
		LogicalHeight: lh,
		ScaleX:        scaleX,
		ScaleY:        scaleY,
		Captured:      time.Now(),
		App:           app,
	})
	return map[string]any{
		"action":         "screenshot",
		"path":           path,
		"width":          w,
		"height":         h,
		"logical_width":  lw,
		"logical_height": lh,
		"scale_x":        scaleX,
		"scale_y":        scaleY,
		"frame_id":       id,
		"note":           "click/drag coordinates are pixels in this image (top-left origin); HiDPI scaling is converted automatically. Inspect the PNG before clicking.",
	}, nil
}

func foregroundAppDefault() (string, error) {
	var out []byte
	var err error
	switch runtime.GOOS {
	case "darwin":
		out, err = exec.Command("osascript", "-e", `tell application "System Events" to get name of first application process whose frontmost is true`).Output()
	case "linux":
		var pid []byte
		pid, err = exec.Command("xdotool", "getactivewindow", "getwindowpid").Output()
		if err == nil {
			out, err = exec.Command("ps", "-p", strings.TrimSpace(string(pid)), "-o", "comm=").Output()
		}
	case "windows":
		out, err = exec.Command("powershell", "-NoProfile", "-Command", `Add-Type -TypeDefinition 'using System; using System.Runtime.InteropServices; public class W { [DllImport("user32.dll")] public static extern IntPtr GetForegroundWindow(); [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr h, out uint p); }'; $h=[W]::GetForegroundWindow(); $p=0; [void][W]::GetWindowThreadProcessId($h,[ref]$p); (Get-Process -Id $p).ProcessName`).Output()
	default:
		return "", fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	if err != nil {
		return "", err
	}
	app := strings.TrimSpace(string(out))
	if app == "" {
		return "", fmt.Errorf("no foreground application")
	}
	return app, nil
}

func captureLogicalDisplaySizeDefault() (int, int, bool) {
	if runtime.GOOS != "darwin" {
		return 0, 0, false
	}
	// Query primary display logical bounds via CoreGraphics JXA (fast, no Finder launch).
	out, err := exec.Command("osascript", "-l", "JavaScript", "-e",
		`ObjC.import("CoreGraphics"); var id = $.CGMainDisplayID(); var w = $.CGDisplayPixelsWide(id); var h = $.CGDisplayPixelsHigh(id); w + " " + h`).Output()
	if err != nil {
		return 0, 0, false
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) != 2 {
		return 0, 0, false
	}
	w, err1 := strconv.Atoi(fields[0])
	h, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

func computerWait(ms int) (any, error) {
	if ms <= 0 {
		ms = 500
	}
	if ms > 10000 {
		return nil, fmt.Errorf("wait max is 10000ms")
	}
	time.Sleep(time.Duration(ms) * time.Millisecond)
	return map[string]any{"waited_ms": ms}, nil
}

func captureScreenshotDefault(path string) (width, height int, err error) {
	switch runtime.GOOS {
	case "darwin":
		if err := runDesktop("screencapture", "-x", path); err != nil {
			return 0, 0, err
		}
	case "linux":
		if lookPath("grim") {
			err = runDesktop("grim", path)
		} else if lookPath("import") {
			err = runDesktop("import", "-window", "root", path)
		} else {
			return 0, 0, fmt.Errorf("screenshot: install grim or ImageMagick import")
		}
		if err != nil {
			return 0, 0, err
		}
	case "windows":
		script := fmt.Sprintf(`Add-Type -AssemblyName System.Windows.Forms; Add-Type -AssemblyName System.Drawing; $b=[System.Windows.Forms.Screen]::PrimaryScreen.Bounds; $bmp=New-Object Drawing.Bitmap $b.Width,$b.Height; $g=[Drawing.Graphics]::FromImage($bmp); $g.CopyFromScreen($b.Location,[Drawing.Point]::Empty,$b.Size); $bmp.Save('%s',[Drawing.Imaging.ImageFormat]::Png)`, strings.ReplaceAll(path, `'`, `''`))
		if err := runDesktop("powershell", "-NoProfile", "-Command", script); err != nil {
			return 0, 0, err
		}
	default:
		return 0, 0, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	return pngSize(path)
}

func lookPath(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func pngSize(path string) (int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, fmt.Errorf("read screenshot: %w", err)
	}
	defer f.Close()
	var hdr [24]byte
	if _, err := f.Read(hdr[:]); err != nil {
		return 0, 0, fmt.Errorf("read screenshot header: %w", err)
	}
	if string(hdr[1:4]) != "PNG" {
		return 0, 0, fmt.Errorf("screenshot is not a PNG")
	}
	w := int(binary.BigEndian.Uint32(hdr[16:20]))
	h := int(binary.BigEndian.Uint32(hdr[20:24]))
	return w, h, nil
}

func runDesktop(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%s: %w: %s", name, err, msg)
		}
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func listApps() (any, error) {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("osascript", "-e", `tell application "System Events" to get name of every process whose background only is false`).CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("osascript: %w: %s", err, strings.TrimSpace(string(out)))
		}
		apps := strings.Split(strings.TrimSpace(string(out)), ", ")
		return map[string]any{"apps": apps, "count": len(apps)}, nil
	case "linux":
		out, err := exec.Command("wmctrl", "-l").CombinedOutput()
		if err != nil {
			out, err = exec.Command("xdotool", "search", "--name", ".").CombinedOutput()
			if err != nil {
				return nil, fmt.Errorf("wmctrl/xdotool: %w: %s", err, strings.TrimSpace(string(out)))
			}
			ids := strings.Fields(string(out))
			var names []string
			for _, id := range ids {
				n, _ := exec.Command("xdotool", "getwindowname", id).Output()
				if s := strings.TrimSpace(string(n)); s != "" {
					names = append(names, s)
				}
			}
			return map[string]any{"apps": names, "count": len(names)}, nil
		}
		seen := map[string]bool{}
		var apps []string
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) >= 4 {
				n := strings.Join(f[3:], " ")
				if !seen[n] {
					seen[n] = true
					apps = append(apps, n)
				}
			}
		}
		return map[string]any{"apps": apps, "count": len(apps)}, nil
	case "windows":
		out, err := exec.Command("powershell", "-NoProfile", "-Command",
			`Get-Process|Where{$_.MainWindowTitle}|Select-ExpandProperty MainWindowTitle|Sort -Unique`).CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("powershell: %w: %s", err, strings.TrimSpace(string(out)))
		}
		var apps []string
		for _, line := range strings.Split(string(out), "\n") {
			if s := strings.TrimSpace(line); s != "" {
				apps = append(apps, s)
			}
		}
		return map[string]any{"apps": apps, "count": len(apps)}, nil
	}
	return nil, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
}

func getAppState(app string) (any, error) {
	switch runtime.GOOS {
	case "darwin":
		cmd := exec.Command("osascript", "-e", fmt.Sprintf(
			`tell app "System Events" to set p to first process whose name is "%s"
return "frontmost="&frontmost of p&"|windows="&count of windows of p`, escapeAppleScriptString(app)))
		out, err := cmd.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("osascript: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return map[string]any{"app": app, "state": strings.TrimSpace(string(out))}, nil
	case "linux":
		out, _ := exec.Command("wmctrl", "-l").Output()
		lo := strings.ToLower(app)
		var titles []string
		count := 0
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(strings.ToLower(line), lo) {
				count++
				if f := strings.Fields(line); len(f) >= 4 {
					titles = append(titles, strings.Join(f[3:], " "))
				}
			}
		}
		act, _ := exec.Command("xdotool", "getactivewindow", "getwindowname").Output()
		return map[string]any{"app": app, "windows": count, "titles": titles, "frontmost": strings.Contains(strings.ToLower(string(act)), lo), "active_win": strings.TrimSpace(string(act))}, nil
	case "windows":
		out, _ := exec.Command("powershell", "-NoProfile", "-Command",
			fmt.Sprintf(`$p=Get-Process -Name '*%s*' -ErrorAction SilentlyContinue|Select -First 1; if($p){$p.MainWindowTitle; [bool]$p.Responding}`, escapePSString(app))).Output()
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		title, responding := "", false
		if len(lines) >= 1 {
			title = lines[0]
		}
		if len(lines) >= 2 {
			responding = strings.TrimSpace(lines[1]) == "True"
		}
		return map[string]any{"app": app, "title": title, "responding": responding, "frontmost": title != ""}, nil
	}
	return nil, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
}

func focusApp(app string) (any, error) {
	app = strings.TrimSpace(app)
	if app == "" {
		return nil, fmt.Errorf("app is required for focus_app")
	}
	var err error
	switch runtime.GOOS {
	case "darwin":
		err = runDesktop("osascript", "-e", fmt.Sprintf(`tell application "%s" to activate`, escapeAppleScriptString(app)))
	case "linux":
		if lookPath("wmctrl") {
			err = runDesktop("wmctrl", "-a", app)
		} else {
			err = runDesktop("xdotool", "search", "--name", app, "windowactivate")
		}
	case "windows":
		err = runDesktop("powershell", "-NoProfile", "-Command", fmt.Sprintf(
			`$p=Get-Process | Where-Object { $_.MainWindowTitle -like '*%s*' -or $_.ProcessName -like '*%s*' } | Select-Object -First 1; if(-not $p){ throw 'app not found' }; Add-Type -TypeDefinition 'using System; using System.Runtime.InteropServices; public class W { [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr h); }'; [W]::SetForegroundWindow($p.MainWindowHandle)`,
			escapePSString(app), escapePSString(app)))
	default:
		return nil, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"focused": true, "app": app}, nil
}

func click(x, y int) (any, error) {
	var err error
	switch runtime.GOOS {
	case "darwin":
		if lookPath("cliclick") {
			err = runDesktop("cliclick", fmt.Sprintf("c:%d,%d", x, y))
		} else {
			script := fmt.Sprintf(`ObjC.import("CoreGraphics");
var pt = $.CGPointMake(%d, %d);
var down = $.CGEventCreateMouseEvent(null, $.kCGEventLeftMouseDown, pt, $.kCGMouseButtonLeft);
var up = $.CGEventCreateMouseEvent(null, $.kCGEventLeftMouseUp, pt, $.kCGMouseButtonLeft);
$.CGEventPost($.kCGHIDEventTap, down);
$.CGEventPost($.kCGHIDEventTap, up);`, x, y)
			err = runDesktop("osascript", "-l", "JavaScript", "-e", script)
		}
	case "linux":
		if os.Getenv("WAYLAND_DISPLAY") != "" && lookPath("ydotool") {
			err = runDesktop("ydotool", "mousemove", "--absolute", "-x", its(x), "-y", its(y))
			if err == nil {
				err = runDesktop("ydotool", "click", "0xC0")
			}
		} else {
			err = runDesktop("xdotool", "mousemove", its(x), its(y), "click", "1")
		}
	case "windows":
		err = runDesktop("powershell", "-NoProfile", "-Command", fmt.Sprintf(
			`Add-Type -AssemblyName System.Windows.Forms; [System.Windows.Forms.Cursor]::Position=New-Object Drawing.Point(%d,%d); Add-Type -MemberDefinition '[DllImport("user32.dll")]public static extern void mouse_event(int f,int x,int y,int d,int ei);' -Name W -Namespace S; [S.W]::mouse_event(2,0,0,0,0); [S.W]::mouse_event(4,0,0,0,0)`, x, y))
	default:
		return nil, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"clicked": true, "x": x, "y": y}, nil
}

func scroll(amount int) (any, error) {
	if amount == 0 {
		amount = -3
	}
	var err error
	switch runtime.GOOS {
	case "darwin":
		script := fmt.Sprintf(`ObjC.import("CoreGraphics");
var ev = $.CGEventCreateScrollWheelEvent(null, $.kCGScrollEventUnitLine, 1, %d);
$.CGEventPost($.kCGHIDEventTap, ev);`, amount)
		err = runDesktop("osascript", "-l", "JavaScript", "-e", script)
	case "linux":
		dir := "4"
		if amount < 0 {
			dir = "5"
		}
		err = runDesktop("xdotool", "click", "--repeat", its(absI(amount)), dir)
	case "windows":
		d := 120 * amount
		err = runDesktop("powershell", "-NoProfile", "-Command", fmt.Sprintf(
			`Add-Type -MemberDefinition '[DllImport("user32.dll")]public static extern void mouse_event(int f,int x,int y,int d,int ei);' -Name W -Namespace S; [S.W]::mouse_event(0x0800,0,0,%d,0)`, d))
	default:
		return nil, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"scrolled": amount}, nil
}

func drag(x, y, dx, dy int) (any, error) {
	var err error
	switch runtime.GOOS {
	case "darwin":
		if lookPath("cliclick") {
			err = runDesktop("cliclick", fmt.Sprintf("dd:%d,%d", x, y), fmt.Sprintf("du:%d,%d", x+dx, y+dy))
		} else {
			script := fmt.Sprintf(`ObjC.import("CoreGraphics");
var p0 = $.CGPointMake(%d, %d);
var p1 = $.CGPointMake(%d, %d);
$.CGEventPost($.kCGHIDEventTap, $.CGEventCreateMouseEvent(null, $.kCGEventLeftMouseDown, p0, $.kCGMouseButtonLeft));
delay(0.05);
for (var i = 1; i <= 5; i++) {
  var px = %d + (%d * i) / 5.0;
  var py = %d + (%d * i) / 5.0;
  $.CGEventPost($.kCGHIDEventTap, $.CGEventCreateMouseEvent(null, $.kCGEventLeftMouseDragged, $.CGPointMake(px, py), $.kCGMouseButtonLeft));
  delay(0.02);
}
$.CGEventPost($.kCGHIDEventTap, $.CGEventCreateMouseEvent(null, $.kCGEventLeftMouseUp, p1, $.kCGMouseButtonLeft));`,
				x, y, x+dx, y+dy, x, dx, y, dy)
			err = runDesktop("osascript", "-l", "JavaScript", "-e", script)
		}
	case "linux":
		err = runDesktop("xdotool", "mousemove", its(x), its(y), "mousedown", "1", "mousemove_relative", "--", its(dx), its(dy), "mouseup", "1")
	case "windows":
		err = runDesktop("powershell", "-NoProfile", "-Command", fmt.Sprintf(
			`Add-Type -AssemblyName System.Windows.Forms; [System.Windows.Forms.Cursor]::Position=New-Object Drawing.Point(%d,%d); Add-Type -MemberDefinition '[DllImport("user32.dll")]public static extern void mouse_event(int f,int x,int y,int d,int ei);' -Name W -Namespace S; [S.W]::mouse_event(2,0,0,0,0); [System.Windows.Forms.Cursor]::Position=New-Object Drawing.Point(%d,%d); Start-Sleep -Milliseconds 100; [S.W]::mouse_event(4,0,0,0,0)`, x, y, x+dx, y+dy))
	default:
		return nil, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"dragged": true, "x": x, "y": y, "dx": dx, "dy": dy}, nil
}

func typeTxt(text string) (any, error) {
	var err error
	switch runtime.GOOS {
	case "darwin":
		err = runDesktop("osascript", "-e", fmt.Sprintf(`tell app "System Events" to keystroke "%s"`, escapeAppleScriptString(text)))
	case "linux":
		if os.Getenv("WAYLAND_DISPLAY") != "" && lookPath("ydotool") {
			err = runDesktop("ydotool", "type", "--", text)
		} else {
			err = runDesktop("xdotool", "type", "--", text)
		}
	case "windows":
		script := fmt.Sprintf(`Add-Type -AssemblyName System.Windows.Forms; [System.Windows.Forms.SendKeys]::SendWait('%s')`, escapeWinKeys(text))
		err = runDesktop("powershell", "-NoProfile", "-Command", script)
	default:
		return nil, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"typed": text}, nil
}

func macModifierClause(mods []string) string {
	if len(mods) == 0 {
		return ""
	}
	var mapped []string
	for _, m := range mods {
		switch m {
		case "cmd", "super":
			mapped = append(mapped, "command down")
		case "ctrl":
			mapped = append(mapped, "control down")
		case "alt":
			mapped = append(mapped, "option down")
		case "shift":
			mapped = append(mapped, "shift down")
		}
	}
	if len(mapped) == 0 {
		return ""
	}
	return " using {" + strings.Join(mapped, ", ") + "}"
}

func pressK(key string) (any, error) {
	var err error
	switch runtime.GOOS {
	case "darwin":
		mods, baseKey := normalizeKeyCombo(key)
		using := macModifierClause(mods)
		if kc := macKeyCode(baseKey); kc > 0 {
			err = runDesktop("osascript", "-e", fmt.Sprintf(`tell app "System Events" to key code %d%s`, kc, using))
		} else {
			err = runDesktop("osascript", "-e", fmt.Sprintf(`tell app "System Events" to keystroke "%s"%s`, escapeAppleScriptString(baseKey), using))
		}
	case "linux":
		err = runDesktop("xdotool", "key", key)
	case "windows":
		err = runDesktop("powershell", "-NoProfile", "-Command", fmt.Sprintf(
			`Add-Type -AssemblyName System.Windows.Forms; [System.Windows.Forms.SendKeys]::SendWait('{%s}')`, escapePSString(escapeSendKeysBraces(key))))
	default:
		return nil, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"pressed": key}, nil
}

func setVal(value string) (any, error) {
	var err error
	switch runtime.GOOS {
	case "darwin":
		if err = runDesktop("osascript", "-e", fmt.Sprintf(`set the clipboard to "%s"`, escapeAppleScriptString(value))); err == nil {
			err = runDesktop("osascript", "-e", `tell app "System Events" to keystroke "v" using command down`)
		}
	case "linux":
		err = runDesktop("xdotool", "type", "--", value)
	case "windows":
		if err = runDesktop("powershell", "-NoProfile", "-Command",
			fmt.Sprintf(`[System.Windows.Forms.Clipboard]::SetText('%s')`, escapeWinKeys(value))); err == nil {
			err = runDesktop("powershell", "-NoProfile", "-Command",
				`Add-Type -AssemblyName System.Windows.Forms; [System.Windows.Forms.SendKeys]::SendWait('^v')`)
		}
	default:
		return nil, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"set": value, "method": "clipboard+paste"}, nil
}

func rightClick(x, y int) (any, error) {
	var err error
	switch runtime.GOOS {
	case "darwin":
		if lookPath("cliclick") {
			err = runDesktop("cliclick", fmt.Sprintf("rc:%d,%d", x, y))
		} else {
			script := fmt.Sprintf(`ObjC.import("CoreGraphics");
var pt = $.CGPointMake(%d, %d);
$.CGEventPost($.kCGHIDEventTap, $.CGEventCreateMouseEvent(null, $.kCGEventRightMouseDown, pt, $.kCGMouseButtonRight));
$.CGEventPost($.kCGHIDEventTap, $.CGEventCreateMouseEvent(null, $.kCGEventRightMouseUp, pt, $.kCGMouseButtonRight));`, x, y)
			err = runDesktop("osascript", "-l", "JavaScript", "-e", script)
		}
	case "linux":
		err = runDesktop("xdotool", "mousemove", its(x), its(y), "click", "3")
	case "windows":
		err = runDesktop("powershell", "-NoProfile", "-Command", fmt.Sprintf(
			`Add-Type -AssemblyName System.Windows.Forms; [System.Windows.Forms.Cursor]::Position=New-Object Drawing.Point(%d,%d); Add-Type -MemberDefinition '[DllImport("user32.dll")]public static extern void mouse_event(int f,int x,int y,int d,int ei);' -Name W -Namespace S; [S.W]::mouse_event(8,0,0,0,0); [S.W]::mouse_event(16,0,0,0,0)`, x, y))
	default:
		return nil, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"right_clicked": true, "x": x, "y": y}, nil
}

func inspectUI(app string, maxElements int, frame *computerFrame) (any, error) {
	if maxElements <= 0 {
		maxElements = 60
	}
	if maxElements > 150 {
		maxElements = 150
	}
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("inspect_ui is currently supported on macOS only (use screenshot on %s)", runtime.GOOS)
	}
	scaleX, scaleY := 1.0, 1.0
	if frame != nil && frame.ScaleX > 0 && frame.ScaleY > 0 {
		scaleX, scaleY = frame.ScaleX, frame.ScaleY
	}
	appTarget := "first application process whose frontmost is true"
	if strings.TrimSpace(app) != "" {
		appTarget = fmt.Sprintf(`first application process whose name is "%s"`, escapeAppleScriptString(strings.TrimSpace(app)))
	}
	script := fmt.Sprintf(`tell application "System Events"
	set p to %s
	set appName to name of p
	set outLines to {appName}
	if (count of windows of p) > 0 then
		set w to front window of p
		set elems to entire contents of w
		set n to 0
		repeat with e in elems
			if n >= %d then exit repeat
			try
				set r to role of e
				set t to ""
				try
					set t to title of e as text
				end try
				if t is "" then
					try
						set t to name of e as text
					end try
				end if
				if t is "" then
					try
						set t to description of e as text
					end try
				end if
				if t is not "" then
					set pos to position of e
					set sz to size of e
					set end of outLines to (r & tab & t & tab & (item 1 of pos) & "," & (item 2 of pos) & "," & (item 1 of sz) & "," & (item 2 of sz))
					set n to n + 1
				end if
			end try
		end repeat
	end if
	set AppleScript's text item delimiters to linefeed
	return outLines as text
end tell`, appTarget, maxElements)
	out, err := exec.Command("osascript", "-e", script).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("inspect_ui: %w: %s", err, strings.TrimSpace(string(out)))
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 {
		return map[string]any{"app": app, "elements": []any{}}, nil
	}
	resolvedApp := strings.TrimSpace(lines[0])
	elements := make([]map[string]any, 0, len(lines)-1)
	for _, line := range lines[1:] {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		nums := strings.Split(parts[2], ",")
		if len(nums) != 4 {
			continue
		}
		x, _ := strconv.Atoi(strings.TrimSpace(nums[0]))
		y, _ := strconv.Atoi(strings.TrimSpace(nums[1]))
		w, _ := strconv.Atoi(strings.TrimSpace(nums[2]))
		h, _ := strconv.Atoi(strings.TrimSpace(nums[3]))
		cx := int(math.Round((float64(x) + float64(w)/2.0) * scaleX))
		cy := int(math.Round((float64(y) + float64(h)/2.0) * scaleY))
		elements = append(elements, map[string]any{
			"role":     parts[0],
			"label":    parts[1],
			"center_x": cx,
			"center_y": cy,
			"bounds":   map[string]int{"x": x, "y": y, "w": w, "h": h},
		})
	}
	return map[string]any{
		"app":      resolvedApp,
		"count":    len(elements),
		"scale_x":  scaleX,
		"scale_y":  scaleY,
		"elements": elements,
	}, nil
}

func absI(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
func its(n int) string { return fmt.Sprintf("%d", n) }

func macKeyCode(key string) int {
	codes := map[string]int{
		"return": 36, "enter": 76, "tab": 48, "space": 49, "delete": 51, "escape": 53,
		"command": 55, "shift": 56, "option": 58, "control": 59,
		"right": 124, "left": 123, "down": 125, "up": 126,
		"f1": 122, "f2": 120, "f3": 99, "f4": 118, "f5": 96, "f6": 97, "f7": 98, "f8": 100,
		"f9": 101, "f10": 109, "f11": 103, "f12": 111, "home": 115, "end": 119,
		"page up": 116, "page down": 121,
	}
	return codes[strings.ToLower(key)]
}

func escapeWinKeys(s string) string {
	s = strings.ReplaceAll(s, "'", "''")
	s = strings.ReplaceAll(s, "+", "{+}")
	s = strings.ReplaceAll(s, "^", "{^}")
	s = strings.ReplaceAll(s, "%", "{%}")
	s = strings.ReplaceAll(s, "~", "{~}")
	s = strings.ReplaceAll(s, "(", "{(}")
	s = strings.ReplaceAll(s, ")", "{)}")
	return s
}

// escapeAppleScriptString escapes a Go string for safe embedding inside a
// double-quoted AppleScript string literal (e.g. `keystroke "%s"`). Backslash
// MUST be escaped before the quote character, otherwise an attacker-supplied
// backslash immediately before a quote can neutralize the quote escaping and
// break out of the string literal to inject arbitrary AppleScript/shell
// commands.
func escapeAppleScriptString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", "\\n")
	s = strings.ReplaceAll(s, "\r", "\\r")
	return s
}

// escapePSString escapes a Go string for safe embedding inside a
// single-quoted PowerShell string literal ('...'). In PowerShell, a literal
// single quote inside a single-quoted string is escaped by doubling it.
func escapePSString(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// escapeSendKeysBraces escapes literal { and } characters for the Windows
// SendKeys mini-language, where braces normally introduce a special key
// name (e.g. {ENTER}). Without this, an attacker-supplied key value
// containing braces could close the outer {%s} early and inject additional
// SendKeys key sequences.
func escapeSendKeysBraces(s string) string {
	s = strings.ReplaceAll(s, "{", "{{}")
	s = strings.ReplaceAll(s, "}", "{}}")
	return s
}
