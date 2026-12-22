package docmerge

import (
	"context"
	"docmerge/internal/pkg/docmerge/adapter"
	"docmerge/internal/pkg/docmerge/bitbucket"
	"docmerge/internal/pkg/docmerge/github"
	"docmerge/internal/pkg/docmerge/gitlab"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/sirupsen/logrus"
)

// bulkThreshold is the number of files from which a bulk download is preferred.
// Below it, a few single requests are cheaper than fetching a whole repository.
const bulkThreshold = 5

// maxConcurrentRepos stays low, as providers throttle highly parallel clients.
const maxConcurrentRepos = 8

type DocMerge struct {
	cfg DMConfig
	ctx context.Context
}

func (d DocMerge) Run(cfg DMConfig, endpoint string) error {
	d.ctx = context.Background()
	d.cfg = cfg
	d.cfg.DocsDir = "docs"

	logrus.SetLevel(logrus.DebugLevel)

	var a adapter.Adapter
	switch endpoint {
	case "github":
		a = github.New(cfg.Token)
	case "gitlab":
		a = gitlab.New(cfg.Token)
	case "bitbucket":
		a = bitbucket.New(cfg.Token)
	default:
		logrus.Fatal("Endpoint not supported")
	}

	d.fetchAll(a)
	return nil
}

func (d DocMerge) fetchAll(a adapter.Adapter) {
	repos := a.GetRepositories(d.cfg.Owner)
	var wg sync.WaitGroup
	for i := 0; i < maxConcurrentRepos; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for repo := range repos {
				d.fetchRepo(a, repo)
			}
		}()
	}
	wg.Wait()
}

func (d DocMerge) fetchRepo(a adapter.Adapter, repo string) {
	log := logrus.WithField("repo", repo)
	log.Infof("Fetching %s", repo)
	targetDir := path.Join(d.cfg.OutputDir, repo)
	os.RemoveAll(targetDir)

	files := map[string]string{}
	for file := range a.GetFiles(d.cfg.Owner, repo) {
		if !strings.HasPrefix(file, d.cfg.DocsDir+"/") {
			log.Tracef("Skipping %s", file)
			continue
		}
		localPath := path.Join(targetDir, file[len(d.cfg.DocsDir):])
		if err := os.MkdirAll(path.Dir(localPath), 0755); err != nil {
			log.Error(err)
			continue
		}
		files[file] = localPath
	}
	download(a, d.cfg.Owner, repo, files, log)
}

// download fetches files, a map of repository path to local path, in bulk where
// the adapter supports it and one by one otherwise.
func download(a adapter.Adapter, owner, repo string, files map[string]string, log *logrus.Entry) {
	var done map[string]bool
	if bulk, ok := a.(adapter.BulkDownloader); ok && len(files) >= bulkThreshold {
		log.Debugf("Downloading %d files in bulk", len(files))
		var err error
		if done, err = bulk.DownloadFiles(owner, repo, files); err != nil {
			log.Warnf("Bulk download failed, fetching remaining files one by one: %s", err)
		}
	}
	for file, localPath := range files {
		if done[file] {
			continue
		}
		log.Debugf("Downloading %s", file)
		if err := a.DownloadFile(owner, repo, file, localPath); err != nil {
			log.Error(err)
		}
	}
}
