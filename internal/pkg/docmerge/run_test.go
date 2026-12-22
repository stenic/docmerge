package docmerge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

const testRepos = 20

// fakeAdapter serves six docs files per repository, of which the bulk download
// only provides the first before failing.
type fakeAdapter struct {
	mu     sync.Mutex
	single int
}

func (f *fakeAdapter) GetRepositories(owner string) chan string {
	ch := make(chan string)
	go func() {
		defer close(ch)
		for i := 0; i < testRepos; i++ {
			ch <- fmt.Sprintf("repo%d", i)
		}
	}()
	return ch
}

func (f *fakeAdapter) GetFiles(owner, repo string) chan string {
	ch := make(chan string)
	go func() {
		defer close(ch)
		ch <- "main.go"
		for i := 0; i < 6; i++ {
			ch <- fmt.Sprintf("docs/sub/%d.md", i)
		}
	}()
	return ch
}

func (f *fakeAdapter) DownloadFile(owner, repo, file, localPath string) error {
	f.mu.Lock()
	f.single++
	f.mu.Unlock()
	return os.WriteFile(localPath, []byte("single"), 0644)
}

func (f *fakeAdapter) DownloadFiles(owner, repo string, files map[string]string) (map[string]bool, error) {
	const file = "docs/sub/0.md"
	if err := os.WriteFile(files[file], []byte("bulk"), 0644); err != nil {
		return nil, err
	}
	return map[string]bool{file: true}, errors.New("connection reset")
}

func TestFetchAllFallsBackToSingleDownloads(t *testing.T) {
	dir := t.TempDir()
	a := &fakeAdapter{}
	DocMerge{cfg: DMConfig{OutputDir: dir, DocsDir: "docs"}}.fetchAll(a)

	for r := 0; r < testRepos; r++ {
		for i := 0; i < 6; i++ {
			want := "single"
			if i == 0 {
				want = "bulk"
			}
			b, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("repo%d", r), "sub", fmt.Sprintf("%d.md", i)))
			if err != nil || string(b) != want {
				t.Errorf("repo%d/%d.md = %q, %v; want %q", r, i, b, err, want)
			}
		}
	}
	if want := testRepos * 5; a.single != want {
		t.Errorf("%d single downloads, want %d", a.single, want)
	}
}
