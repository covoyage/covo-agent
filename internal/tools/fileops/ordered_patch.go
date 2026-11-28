package fileops

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/covoyage/covonaut/tools"
)

type patchOutcome struct {
	Index       int         `json:"index"`
	Operation   patchOpType `json:"operation"`
	Path        string      `json:"path"`
	Destination string      `json:"destination,omitempty"`
	Status      string      `json:"status"`
	Error       string      `json:"error,omitempty"`
}
type patchReport struct {
	Status        string         `json:"status"`
	Phase         string         `json:"phase"`
	Outcomes      []patchOutcome `json:"outcomes"`
	FilesModified []string       `json:"files_modified"`
	FilesCreated  []string       `json:"files_created"`
	FilesDeleted  []string       `json:"files_deleted"`
}
type patchReportError struct {
	report *patchReport
	cause  error
}

func (e *patchReportError) Error() string {
	data, err := json.Marshal(e.report)
	if err != nil {
		return fmt.Sprintf("patch report encoding failed: %v; original failure: %v", err, e.cause)
	}
	return "patch failed; reread affected files before retrying; " + string(data)
}
func (e *patchReportError) Unwrap() error          { return e.cause }
func (e *patchReportError) ToolFailureResult() any { return e.report }

type plannedPatchOp struct {
	op                        patchOp
	path, destination         string
	before, after, destBefore FileVersion
	content                   []byte
	beforeContent             []byte
}
type simulatedPatchFile struct {
	version FileVersion
	content []byte
}

func newPatchReport(ops []patchOp) *patchReport {
	report := &patchReport{Status: "failed", Phase: "preflight", FilesModified: []string{}, FilesCreated: []string{}, FilesDeleted: []string{}}
	for i, op := range ops {
		report.Outcomes = append(report.Outcomes, patchOutcome{Index: i, Operation: op.op, Path: op.filePath, Destination: op.newPath, Status: "skipped"})
	}
	return report
}

func preparePatch(ctx context.Context, ops []patchOp, workspace string) ([]plannedPatchOp, int, error) {
	states := map[string]simulatedPatchFile{}
	load := func(path string) (simulatedPatchFile, error) {
		key := CanonicalFilePath(path, workspace)
		if state, ok := states[key]; ok {
			return state, nil
		}
		version, err := CheckCurrentFileVersion(ctx, path)
		if err != nil {
			return simulatedPatchFile{}, err
		}
		state := simulatedPatchFile{version: version}
		if version.Exists {
			state.content, err = os.ReadFile(path)
			if err != nil {
				return state, err
			}
			if BytesVersion(state.content) != version {
				return state, fmt.Errorf("file changed during patch preflight: %s", path)
			}
		}
		states[key] = state
		return state, nil
	}
	var plan []plannedPatchOp
	for i, op := range ops {
		if err := ctx.Err(); err != nil {
			return nil, i, err
		}
		path := resolvePatchPath(op.filePath, workspace)
		destination := ""
		if op.op == patchMove {
			destination = resolvePatchPath(op.newPath, workspace)
		}
		if op.op == patchMove || op.op == patchDelete {
			for _, target := range []string{path, destination} {
				if target == "" {
					continue
				}
				info, err := os.Lstat(target)
				if err != nil && !os.IsNotExist(err) {
					return nil, i, err
				}
				if err == nil && info.Mode()&os.ModeSymlink != 0 {
					return nil, i, fmt.Errorf("patch move/delete refuses symbolic-link paths: %s", target)
				}
			}
		}
		before, err := load(path)
		if err != nil {
			return nil, i, err
		}
		entry := plannedPatchOp{op: op, path: path, destination: destination, before: before.version, beforeContent: before.content}
		switch op.op {
		case patchAdd:
			entry.content = []byte(extractAddContent(op.hunks))
			entry.after = BytesVersion(entry.content)
		case patchUpdate:
			if !before.version.Exists {
				return nil, i, fmt.Errorf("file not found for update: %s", path)
			}
			if strings.ContainsRune(string(before.content), 0) {
				return nil, i, fmt.Errorf("cannot patch binary file: %s", path)
			}
			text, err := updatedPatchText(string(before.content), op)
			if err != nil {
				return nil, i, err
			}
			entry.content = []byte(text)
			entry.after = BytesVersion(entry.content)
		case patchDelete:
			if !before.version.Exists {
				return nil, i, fmt.Errorf("file not found for deletion: %s", path)
			}
		case patchMove:
			if !before.version.Exists {
				return nil, i, fmt.Errorf("file not found for move: %s", path)
			}
			if CanonicalFilePath(path, workspace) == CanonicalFilePath(destination, workspace) {
				return nil, i, fmt.Errorf("cannot move a file to itself")
			}
			dest, err := load(destination)
			if err != nil {
				return nil, i, err
			}
			if dest.version.Exists {
				return nil, i, fmt.Errorf("destination already exists: %s", destination)
			}
			entry.destBefore = dest.version
			states[CanonicalFilePath(destination, workspace)] = before
		}
		states[CanonicalFilePath(path, workspace)] = simulatedPatchFile{version: entry.after, content: entry.content}
		plan = append(plan, entry)
	}
	return plan, 0, nil
}

