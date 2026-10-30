package codemode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/covoyage/covo-agent/internal/outputcapture"
)

const maxToolResponseBytes = 1024*1024 - 1

func pumpToolCalls(ctx context.Context, input io.Reader, output io.Writer, diagnostics *outputcapture.Buffer, executor ToolExecutor, maxCalls int) error {
	reader, ok := input.(*bufio.Reader)
	if !ok {
		reader = bufio.NewReaderSize(input, 4096)
	}
	frame := make([]byte, 0, maxOutputBytes+1)
	overflow, jsonFrame := false, false
	calls := 0
	for {
		chunk, readErr := reader.ReadSlice('\n')
		if !overflow && len(frame)+len(chunk) <= maxOutputBytes+1 {
			frame = append(frame, chunk...)
		} else {
			if !overflow {
				jsonFrame = bytes.HasPrefix(bytes.TrimSpace(frame), []byte("{"))
				diagnostics.Write(frame)
				frame = frame[:0]
				overflow = true
			}
			diagnostics.Write(chunk)
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if overflow {
			if jsonFrame {
				return fmt.Errorf("run_code JSON stderr/IPC frame exceeds %d bytes", maxOutputBytes)
			}
		} else if len(frame) > 0 {
			line := bytes.TrimSuffix(frame, []byte{'\n'})
			var request ToolCallRequest
			if len(line) > maxOutputBytes {
				diagnostics.Write(frame)
				if bytes.HasPrefix(bytes.TrimSpace(line), []byte("{")) {
					return fmt.Errorf("run_code JSON stderr/IPC frame exceeds %d bytes", maxOutputBytes)
				}
			} else if err := json.Unmarshal(line, &request); err != nil || request.Tool == "" {
				diagnostics.Write(frame)
			} else if ctx.Err() == nil {
				response := ToolCallResponse{}
				switch {
				case calls >= maxCalls:
					response.Error = fmt.Sprintf("tool call limit exceeded (%d); terminate the program", maxCalls)
				case executor == nil:
					response.Error = "tool executor is unavailable"
				default:
					calls++
					result, err := executeToolCall(ctx, executor, request.Tool, request.Args)
					if ctx.Err() != nil {
						return fmt.Errorf("run_code tool call interrupted: %w", ctx.Err())
					}
					if err != nil {
						response.Error = err.Error()
					} else if text, ok := result.(string); ok && len(text) > maxToolResponseBytes {
						response.Error = "tool result exceeds run_code IPC response limit"
					} else {
						response.Result, err = json.Marshal(result)
						if err != nil {
							response.Error = fmt.Sprintf("marshal result: %v", err)
						}
					}
				}
				if ctx.Err() == nil {
					if err := writeResponse(output, response); err != nil && ctx.Err() == nil {
						return err
					}
				}
			} else {
				return fmt.Errorf("run_code tool request not admitted: %w", ctx.Err())
			}
		}
		frame = frame[:0]
		overflow, jsonFrame = false, false
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

// One nested call is in flight at a time. Context-unaware host code cannot be
// forcibly stopped, but must not keep the owned output pump waiting after exit.
func executeToolCall(ctx context.Context, executor ToolExecutor, name string, args json.RawMessage) (any, error) {
	type outcome struct {
		result any
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- outcome{err: fmt.Errorf("run_code nested tool panicked")}
			}
		}()
		result, err := executor(ctx, name, args)
		done <- outcome{result, err}
	}()
	select {
	case result := <-done:
		return result.result, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func writeResponse(writer io.Writer, response ToolCallResponse) error {
	if len(response.Error) > maxToolResponseBytes {
		response = ToolCallResponse{Error: "tool error exceeds run_code IPC response limit"}
	}
	data, err := json.Marshal(response)
	if err != nil {
		return fmt.Errorf("encode tool response: %w", err)
	}
	if len(data) > maxToolResponseBytes {
		data = []byte(`{"error":"tool result exceeds run_code IPC response limit"}`)
	}
	data = append(data, '\n')
	n, err := writer.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("write tool response: %w", err)
	}
	return nil
}
