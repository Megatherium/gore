package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Megatherium/gore/internal/xutil"
)

const (
	APIBaseURL    = "https://api.github.com"
	MaxPages      = 50
	pageBatchSize = 6
	UserAgent     = "gore/1.0"
)

var reLastPage = regexp.MustCompile(`<[^>]*[?&]page=(\d+)[^>]*>;\s*rel="last"`)

// GitHubAsset represents a binary asset uploaded to a release.
type GitHubAsset struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Digest             string `json:"digest,omitempty"` // "sha256:..."
}

// GitHubRelease represents a GitHub release.
type GitHubRelease struct {
	ID          int64         `json:"id"`
	TagName     string        `json:"tag_name"`
	Name        string        `json:"name"`
	Body        string        `json:"body"`
	PublishedAt *string       `json:"published_at"` // null indicates draft release
	Prerelease  bool          `json:"prerelease"`
	Assets      []GitHubAsset `json:"assets"`
}

// RepoSearchResultItem represents an item returned by GitHub repository search.
type RepoSearchResultItem struct {
	FullName        string  `json:"full_name"`
	Description     *string `json:"description"`
	StargazersCount int     `json:"stargazers_count"`
}

type repoSearchResponse struct {
	Items []RepoSearchResultItem `json:"items"`
}

// Client interacts with GitHub REST API.
type Client struct {
	token       string
	httpClient  *http.Client
	baseURL     string
	maxReleases int
}

// NewClient creates a new GitHub API client.
func NewClient(token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		token:      token,
		httpClient: httpClient,
		baseURL:    APIBaseURL,
	}
}

// SetBaseURL overrides the base API URL (useful for mocking).
func (c *Client) SetBaseURL(url string) {
	c.baseURL = url
}

// SetMaxReleases sets the maximum number of eligible releases returned by GetAllReleases.
// Values <= 0 disable the cap (unlimited up to MaxPages * 100).
func (c *Client) SetMaxReleases(n int) {
	if n < 0 {
		n = 0
	}
	c.maxReleases = n
}

func parseLastPage(linkHeader string) int {
	if linkHeader == "" {
		return 0
	}
	m := reLastPage.FindStringSubmatch(linkHeader)
	if len(m) != 2 {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1 {
		return 0
	}
	return n
}

func filterReleases(pageReleases []GitHubRelease, includePrerelease bool) []GitHubRelease {
	var filtered []GitHubRelease
	for _, r := range pageReleases {
		// Filter 1: Drafts (published_at == nil) are always excluded
		if r.PublishedAt == nil {
			continue
		}
		// Filter 2: Prereleases unless includePrerelease is true
		if r.Prerelease && !includePrerelease {
			continue
		}
		filtered = append(filtered, r)
	}
	return filtered
}

func (c *Client) fetchReleasesPage(ctx context.Context, owner, repo string, page int) ([]GitHubRelease, int, error) {
	reqURL := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=100&page=%d", c.baseURL, owner, repo, page)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header = c.Headers("json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}

	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, 0, fmt.Errorf("repository %s/%s not found or has no releases", owner, repo)
		}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			return nil, 0, fmt.Errorf("GitHub API rate limit exceeded")
		}
		return nil, 0, fmt.Errorf("GitHub API error: %s", resp.Status)
	}

	lastPage := parseLastPage(resp.Header.Get("Link"))

	var pageReleases []GitHubRelease
	if err := json.NewDecoder(resp.Body).Decode(&pageReleases); err != nil {
		resp.Body.Close()
		return nil, 0, fmt.Errorf("failed to decode GitHub releases JSON: %w", err)
	}
	resp.Body.Close()

	return pageReleases, lastPage, nil
}

// Headers returns standard GitHub request headers.
func (c *Client) Headers(accept string) http.Header {
	h := make(http.Header)
	if accept == "" || accept == "json" {
		h.Set("Accept", "application/vnd.github.v3+json")
	} else if accept == "octet-stream" {
		h.Set("Accept", "application/octet-stream")
	} else {
		h.Set("Accept", accept)
	}
	h.Set("User-Agent", UserAgent)
	if c.token != "" {
		h.Set("Authorization", "token "+c.token)
	}
	return h
}

