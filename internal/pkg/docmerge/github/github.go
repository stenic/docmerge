package github

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"docmerge/internal/pkg/docmerge/adapter"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	ghapi "github.com/google/go-github/v49/github"
	"github.com/gregjones/httpcache"
	"github.com/gregjones/httpcache/diskcache"
	"github.com/sirupsen/logrus"
	"golang.org/x/oauth2"
)

// lfsPrefix is how every Git LFS pointer file starts.
var lfsPrefix = []byte("version https://git-lfs.github.com/spec/")

func New(token string) adapter.Adapter {
	tempDir := "/tmp/docmerge-cache"
	source := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})
	cached := &http.Client{
		Transport: &oauth2.Transport{
			Base:   httpcache.NewTransport(diskcache.New(tempDir)),
			Source: source,
		},
	}
	uncached := &http.Client{Transport: &oauth2.Transport{Source: source}}

	return github{
		client:        ghapi.NewClient(cached),
		archiveClient: ghapi.NewClient(uncached),
		context:       context.Background(),
	}
}

type github struct {
	client *ghapi.Client
	// archiveClient bypasses the cache, as archive links of private repositories
	// expire within minutes.
	archiveClient *ghapi.Client
	context       context.Context
}

func (a github) GetRepositories(owner string) chan string {
	ch := make(chan string)

	go func() {
		defer close(ch)
		opts := &ghapi.RepositoryListByOrgOptions{
			ListOptions: ghapi.ListOptions{PerPage: 100},
		}

		for {
			var repos []*ghapi.Repository
			var resp *ghapi.Response
			err := retry("Listing repositories", time.Sleep, func() (err error) {
				repos, resp, err = a.client.Repositories.ListByOrg(a.context, owner, opts)
				return err
			})
			if err != nil {
				logrus.Error(err)
				return
			}
			for _, repo := range repos {
				if repo.Archived != nil && *repo.Archived {
					continue
				}
				ch <- *repo.Name
			}
			if resp.NextPage == 0 {
				return
			}
			opts.Page = resp.NextPage
		}
	}()

	return ch
}
func (a github) GetFiles(owner, repo string) chan string {
	ch := make(chan string)

	go func() {
		defer close(ch)
		var tree *ghapi.Tree
		err := retry("Listing files of "+repo, time.Sleep, func() (err error) {
			tree, _, err = a.client.Git.GetTree(a.context, owner, repo, "HEAD", true)
			return err
		})
		if err != nil {
			logrus.Error(err)
			return
		}

		for _, entry := range tree.Entries {
			if entry.GetType() != "blob" {
				continue
			}
			ch <- entry.GetPath()
		}
	}()

	return ch
}

func (a github) DownloadFile(owner, repo, file, localPath string) error {
	return retry("Downloading "+repo+"/"+file, time.Sleep, func() error {
		content, resp, err := a.client.Repositories.DownloadContents(a.context, owner, repo, file, &ghapi.RepositoryContentGetOptions{})
		if err != nil {
			return err
		}
		defer content.Close()
		// DownloadContents does not check the status of the download itself.
		if err := ghapi.CheckResponse(resp.Response); err != nil {
			return err
		}
		return writeFile(localPath, content)
	})
}

// DownloadFiles streams the repository tarball, which takes a single API call
// regardless of the number of files. Files missing from the tarball
// (export-ignore), symlinks and Git LFS pointers are not reported as written.
func (a github) DownloadFiles(owner, repo string, files map[string]string) (map[string]bool, error) {
	var archive io.ReadCloser
	err := retry("Downloading archive of "+repo, time.Sleep, func() (err error) {
		archive, err = a.openArchive(owner, repo)
		return err
	})
	if err != nil {
		return nil, err
	}
	defer archive.Close()

	return extract(archive, files)
}

func (a github) openArchive(owner, repo string) (io.ReadCloser, error) {
	link, linkResp, err := a.archiveClient.Repositories.GetArchiveLink(a.context, owner, repo, ghapi.Tarball, &ghapi.RepositoryContentGetOptions{}, true)
	if err != nil {
		// GetArchiveLink returns untyped errors, which hide rate limiting.
		if linkResp != nil {
			if typed := ghapi.CheckResponse(linkResp.Response); typed != nil {
				return nil, typed
			}
		}
		return nil, err
	}
	req, err := http.NewRequestWithContext(a.context, http.MethodGet, link.String(), nil)
	if err != nil {
		return nil, err
	}
	// The link carries its own credentials, so the token is not sent along.
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if err := ghapi.CheckResponse(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp.Body, nil
}

// extract writes the requested files from a gzipped tarball and returns the
// repository paths it wrote.
func extract(r io.Reader, files map[string]string) (map[string]bool, error) {
	done := map[string]bool{}

	gz, err := gzip.NewReader(r)
	if err != nil {
		return done, err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for len(done) < len(files) {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return done, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		// Entries are nested in a single "<owner>-<repo>-<sha>/" directory.
		_, file, _ := strings.Cut(hdr.Name, "/")
		localPath, ok := files[file]
		if !ok {
			continue
		}

		content := bufio.NewReader(tr)
		// A short read only means the file is smaller than the prefix.
		if head, _ := content.Peek(len(lfsPrefix)); bytes.Equal(head, lfsPrefix) {
			continue
		}
		if err := writeFile(localPath, content); err != nil {
			return done, err
		}
		done[file] = true
	}

	return done, nil
}

func writeFile(localPath string, r io.Reader) error {
	f, err := os.Create(localPath)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
