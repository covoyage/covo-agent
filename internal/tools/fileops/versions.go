package fileops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type FileVersion struct {
	Exists bool
	Size   int64
	Digest [sha256.Size]byte
}

func BytesVersion(data []byte) FileVersion {
	return FileVersion{Exists: true, Size: int64(len(data)), Digest: sha256.Sum256(data)}
}

func ResolveFilePath(path, cwd string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if path == "~" {
				path = home
			} else {
				path = filepath.Join(home, path[2:])
			}
		}
	}
	return resolveReadPath(path, cwd)
}
func CanonicalFilePath(path, cwd string) string { return getFileMutexKey(ResolveFilePath(path, cwd)) }

func CurrentFileVersion(path string) (FileVersion, error) {
	return currentFileVersion(path, nil)
}

func currentFileVersion(path string, capture io.Writer) (FileVersion, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return FileVersion{}, nil
	}
	if err != nil {
		return FileVersion{}, err
	}
	if !info.Mode().IsRegular() {
		return FileVersion{}, fmt.Errorf("versioned mutation requires a local regular file: %s", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return FileVersion{}, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return FileVersion{}, fmt.Errorf("cannot fingerprint regular file %s: %v", path, err)
	}
	hash := sha256.New()
	var source io.Reader = file
	if capture != nil {
		source = io.TeeReader(file, capture)
	}
	size, err := io.Copy(hash, source)
	if err != nil {
		return FileVersion{}, err
	}
	after, err := file.Stat()
	if err != nil {
		return FileVersion{}, err
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || size != after.Size() {
		return FileVersion{}, fmt.Errorf("file changed while fingerprinting; read again: %s", path)
	}
	version := FileVersion{Exists: true, Size: size}
	copy(version.Digest[:], hash.Sum(nil))
	return version, nil
}

type VersionGuard interface {
	Check(string, FileVersion) error
	Commit(string, FileVersion)
	Invalidate([]string)
}
type VersionGuardSource interface {
	PinVersionGuard() (VersionGuard, func(), error)
}
type versionGuardKey struct{}

func WithVersionGuard(ctx context.Context, guard VersionGuard) context.Context {
	return context.WithValue(ctx, versionGuardKey{}, guard)
}
func guardFromContext(ctx context.Context) VersionGuard {
	guard, _ := ctx.Value(versionGuardKey{}).(VersionGuard)
	return guard
}

func CheckFileVersion(ctx context.Context, path string, version FileVersion) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if guard := guardFromContext(ctx); guard != nil {
		return guard.Check(path, version)
	}
	return nil
}
func CommitFileVersion(ctx context.Context, path string, version FileVersion) {
	if guard := guardFromContext(ctx); guard != nil {
		guard.Commit(path, version)
	}
}
func InvalidateFileVersions(ctx context.Context, paths []string) {
	if guard := guardFromContext(ctx); guard != nil {
		guard.Invalidate(paths)
	}
}
func CheckCurrentFileVersion(ctx context.Context, path string) (FileVersion, error) {
	version, _, err := checkCurrentFileSnapshot(ctx, path, false)
	return version, err
}

func checkCurrentFileSnapshot(ctx context.Context, path string, capture bool) (FileVersion, []byte, error) {
	if err := ctx.Err(); err != nil {
		return FileVersion{}, nil, err
	}
	if guard, ok := guardFromContext(ctx).(interface{ ValidatePath(string) error }); ok {
		if err := guard.ValidatePath(path); err != nil {
			return FileVersion{}, nil, err
		}
	}
	var content bytes.Buffer
	var destination io.Writer
	if capture {
		destination = &content
	}
	version, err := currentFileVersion(path, destination)
	if err != nil {
		InvalidateFileVersions(ctx, []string{path})
		return version, nil, err
	}
	if scope := mutationApprovalFromContext(ctx); scope != nil {
		if _, found := scope.expected[path]; !found {
			scope.expected[path] = version
		}
	}
	return version, content.Bytes(), CheckFileVersion(ctx, path, version)
}

// Called inside the same locks used by the native SDK mutating tool.
func RunVersionedSDKMutation(ctx context.Context, name string, args json.RawMessage, paths []string, run func() (any, error)) (any, error) {
	if guardFromContext(ctx) == nil {
		return run()
	}
	if name == "move" && len(paths) == 2 {
		if CanonicalFilePath(paths[0], "") == CanonicalFilePath(paths[1], "") {
			return nil, fmt.Errorf("cannot move a file to itself")
		}
		source, sourceErr := os.Stat(paths[0])
		destination, destErr := os.Stat(paths[1])
		if sourceErr == nil && destErr == nil && os.SameFile(source, destination) {
			return nil, fmt.Errorf("move source and destination refer to the same file")
		}
	}
	before := make([]FileVersion, len(paths))
	snapshots := make([][]byte, len(paths))
	for i, path := range paths {
		if name == "move" || name == "delete" || name == "delete_file" {
			info, err := os.Lstat(path)
			if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
			if err == nil && info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("versioned move/delete refuses symbolic-link paths: %s", path)
			}
		}
		version, content, err := checkCurrentFileSnapshot(ctx, path, (diffCollector(ctx) != nil || mutationApprovalFromContext(ctx) != nil) && isSnapshotMutation(name))
		if err != nil {
			return nil, err
		}
		before[i] = version
		snapshots[i] = content
	}
	if isSnapshotMutation(name) {
		previewCtx, preview := newMutationPreview(ctx)
		switch name {
		case "write", "write_file":
			var input struct {
				Content string `json:"content"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return nil, err
			}
			if len(paths) == 1 {
				recordFileDiff(previewCtx, paths[0], snapshots[0], before[0].Exists, []byte(input.Content), true)
			}
		case "move":
			if len(paths) == 2 {
				recordFileDiff(previewCtx, paths[0], snapshots[0], before[0].Exists, nil, false)
				recordFileDiff(previewCtx, paths[1], snapshots[1], before[1].Exists, snapshots[0], true)
			}
		case "delete", "delete_file":
			for i, path := range paths {
				recordFileDiff(previewCtx, path, snapshots[i], before[i].Exists, nil, false)
			}
		}
		if err := approveMutation(ctx, preview); err != nil {
			return nil, err
		}
	}
	result, err := run()
	if err != nil {
		if MutationNotStarted(err) {
			return result, err
		}
		InvalidateFileVersions(ctx, paths)
		return result, fmt.Errorf("file mutation failed; effects may be incomplete; reread affected paths before retrying: %w", err)
	}
	switch name {
	case "write", "write_file":
		var input struct {
			Content string `json:"content"`
		}
		if err := json.Unmarshal(args, &input); err != nil {
			InvalidateFileVersions(ctx, paths)
			return nil, err
		}
		if len(paths) == 1 {
			CommitFileVersion(ctx, paths[0], BytesVersion([]byte(input.Content)))
			recordFileDiff(ctx, paths[0], snapshots[0], before[0].Exists, []byte(input.Content), true)
		}
	case "move":
		if len(paths) == 2 {
			CommitFileVersion(ctx, paths[0], FileVersion{})
			CommitFileVersion(ctx, paths[1], before[0])
			recordFileDiff(ctx, paths[0], snapshots[0], before[0].Exists, nil, false)
			recordFileDiff(ctx, paths[1], snapshots[1], before[1].Exists, snapshots[0], true)
		}
	case "delete", "delete_file":
		for i, path := range paths {
			CommitFileVersion(ctx, path, FileVersion{})
			recordFileDiff(ctx, path, snapshots[i], before[i].Exists, nil, false)
		}
	}
	return result, nil
}