// GetAllReleases fetches all releases for a repository with pagination, excluding drafts.
// When the first page includes a Link rel="last" header, subsequent pages are fetched in
// bounded parallel batches while preserving ascending page order.
func (c *Client) GetAllReleases(ctx context.Context, owner, repo string, includePrerelease bool) ([]GitHubRelease, error) {
	page1, lastPage, err := c.fetchReleasesPage(ctx, owner, repo, 1)
	if err != nil {
		return nil, err
	}

	allReleases := filterReleases(page1, includePrerelease)
	if c.maxReleases > 0 && len(allReleases) >= c.maxReleases {
		return allReleases[:c.maxReleases], nil
	}
	if len(page1) < 100 {
		return allReleases, nil
	}

	// Parallel batch pagination when GitHub supplies rel="last".
	if lastPage > 1 {
		if lastPage > MaxPages {
			lastPage = MaxPages
		}

		for start := 2; start <= lastPage; start += pageBatchSize {
			end := start + pageBatchSize - 1
			if end > lastPage {
				end = lastPage
			}
			count := end - start + 1
			results := make([][]GitHubRelease, count)
			errs := make([]error, count)

			batchCtx, cancel := context.WithCancel(ctx)
			var wg sync.WaitGroup
			for i := 0; i < count; i++ {
				page := start + i
				wg.Add(1)
				go func(idx, p int) {
					defer wg.Done()
					rels, _, fetchErr := c.fetchReleasesPage(batchCtx, owner, repo, p)
					if fetchErr != nil {
						errs[idx] = fetchErr
						cancel()
						return
					}
					results[idx] = rels
				}(i, page)
			}
			wg.Wait()
			cancel()

			for _, fetchErr := range errs {
				if fetchErr != nil {
					return nil, fetchErr
				}
			}

			for i := 0; i < count; i++ {
				pageReleases := results[i]
				if len(pageReleases) == 0 {
					return allReleases, nil
				}
				allReleases = append(allReleases, filterReleases(pageReleases, includePrerelease)...)
				if c.maxReleases > 0 && len(allReleases) >= c.maxReleases {
					return allReleases[:c.maxReleases], nil
				}
				if len(pageReleases) < 100 {
					return allReleases, nil
				}
			}
		}

		return allReleases, nil
	}

	// Fallback sequential pagination when no Link header is present.
	for page := 2; page <= MaxPages; page++ {
		pageReleases, _, err := c.fetchReleasesPage(ctx, owner, repo, page)
		if err != nil {
			return nil, err
		}
		if len(pageReleases) == 0 {
			break
		}
		allReleases = append(allReleases, filterReleases(pageReleases, includePrerelease)...)
		if c.maxReleases > 0 && len(allReleases) >= c.maxReleases {
			return allReleases[:c.maxReleases], nil
		}
		if len(pageReleases) < 100 {
			break
		}
	}

	return allReleases, nil
}

// GetLatestRelease fetches the latest release for a repository.
func (c *Client) GetLatestRelease(ctx context.Context, owner, repo string) (*GitHubRelease, error) {
	reqURL := fmt.Sprintf("%s/repos/%s/%s/releases/latest", c.baseURL, owner, repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header = c.Headers("json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API error: %s", resp.Status)
	}

	var rel GitHubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	return &rel, nil
}

// SearchRepositories proxies GitHub repository search API.
func (c *Client) SearchRepositories(ctx context.Context, query string) ([]RepoSearchResultItem, error) {
	reqURL := fmt.Sprintf("%s/search/repositories?q=%s+in:name&per_page=8&sort=stars", c.baseURL, url.QueryEscape(query))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header = c.Headers("json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub search API error: %s", resp.Status)
	}

	var res repoSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, err
	}
	return res.Items, nil
}

// FilterDebAssets filters for .deb assets with a valid SHA-256 digest.
func FilterDebAssets(assets []GitHubAsset) []GitHubAsset {
	var result []GitHubAsset
	for _, a := range assets {
		if strings.HasSuffix(a.Name, ".deb") && strings.HasPrefix(a.Digest, "sha256:") {
			result = append(result, a)
		}
	}
	return result
}

// FilterRpmAssets filters for .rpm assets with a valid SHA-256 digest.
func FilterRpmAssets(assets []GitHubAsset) []GitHubAsset {
	var result []GitHubAsset
	for _, a := range assets {
		if strings.HasSuffix(a.Name, ".rpm") && strings.HasPrefix(a.Digest, "sha256:") {
			result = append(result, a)
		}
	}
	return result
}

// FilterByArchitecture filters deb assets by architecture matching.
func FilterByArchitecture(assets []GitHubAsset, arch string) []GitHubAsset {
	var result []GitHubAsset
	for _, a := range assets {
		assetArch := xutil.ExtractArchFromFilename(a.Name)
		if assetArch == arch {
			result = append(result, a)
		}
	}
	return result
}

// GetArchitecturesFromAssets extracts sorted unique architectures from Debian assets.
func GetArchitecturesFromAssets(assets []GitHubAsset) []string {
	archSet := make(map[string]bool)
	for _, a := range assets {
		if strings.HasSuffix(a.Name, ".deb") {
			archSet[xutil.ExtractArchFromFilename(a.Name)] = true
		}
	}

	archs := make([]string, 0, len(archSet))
	for arch := range archSet {
		archs = append(archs, arch)
	}
	sort.Strings(archs)
	return archs
}
