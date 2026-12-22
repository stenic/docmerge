package adapter

type Adapter interface {
	GetRepositories(owner string) chan string
	GetFiles(owner, repo string) chan string
	DownloadFile(owner, repo, file, localPath string) error
}

// BulkDownloader is implemented by adapters that can fetch many files of a
// repository with fewer requests than one per file.
type BulkDownloader interface {
	// DownloadFiles downloads files, a map of repository path to local path. It
	// returns the repository paths it wrote, also when it returns an error. Files
	// it could not provide are left for the caller to fetch with DownloadFile.
	DownloadFiles(owner, repo string, files map[string]string) (map[string]bool, error)
}
