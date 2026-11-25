package releaseauth

import "context"

// GHClient is the read-only evidence source used by release verification.
type GHClient interface {
	RepositoryRef(ctx context.Context, repoID int64) (owner, name string, err error)
	GetWorkflowRun(ctx context.Context, owner, repo string, runID int64) (WorkflowRun, error)
	ListWorkflowJobs(ctx context.Context, owner, repo string, runID, attempt int64) ([]WorkflowJob, error)
	DownloadContents(ctx context.Context, owner, repo, path, ref string, maxBytes int64) ([]byte, error)
	ListReleases(ctx context.Context, owner, repo string, pageLimit int) ([]Release, error)
	DownloadReleaseAsset(ctx context.Context, url, etag string, maxBytes int64) (body []byte, newETag string, notModified bool, err error)
}

type WorkflowRun struct {
	ID         int64
	Status     string
	Conclusion string
	HeadSHA    string
	HeadBranch string
	WorkflowID int64
	Attempt    int64
	Number     int64
	RepoID     int64
	Event      string
}

type WorkflowJob struct {
	Name       string
	Status     string
	Conclusion string
	Attempt    int64
}

type Release struct {
	ID     int64
	Name   string
	Assets []Asset
}

type Asset struct {
	ID         int64
	Name       string
	URL        string
	BrowserURL string
}
