package fileops

import (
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
	size, err := io.Copy(hash, file)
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
	if err := ctx.Err(); err != nil {
		return FileVersion{}, err
	}
	if guard, ok := guardFromContext(ctx).(interface{ ValidatePath(string) error }); ok {
		if err := guard.ValidatePath(path); err != nil {
			return FileVersion{}, err
		}
	}
	version, err := CurrentFileVersion(path)
	if err != nil {
		InvalidateFileVersions(ctx, []string{path})
		return version, err
	}
	return version, CheckFileVersion(ctx, path, version)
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
		version, err := CheckCurrentFileVersion(ctx, path)
		if err != nil {
			return nil, err
		}
		before[i] = version
	}
	result, err := run()
	if err != nil {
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
		}
	case "move":
		if len(paths) == 2 {
			CommitFileVersion(ctx, paths[0], FileVersion{})
			CommitFileVersion(ctx, paths[1], before[0])
		}
	case "delete", "delete_file":
		for _, path := range paths {
			CommitFileVersion(ctx, path, FileVersion{})
		}
	}
	return result, nil
}
