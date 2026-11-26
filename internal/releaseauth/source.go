package releaseauth

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"
)

// ManifestAssetName 为 Release 资产固定文件名（publish-manifest 签发产物）。
const ManifestAssetName = "manifest.json"

// ErrNoManifest 表示远端当前不存在可用的 manifest 资产（如首次部署前）。
var ErrNoManifest = errors.New("no manifest release asset available")

// ManifestSource 为 Deployer 单向拉取清单的抽象源。
type ManifestSource interface {
	// Fetch 返回 (body, newETag, notModified, err)：
	//   - body 非 nil：新清单字节；
	//   - notModified：ETag 命中 304，本轮跳过零解析；
	//   - err == ErrNoManifest：远端尚未发布任何清单。
	Fetch(ctx context.Context, etag string) (body []byte, newETag string, notModified bool, err error)
}

// GitHubAssetSource 经 GitHub Release 资产拉取 manifest.json：
// 自新至旧定位首个携带 manifest.json 资产的 Release，再以 ETag 条件请求下载。
type GitHubAssetSource struct {
	GH           GHClient
	OpsRepoID    int64
	AssetName    string
	ReleasePages int // ListReleases 页数上限，默认 2
}

// NewGitHubAssetSource 构造生产源。
func NewGitHubAssetSource(gh GHClient, opsRepoID int64) *GitHubAssetSource {
	return &GitHubAssetSource{GH: gh, OpsRepoID: opsRepoID, AssetName: ManifestAssetName, ReleasePages: 2}
}

func (s *GitHubAssetSource) opts() error {
	if s.GH == nil {
		return errors.New("github client is nil")
	}
	if s.ReleasePages <= 0 {
		s.ReleasePages = 2
	}
	if s.AssetName == "" {
		s.AssetName = ManifestAssetName
	}
	return nil
}

// Fetch 执行一次带抖动退避的源读取。
func (s *GitHubAssetSource) Fetch(ctx context.Context, etag string) ([]byte, string, bool, error) {
	if err := s.opts(); err != nil {
		return nil, "", false, err
	}
	return s.FetchWithRetry(ctx, etag, 3, 500*time.Millisecond)
}

// FetchWithRetry：瞬时故障（网络/5xx/限流）以指数退避 + 随机抖动重试，
// 次数耗尽返回最后一次错误（Fail-Closed，不返回部分数据）。
func (s *GitHubAssetSource) FetchWithRetry(ctx context.Context, etag string, attempts int, baseDelay time.Duration) ([]byte, string, bool, error) {
	owner, name, err := s.GH.RepositoryRef(ctx, s.OpsRepoID)
	if err != nil {
		return nil, "", false, fmt.Errorf("resolve ops repository: %w", err)
	}
	releases, err := s.GH.ListReleases(ctx, owner, name, s.ReleasePages)
	if err != nil {
		return nil, "", false, fmt.Errorf("list ops releases: %w", err)
	}
	assetURL := ""
	for _, rel := range releases {
		for _, a := range rel.Assets {
			if a.Name == s.AssetName {
				if a.URL == "" {
					return nil, "", false, fmt.Errorf("manifest release asset has no REST API URL")
				}
				assetURL = a.URL
				break
			}
		}
		if assetURL != "" {
			break
		}
	}
	if assetURL == "" {
		return nil, "", false, ErrNoManifest
	}
	var (
		body    []byte
		newETag string
		notMod  bool
		lastErr error
	)
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			// 退避 = base * 2^attempt + [0, base) 抖动，避免重启风暴对齐轮询。
			delay := baseDelay<<attempt + time.Duration(rand.Int64N(int64(baseDelay)))
			select {
			case <-ctx.Done():
				return nil, "", false, ctx.Err()
			case <-time.After(delay):
			}
		}
		body, newETag, notMod, lastErr = s.GH.DownloadReleaseAsset(ctx, assetURL, etag, MaxManifestBytes)
		if lastErr == nil {
			return body, newETag, notMod, nil
		}
		if ctx.Err() != nil {
			return nil, "", false, ctx.Err()
		}
	}
	return nil, "", false, fmt.Errorf("fetch manifest asset after %d attempts: %w", attempts, lastErr)
}
