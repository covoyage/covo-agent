package panels

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/covoyage/covonaut/tui/core"
)

func TestBuildFileTreeNestedPathsAndRootFile(t *testing.T) {
	entries := []FileChange{
		{Path: "src/main.go", Action: "modified", Tool: "edit"},
		{Path: "src/lib/helper.go", Action: "created", Tool: "write_file"},
		{Path: "README.md", Action: "modified", Tool: "edit"},
	}

	roots := buildFileTree(entries, "")
	if len(roots) != 2 {
		t.Fatalf("root count = %d, want 2", len(roots))
	}
	if roots[0].Path != "src" || !roots[0].IsDir {
		t.Fatalf("roots[0] = %s (dir=%v), want src dir", roots[0].Path, roots[0].IsDir)
	}
	if roots[1].Path != "README.md" || roots[1].IsDir {
		t.Fatalf("roots[1] = %s (dir=%v), want README.md file", roots[1].Path, roots[1].IsDir)
	}

	src := roots[0]
	if len(src.Children) != 2 {
		t.Fatalf("src child count = %d, want 2", len(src.Children))
	}
	if src.Children[0].Path != "src/lib" || !src.Children[0].IsDir {
		t.Fatalf("src first child = %s (dir=%v), want src/lib dir", src.Children[0].Path, src.Children[0].IsDir)
	}
	if src.Children[1].Path != "src/main.go" || src.Children[1].IsDir {
		t.Fatalf("src second child = %s (dir=%v), want src/main.go file", src.Children[1].Path, src.Children[1].IsDir)
	}
}

func TestBuildFileTreeRelativePathAgainstWorkingDir(t *testing.T) {
	workingDir := filepath.Clean("/repo")
	entries := []FileChange{
		{Path: filepath.Join(workingDir, "dir", "a.go"), Action: "modified", Tool: "edit"},
		{Path: filepath.Join(workingDir, "b.go"), Action: "created", Tool: "write_file"},
	}

	roots := buildFileTree(entries, workingDir)
	if len(roots) != 2 {
		t.Fatalf("root count = %d, want 2", len(roots))
	}
	if roots[0].Path != "dir" || !roots[0].IsDir {
		t.Fatalf("roots[0] = %s (dir=%v), want dir directory", roots[0].Path, roots[0].IsDir)
	}
	if roots[1].Path != "b.go" || roots[1].IsDir {
		t.Fatalf("roots[1] = %s (dir=%v), want b.go file", roots[1].Path, roots[1].IsDir)
	}
	if len(roots[0].Children) != 1 || roots[0].Children[0].Path != "dir/a.go" {
		t.Fatalf("dir children = %#v, want dir/a.go", roots[0].Children)
	}
}

func TestBuildFileTreeDirectoriesFirstAlphabeticalSort(t *testing.T) {
	entries := []FileChange{
		{Path: "zeta.txt", Action: "modified", Tool: "edit"},
		{Path: "beta/file.go", Action: "modified", Tool: "edit"},
		{Path: "alpha/file.go", Action: "modified", Tool: "edit"},
		{Path: "aardvark.txt", Action: "modified", Tool: "edit"},
	}

	roots := buildFileTree(entries, "")
	if len(roots) != 4 {
		t.Fatalf("root count = %d, want 4", len(roots))
	}
	got := []string{roots[0].Path, roots[1].Path, roots[2].Path, roots[3].Path}
	want := []string{"alpha", "beta", "aardvark.txt", "zeta.txt"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("root order = %v, want %v", got, want)
		}
	}
}

func TestBuildFileTreeNoDuplicateChild(t *testing.T) {
	entries := []FileChange{
		{Path: "src/a.go", Action: "modified", Tool: "edit"},
		{Path: "src/a.go", Action: "deleted", Tool: "delete_file"},
	}

	roots := buildFileTree(entries, "")
	if len(roots) != 1 || roots[0].Path != "src" {
		t.Fatalf("roots = %#v, want single src directory", roots)
	}
	if len(roots[0].Children) != 1 {
		t.Fatalf("src child count = %d, want 1", len(roots[0].Children))
	}
	if roots[0].Children[0].Path != "src/a.go" {
		t.Fatalf("child path = %s, want src/a.go", roots[0].Children[0].Path)
	}
}

func TestPanelsEscapeDismissAndCJKFilterBackspace(t *testing.T) {
	// ChangedFilesPanel: Esc cancels and empty list never produces negative selected index.
	cfCancelled := make(chan struct{}, 1)
	cf := NewChangedFilesPanel(nil, "")
	cf.SetOnCancel(func() { cfCancelled <- struct{}{} })
	cf.Update(core.KeyMsg{Data: "\x1b[B"})
	if cf.selected != 0 {
		t.Fatalf("empty ChangedFilesPanel selected = %d, want 0", cf.selected)
	}
	cf.Update(core.KeyMsg{Data: "\x1b"})
	select {
	case <-cfCancelled:
	case <-time.After(time.Second):
		t.Fatal("Escape did not cancel ChangedFilesPanel")
	}

	// SessionTree: Esc cancels and Chinese filter + Backspace stays valid UTF-8.
	stCancelled := make(chan struct{}, 1)
	st := NewSessionTree()
	st.SetOnCancel(func() { stCancelled <- struct{}{} })
	st.Update(core.KeyMsg{Data: "/"})
	st.Update(core.KeyMsg{Data: "你好"})
	st.Update(core.KeyMsg{Data: "\x7f"})
	if st.filter != "你" {
		t.Fatalf("SessionTree filter after CJK backspace = %q, want %q", st.filter, "你")
	}
	st.Update(core.KeyMsg{Data: "\x1b"}) // exit filter mode
	st.Update(core.KeyMsg{Data: "\x1b"}) // cancel panel
	select {
	case <-stCancelled:
	case <-time.After(time.Second):
		t.Fatal("Escape did not cancel SessionTree")
	}

	// MCPMarketplacePanel: Esc cancels and Chinese filter + Backspace stays valid UTF-8.
	mcpCancelled := make(chan struct{}, 1)
	mp := NewMCPMarketplacePanel(nil, nil, nil)
	mp.SetOnCancel(func() { mcpCancelled <- struct{}{} })
	mp.Update(core.KeyMsg{Data: "/"})
	mp.Update(core.KeyMsg{Data: "搜索"})
	mp.Update(core.KeyMsg{Data: "\x7f"})
	if mp.filter != "搜" {
		t.Fatalf("MCPMarketplacePanel filter after CJK backspace = %q, want %q", mp.filter, "搜")
	}
	mp.Update(core.KeyMsg{Data: "\x1b"}) // exit filter mode
	mp.Update(core.KeyMsg{Data: "\x1b"}) // cancel panel
	select {
	case <-mcpCancelled:
	case <-time.After(time.Second):
		t.Fatal("Escape did not cancel MCPMarketplacePanel")
	}
}

