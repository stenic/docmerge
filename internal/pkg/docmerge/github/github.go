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

	ghapi "github.com/google/go-github/v93/github"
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

	client, err := ghapi.NewClient(ghapi.WithHTTPClient(cached))
	if err != nil {
		logrus.Fatal(err)
	}
	// Without this option, errors of archive links do not tell when to retry.
	archiveClient, err := ghapi.NewClient(ghapi.WithHTTPClient(uncached), ghapi.WithRateLimitRedirectionalEndpoints())
	if err != nil {
		logrus.Fatal(err)
	}

	return github{
		client:        client,
		archiveClient: archiveClient,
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
		content, meta, resp, err := a.client.Repositories.DownloadContentsWithMeta(a.context, owner, repo, file, &ghapi.RepositoryContentGetOptions{})
		if err != nil {
			return err
		}
		defer content.Close()
		// DownloadContentsWithMeta does not check the status of the download itself.
		if err := ghapi.CheckResponse(resp.Response); err != nil {
			return err
		}
		buffered := bufio.NewReader(content)
		if !isLFSPointer(buffered) {
			return writeFile(localPath, buffered)
		}
		// The API returns the pointer, only the download link has the real file.
		file, err := a.get(meta.GetDownloadURL())
		if err != nil {
			return err
		}
		defer file.Close()
		return writeFile(localPath, file)
	})
}

// isLFSPointer peeks at r, leaving its content to be read.
func isLFSPointer(r *bufio.Reader) bool {
	// A short read only means the content is smaller than the prefix.
	head, _ := r.Peek(len(lfsPrefix))
	return bytes.Equal(head, lfsPrefix)
}

// get opens a link provided by the API. Such links carry their own credentials,
// so the token is not sent along.
func (a github) get(link string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(a.context, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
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
	link, _, err := a.archiveClient.Repositories.GetArchiveLink(a.context, owner, repo, ghapi.Tarball, &ghapi.RepositoryContentGetOptions{}, 1)
	if err != nil {
		return nil, err
	}
	return a.get(link.String())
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
		if isLFSPointer(content) {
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
