package codemode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/outputcapture"
)

func TestExecuteOutputCapsContinueIPC(t *testing.T) {
	calls := 0
	executor := func(context.Context, string, json.RawMessage) (any, error) {
		calls++
		return "pong", nil
	}
	code := `
fmt.Println("OUTHEAD")
block := make([]byte, 4096)
for i := range block { block[i] = 'x' }
for i := 0; i < 64; i++ { os.Stdout.Write(block) }
fmt.Println("OUTTAIL")
fmt.Fprintln(os.Stderr, "ERRHEAD")
for i := 0; i < 64; i++ { os.Stderr.Write(block) }
fmt.Fprintln(os.Stderr, "\nERRTAIL")
result, err := ToolCallStr("ping", map[string]any{})
if err != nil { panic(err) }
fmt.Println("IPC:"+result)
`
	result, err := Execute(context.Background(), nil, code, executor, 30*time.Second, 1)
	if err != nil {
		t.Fatal(err)
	}
	wantStdout := int64(len("OUTHEAD\n") + 64*4096 + len("OUTTAIL\nIPC:pong\n"))
	wantStderr := int64(len("ERRHEAD\n") + 64*4096 + len("\nERRTAIL\n"))
	if calls != 1 || result.ExitCode != 0 || !result.Truncated || !result.OutputComplete || result.OutputDrainTimedOut ||
		result.StdoutBytes != wantStdout || result.StderrBytes != wantStderr ||
		result.RetainedBytes != 2*maxOutputBytes ||
		result.OutputBytes != int64(result.RetainedBytes)+result.OmittedBytes {
		t.Fatalf("capture/protocol accounting incorrect: %+v calls=%d", result, calls)
	}
	for _, marker := range []string{"OUTHEAD", "OUTTAIL", "IPC:pong", "ERRHEAD", "ERRTAIL", "omitted"} {
		if !strings.Contains(result.Output, marker) {
			t.Fatalf("missing retained marker %q", marker)
		}
	}
}

func TestPumpHugeDiagnosticLinesPreserveFollowingControlRequest(t *testing.T) {
	for _, size := range []int{maxOutputBytes, maxOutputBytes + 1, 4 * maxOutputBytes} {
		input := strings.Repeat("d", size) + "\n" + `{"tool":"ping","args":{}}` + "\n"
		diagnostics := outputcapture.New(100)
		var output bytes.Buffer
		calls := 0
		err := pumpToolCalls(context.Background(), strings.NewReader(input), &output, diagnostics,
			func(context.Context, string, json.RawMessage) (any, error) { calls++; return "pong", nil }, 1)
		if err != nil || calls != 1 || !strings.Contains(output.String(), "pong") ||
			diagnostics.Snapshot(100).TotalBytes != int64(size+1) {
			t.Fatalf("size=%d calls=%d err=%v output=%q", size, calls, err, output.String())
		}
	}
}

type failedResponseWriter struct{}

func (failedResponseWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestPumpProtocolFailuresAndResponseLimit(t *testing.T) {
	request := `{"tool":"ping","args":{}}` + "\n"
	err := pumpToolCalls(context.Background(), strings.NewReader(request), failedResponseWriter{}, outputcapture.New(100),
		func(context.Context, string, json.RawMessage) (any, error) { return "pong", nil }, 1)
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("protocol response failure hidden: %v", err)
	}
	oversized := `{"tool":"ping","args":{"text":"` + strings.Repeat("x", maxOutputBytes) + `"}}` + "\n"
	err = pumpToolCalls(context.Background(), strings.NewReader(oversized), io.Discard, outputcapture.New(100),
		func(context.Context, string, json.RawMessage) (any, error) {
			t.Error("oversized request executed")
			return nil, nil
		}, 1)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized IPC frame accepted: %v", err)
	}
	var response bytes.Buffer
	if err := writeResponse(&response, ToolCallResponse{Result: json.RawMessage(`"` + strings.Repeat("x", maxToolResponseBytes) + `"`)}); err != nil {
		t.Fatal(err)
	}
	if response.Len() > maxToolResponseBytes || !strings.Contains(response.String(), `"error"`) {
		t.Fatal("IPC response cap did not produce an explicit bounded error")
	}
}

func TestExecuteCancellationDuringToolCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	executor := func(callCtx context.Context, _ string, _ json.RawMessage) (any, error) {
		cancel()
		<-callCtx.Done()
		return nil, callCtx.Err()
	}
	result, err := Execute(ctx, nil, `fmt.Println("started"); ToolCall("wait", map[string]any{})`, executor, 30*time.Second, 1)
	if !errors.Is(err, context.Canceled) || result == nil || result.TimedOut || !strings.Contains(result.Output, "started") {
		t.Fatalf("cancellation lost or output discarded: result=%+v err=%v", result, err)
	}
}

func TestExecuteInheritedOutputPipeReportsIncompleteCapture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX inherited-pipe fixture")
	}
	file := t.TempDir() + "/child.pid"
	t.Setenv("COVO_CODEMODE_PIPE_CHILD_PID", file)
	t.Cleanup(func() {
		data, err := os.ReadFile(file)
		if err == nil {
			pid, parseErr := strconv.Atoi(string(data))
			if parseErr == nil {
				process, findErr := os.FindProcess(pid)
				if findErr == nil {
					_ = process.Kill()
				}
			}
		}
	})
	code := `
child, err := os.StartProcess("/bin/sh", []string{"sh", "-c", "exec sleep 10"}, &os.ProcAttr{
	Env: os.Environ(), Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
})
if err != nil { panic(err) }
if err := os.WriteFile(os.Getenv("COVO_CODEMODE_PIPE_CHILD_PID"), []byte(fmt.Sprint(child.Pid)), 0600); err != nil { panic(err) }
fmt.Println("ROOT_DONE")
`
	start := time.Now()
	result, err := Execute(context.Background(), nil, code, nil, 30*time.Second, 1)
	if err != nil || result.ExitCode != 0 || !result.OutputDrainTimedOut || result.OutputComplete ||
		!strings.Contains(result.Output, "ROOT_DONE") || time.Since(start) > 8*time.Second {
		t.Fatalf("inherited pipe prevented bounded completion: %+v err=%v", result, err)
	}
}