func updatedPatchText(text string, op patchOp) (string, error) {
	for _, hunk := range op.hunks {
		var search, replacement []string
		for _, line := range hunk.lines {
			if line.prefix != "+" {
				search = append(search, line.content)
			}
			if line.prefix != "-" {
				replacement = append(replacement, line.content)
			}
		}
		insert := strings.Join(replacement, "\n")
		if len(search) > 0 {
			var found bool
			text, found = applyHunk(text, strings.Join(search, "\n"), insert, hunk.contextHint)
			if !found {
				return "", fmt.Errorf("hunk not found in %s", op.filePath)
			}
		} else if hunk.contextHint != "" && strings.Contains(text, hunk.contextHint) {
			start := strings.Index(text, hunk.contextHint)
			if eol := strings.Index(text[start:], "\n"); eol >= 0 {
				pos := start + eol + 1
				text = text[:pos] + insert + "\n" + text[pos:]
			} else {
				text += "\n" + insert
			}
		} else {
			text = strings.TrimRight(text, "\n") + "\n" + insert + "\n"
		}
	}
	return text, nil
}

func mutatePatchFile(entry plannedPatchOp) error {
	switch entry.op.op {
	case patchAdd, patchUpdate:
		if err := os.MkdirAll(filepath.Dir(entry.path), 0755); err != nil {
			return err
		}
		return os.WriteFile(entry.path, entry.content, 0644)
	case patchDelete:
		return tools.TrashPath(entry.path)
	case patchMove:
		if err := os.MkdirAll(filepath.Dir(entry.destination), 0755); err != nil {
			return err
		}
		return os.Rename(entry.path, entry.destination)
	}
	return fmt.Errorf("unknown patch operation %q", entry.op.op)
}

func executePatchPlan(ctx context.Context, report *patchReport, plan []plannedPatchOp, mutate func(plannedPatchOp) error) error {
	report.Phase = "commit"
	for i, entry := range plan {
		paths := []string{entry.path}
		if entry.destination != "" {
			paths = append(paths, entry.destination)
		}
		started := false
		err := func() error {
			for j, path := range paths {
				version, err := CheckCurrentFileVersion(ctx, path)
				if err != nil {
					return err
				}
				expected := entry.before
				if j == 1 {
					expected = entry.destBefore
				}
				if version != expected {
					return fmt.Errorf("file changed after preflight: %s", path)
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			started = true
			return mutate(entry)
		}()
		if err != nil {
			outcome := &report.Outcomes[i]
			outcome.Status = "failed"
			if started {
				outcome.Status = "unknown"
				omitFileDiffs(ctx, paths)
			}
			outcome.Error = err.Error()
			InvalidateFileVersions(ctx, paths)
			if i > 0 {
				report.Status = "partial"
			}
			return &patchReportError{report: report, cause: err}
		}
		report.Outcomes[i].Status = "completed"
		CommitFileVersion(ctx, entry.path, entry.after)
		if entry.op.op == patchMove {
			recordFileDiff(ctx, entry.path, entry.beforeContent, true, nil, false)
			recordFileDiff(ctx, entry.destination, nil, false, entry.beforeContent, true)
		} else {
			recordFileDiff(ctx, entry.path, entry.beforeContent, entry.before.Exists, entry.content, entry.after.Exists)
		}
		switch entry.op.op {
		case patchAdd:
			if entry.before.Exists {
				report.FilesModified = append(report.FilesModified, entry.op.filePath)
			} else {
				report.FilesCreated = append(report.FilesCreated, entry.op.filePath)
			}
			notifyAfterWrite(entry.path, "apply_patch", "")
		case patchUpdate:
			report.FilesModified = append(report.FilesModified, entry.op.filePath)
			notifyAfterWrite(entry.path, "apply_patch", "")
		case patchDelete:
			report.FilesDeleted = append(report.FilesDeleted, entry.op.filePath)
		case patchMove:
			CommitFileVersion(ctx, entry.destination, entry.before)
			report.FilesDeleted = append(report.FilesDeleted, entry.op.filePath)
			report.FilesCreated = append(report.FilesCreated, entry.op.newPath)
			notifyAfterWrite(entry.destination, "apply_patch", "")
		}
	}
	report.Status = "ok"
	return nil
}

func applyVersionedPatch(ctx context.Context, ops []patchOp, workspace string) (any, error) {
	report := newPatchReport(ops)
	var paths []string
	for _, op := range ops {
		paths = append(paths, resolvePatchPath(op.filePath, workspace))
		if op.op == patchMove {
			paths = append(paths, resolvePatchPath(op.newPath, workspace))
		}
	}
	err := WithFileMutationLocks(paths, func() error {
		plan, index, err := preparePatch(ctx, ops, workspace)
		if err != nil {
			report.Outcomes[index].Status = "failed"
			report.Outcomes[index].Error = "no files modified: " + err.Error()
			return &patchReportError{report: report, cause: err}
		}
		previewCtx, preview := newMutationPreview(ctx)
		for _, entry := range plan {
			if entry.op.op == patchMove {
				recordFileDiff(previewCtx, entry.path, entry.beforeContent, true, nil, false)
				recordFileDiff(previewCtx, entry.destination, nil, false, entry.beforeContent, true)
			} else {
				recordFileDiff(previewCtx, entry.path, entry.beforeContent, entry.before.Exists, entry.content, entry.after.Exists)
			}
		}
		if err := approveMutation(ctx, preview); err != nil {
			report.Phase = "approval"
			return &patchReportError{report: report, cause: err}
		}
		return executePatchPlan(ctx, report, plan, mutatePatchFile)
	})
	return report, err
}
