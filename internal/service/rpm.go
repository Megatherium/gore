package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	rpmGen "github.com/Megatherium/gore/internal/gen/rpm"
	"github.com/Megatherium/gore/internal/github"
	rpmParser "github.com/Megatherium/gore/internal/parse/rpm"
	"github.com/Megatherium/gore/internal/route"
	"github.com/Megatherium/gore/internal/store"
	"github.com/Megatherium/gore/internal/xutil"
)

var (
	rpmInitialRange  = 256 * 1024
	rpmMaxHeaderSize = 16 * 1024 * 1024
)

const (
	rpmHeaderLookahead = 256
	rpmTailMaxSteps    = 3
)

var reRepomdLocation = regexp.MustCompile(`<location href="repodata/([0-9a-f]{64})-(primary|filelists|other)\.xml(\.gz)?"/>`)
var reRepomdDataBlock = regexp.MustCompile(`(?s)<data type="(primary|filelists|other)">(.*?)</data>`)
var reRepomdOpenChecksum = regexp.MustCompile(`<open-checksum type="sha256">([0-9a-f]{64})</open-checksum>`)

// findRepomdLocationHash extracts the content-addressed hash for the given
// metadata kind from a repomd.xml document.
func findRepomdLocationHash(repomdXml, kind string, gz bool) string {
	suffix := ""
	if gz {
		suffix = ".gz"
	}
	for _, m := range reRepomdLocation.FindAllStringSubmatch(repomdXml, -1) {
		if m[2] == kind && m[3] == suffix {
			return m[1]
		}
	}
	return ""
}

// findRepomdOpenChecksum extracts the uncompressed SHA-256 open-checksum for the
// given metadata kind from a repomd.xml document.
func findRepomdOpenChecksum(repomdXml, kind string) string {
	for _, m := range reRepomdDataBlock.FindAllStringSubmatch(repomdXml, -1) {
		if m[1] != kind {
			continue
		}
		if cm := reRepomdOpenChecksum.FindStringSubmatch(m[2]); len(cm) == 2 {
			return cm[1]
		}
	}
	return ""
}

const (
	rpmFetchAttempts  = 3
	rpmFetchBackoffMs = 250
)

type rpmSnapshot struct {
	RepomdXml      string
	Signature      *string
	ReleaseIdsHash string
	Blobs          map[string]store.Entry
	Hashes         rpmGen.RepomdHashes
}

func (s *Service) handleRepomd(ctx context.Context, w http.ResponseWriter, rInfo route.RouteInfo) error {
	snap, err := s.getOrBuildRpmSnapshot(ctx, rInfo)
	if err != nil {
		return err
	}

	writeResponse(w, "application/xml", "public, max-age=300", []byte(snap.Repomd))
	return nil
}

func (s *Service) handleRepomdAsc(ctx context.Context, w http.ResponseWriter, rInfo route.RouteInfo) error {
	if s.signer == nil {
		http.Error(w, "GPG signing not configured", http.StatusNotFound)
		return nil
	}

	snap, err := s.getOrBuildRpmSnapshot(ctx, rInfo)
	if err != nil {
		return err
	}

	if snap.Signature == nil || *snap.Signature == "" {
		http.Error(w, "Signature generation failed", http.StatusInternalServerError)
		return nil
	}

	writeResponse(w, "application/pgp-signature", "public, max-age=300", []byte(*snap.Signature))
	return nil
}

func (s *Service) handleRpmXml(ctx context.Context, w http.ResponseWriter, rInfo route.RouteInfo, xmlType string, compressed bool) error {
	hash := rInfo.Hash

	if !compressed {
		snap, err := s.getOrBuildRpmSnapshot(ctx, rInfo)
		if err != nil {
			return err
		}
		if hash != "" && findRepomdOpenChecksum(snap.Repomd, xmlType) != hash {
			http.Error(w, fmt.Sprintf("Metadata file not found: %s", hash), http.StatusNotFound)
			return nil
		}
		gzHash := findRepomdLocationHash(snap.Repomd, xmlType, true)
		if gzHash == "" {
			http.Error(w, "Metadata file not found", http.StatusNotFound)
			return nil
		}
		blob, found, err := s.getRpmGzBlob(ctx, rInfo, gzHash)
		if err != nil {
			return err
		}
		if !found {
			http.Error(w, fmt.Sprintf("Metadata file not found: %s", gzHash), http.StatusNotFound)
			return nil
		}
		xmlBytes, err := xutil.GzipDecompress(blob.Body)
		if err != nil {
			return fmt.Errorf("failed to decompress %s metadata: %w", xmlType, err)
		}
		if hash != "" && xutil.SHA256(xmlBytes) != hash {
			http.Error(w, fmt.Sprintf("Metadata file not found: %s", hash), http.StatusNotFound)
			return nil
		}
		writeResponse(w, "application/xml", "public, max-age=86400", xmlBytes)
		return nil
	}

	if hash == "" {
		// Legacy unhashed path: resolve the current blob hash from the (cached,
		// singleflighted) repomd.xml snapshot, then serve the immutable blob so
		// refreshes never race with index updates.
		snap, err := s.getOrBuildRpmSnapshot(ctx, rInfo)
		if err != nil {
			return err
		}
		hash = findRepomdLocationHash(snap.Repomd, xmlType, true)
		if hash == "" {
			http.Error(w, "Metadata file not found", http.StatusNotFound)
			return nil
		}
	}

	blob, found, err := s.getRpmGzBlob(ctx, rInfo, hash)
	if err != nil {
		return err
	}
	if !found {
		http.Error(w, fmt.Sprintf("Metadata file not found: %s", hash), http.StatusNotFound)
		return nil
	}
	writeResponse(w, blob.ContentType, "public, max-age=86400", blob.Body)
	return nil
}

func (s *Service) getRpmGzBlob(ctx context.Context, rInfo route.RouteInfo, gzHash string) (store.Entry, bool, error) {
	owner, repo, variant := rInfo.Owner, rInfo.Repo, rInfo.ReleaseVariant
	if cached, found, err := s.store.Get(ctx, store.RpmBlobKey(variant, owner, repo, gzHash)); err == nil && found {
		return cached, true, nil
	}
	built, err := s.buildAndCacheRpmSnapshot(ctx, rInfo, nil)
	if err != nil {
		return store.Entry{}, false, err
	}
	if built != nil {
		if blob, ok := built.Blobs[gzHash]; ok {
			return blob, true, nil
		}
	}
	return store.Entry{}, false, nil
}

// buildAndCacheRpmSnapshot builds and caches an RPM snapshot under the shared
// singleflight key, returning *rpmSnapshot consistently for all callers.
func (s *Service) buildAndCacheRpmSnapshot(reqCtx context.Context, rInfo route.RouteInfo, prefetchedReleases []github.GitHubRelease) (*rpmSnapshot, error) {
	key := fmt.Sprintf("rpm:%s:%s:%s", rInfo.ReleaseVariant, rInfo.Owner, rInfo.Repo)
	res, err := s.doSingleflight(reqCtx, key, func(ctx context.Context) (any, error) {
		var built *rpmSnapshot
		var buildErr error
		if prefetchedReleases != nil {
			built, buildErr = s.buildRpmSnapshotFromReleases(ctx, rInfo, prefetchedReleases)
		} else {
			built, buildErr = s.buildRpmSnapshot(ctx, rInfo)
		}
		if buildErr != nil {
			return nil, buildErr
		}
		if err := s.cacheRpmSnapshot(ctx, rInfo, built); err != nil {
			return nil, err
		}
		return built, nil
	})
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return res.(*rpmSnapshot), nil
}

func (s *Service) getOrBuildRpmSnapshot(ctx context.Context, rInfo route.RouteInfo) (*store.CachedRpmSnapshot, error) {
	owner, repo, variant := rInfo.Owner, rInfo.Repo, rInfo.ReleaseVariant

	cachedEntry, found, _ := s.store.Get(ctx, store.RpmSnapshotKey(variant, owner, repo))
	if found {
		var snap store.CachedRpmSnapshot
		if err := json.Unmarshal(cachedEntry.Body, &snap); err == nil {
			if snap.Signature != nil || s.signer == nil {
				s.maybeTriggerRpmRefresh(ctx, rInfo, snap.ReleaseIdsHash)
				return &snap, nil
			}
		}
	}

	built, err := s.buildAndCacheRpmSnapshot(ctx, rInfo, nil)
	if err != nil {
		return nil, err
	}
	return &store.CachedRpmSnapshot{
		Repomd:         built.RepomdXml,
		Signature:      built.Signature,
		ReleaseIdsHash: built.ReleaseIdsHash,
	}, nil
}

func (s *Service) buildRpmSnapshot(ctx context.Context, rInfo route.RouteInfo) (*rpmSnapshot, error) {
	owner, repo, variant := rInfo.Owner, rInfo.Repo, rInfo.ReleaseVariant
	includePrerelease := variant == "prerelease"

	releases, err := s.github.GetAllReleases(ctx, owner, repo, includePrerelease)
	if err != nil {
		return nil, err
	}
	return s.buildRpmSnapshotFromReleases(ctx, rInfo, releases)
}

func (s *Service) buildRpmSnapshotFromReleases(ctx context.Context, rInfo route.RouteInfo, releases []github.GitHubRelease) (*rpmSnapshot, error) {
	var packages []rpmParser.RpmPackageEntry
	if len(releases) > 0 {
		var err error
		packages, err = s.buildRpmPackages(ctx, rInfo.Owner, rInfo.Repo, collectReleaseAssets(releases))
		if err != nil {
			return nil, err
		}
	}

	primaryXml := rpmGen.GeneratePrimaryXml(packages)
	filelistsXml := rpmGen.GenerateFilelistsXml(packages)
	otherXml := rpmGen.GenerateOtherXml(packages)

	primaryGz, err := xutil.GzipCompress([]byte(primaryXml))
	if err != nil {
		return nil, fmt.Errorf("failed to compress primary.xml: %w", err)
	}
	filelistsGz, err := xutil.GzipCompress([]byte(filelistsXml))
	if err != nil {
		return nil, fmt.Errorf("failed to compress filelists.xml: %w", err)
	}
	otherGz, err := xutil.GzipCompress([]byte(otherXml))
	if err != nil {
		return nil, fmt.Errorf("failed to compress other.xml: %w", err)
	}

	repomdResult, err := rpmGen.BuildRepomd(rpmGen.RepomdFileInfo{
		Primary:   rpmGen.RepomdFileSection{XML: primaryXml, GZ: primaryGz},
		Filelists: rpmGen.RepomdFileSection{XML: filelistsXml, GZ: filelistsGz},
		Other:     rpmGen.RepomdFileSection{XML: otherXml, GZ: otherGz},
		Timestamp: mostRecentPublishedAt(releases).Unix(),
	})
	if err != nil {
		return nil, err
	}

	var sig *string
	if s.signer != nil {
		sigStr, err := s.signer.SignDetachedBinary([]byte(repomdResult.XML))
		if err != nil {
			// Fail the snapshot build rather than caching a signature-less
			// snapshot, which would force a full rebuild on every request.
			return nil, fmt.Errorf("failed to sign repomd.xml: %w", err)
		}
		sig = &sigStr
	}

	// Only persist gzipped blobs referenced by repomd.xml; uncompressed XML
	// requests decompress on demand to avoid storing huge redundant blobs.
	blobs := map[string]store.Entry{
		repomdResult.Hashes.Primary.GZ:   {Body: primaryGz, ContentType: "application/gzip"},
		repomdResult.Hashes.Filelists.GZ: {Body: filelistsGz, ContentType: "application/gzip"},
		repomdResult.Hashes.Other.GZ:     {Body: otherGz, ContentType: "application/gzip"},
	}

	return &rpmSnapshot{
		RepomdXml:      repomdResult.XML,
		Signature:      sig,
		ReleaseIdsHash: computeReleaseIdsHash(releases),
		Blobs:          blobs,
		Hashes:         repomdResult.Hashes,
	}, nil
}

func (s *Service) cacheRpmSnapshot(ctx context.Context, rInfo route.RouteInfo, snap *rpmSnapshot) error {
	owner, repo, variant := rInfo.Owner, rInfo.Repo, rInfo.ReleaseVariant

	// Write blobs FIRST
	for sha, blob := range snap.Blobs {
		s.putCache(ctx, store.RpmBlobKey(variant, owner, repo, sha), blob.ContentType, blob.Body, s.cacheTTL)
	}

	cachedSnap := store.CachedRpmSnapshot{
		Repomd:         snap.RepomdXml,
		Signature:      snap.Signature,
		ReleaseIdsHash: snap.ReleaseIdsHash,
	}
	snapBytes, _ := json.Marshal(cachedSnap)

	s.putCache(ctx, store.RpmSnapshotKey(variant, owner, repo), "application/json", snapBytes, s.cacheTTL)
	s.putCache(ctx, store.ReleaseIdsHashKey(variant, owner, repo), "text/plain", []byte(snap.ReleaseIdsHash), 5*time.Minute)

	return nil
}

func (s *Service) buildRpmPackages(ctx context.Context, owner, repo string, assets []github.GitHubAsset) ([]rpmParser.RpmPackageEntry, error) {
	rpmAssets := github.FilterRpmAssets(assets)
	sem := make(chan struct{}, 30)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed []string
	results := make([]*rpmParser.RpmPackageEntry, len(rpmAssets))

	for i, asset := range rpmAssets {
		wg.Add(1)
		go func(idx int, a github.GitHubAsset) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			sha := strings.TrimPrefix(a.Digest, "sha256:")
			cacheKey := store.RpmEntryKey(owner, repo, sha, a.Name)
			cachedEntry, found, _ := s.store.Get(ctx, cacheKey)
			if found {
				var entry rpmParser.RpmPackageEntry
				if err := json.Unmarshal(cachedEntry.Body, &entry); err == nil {
					results[idx] = &entry
					return
				}
			}

			entry, err := s.buildRpmPackageEntryWithRetry(ctx, a)
			if err != nil {
				mu.Lock()
				failed = append(failed, a.Name)
				mu.Unlock()
				return
			}
			if entry != nil {
				entryBytes, _ := json.Marshal(entry)
				s.putCache(ctx, cacheKey, "application/json", entryBytes, s.entryTTL())
				results[idx] = entry
			}
		}(i, asset)
	}
	wg.Wait()

	if len(failed) > 0 {
		log.Printf("rpm %s/%s: failed to fetch headers for %d package(s): %s", owner, repo, len(failed), strings.Join(failed, ", "))
		return nil, &IncompleteSnapshotError{Failed: failed}
	}

	var packages []rpmParser.RpmPackageEntry
	for _, r := range results {
		if r != nil {
			packages = append(packages, *r)
		}
	}
	return packages, nil
}

func (s *Service) buildRpmPackageEntryWithRetry(ctx context.Context, asset github.GitHubAsset) (*rpmParser.RpmPackageEntry, error) {
	for attempt := 1; attempt <= rpmFetchAttempts; attempt++ {
		entry, err := s.fetchAndExtractRpm(ctx, asset)
		if err == nil {
			return entry, nil
		}

		var fetchErr *rpmParser.ErrRpmFetch
		if !errors.As(err, &fetchErr) {
			// Malformed or corrupt RPM: drop package (return nil)
			log.Printf("rpm %s: malformed or corrupt package, skipping: %v", asset.Name, err)
			return nil, nil
		}

		if attempt == rpmFetchAttempts {
			return nil, err
		}

		backoff := time.Duration(rpmFetchBackoffMs*(1<<(attempt-1))) * time.Millisecond
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, nil
}

func (s *Service) fetchAndExtractRpm(ctx context.Context, asset github.GitHubAsset) (*rpmParser.RpmPackageEntry, error) {
	initialEnd := rpmInitialRange - 1
	if asset.Size > 0 && int(asset.Size)-1 < initialEnd {
		initialEnd = int(asset.Size) - 1
	}
	if initialEnd < 0 {
		initialEnd = 0
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.BrowserDownloadURL, nil)
	if err != nil {
		return nil, &rpmParser.ErrRpmFetch{Message: err.Error()}
	}
	req.Header = s.github.Headers("octet-stream")
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", initialEnd))

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, &rpmParser.ErrRpmFetch{Message: err.Error()}
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		return nil, &rpmParser.ErrRpmFetch{Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}

	gotFullBody := resp.StatusCode == http.StatusOK
	resolvedURL := asset.BrowserDownloadURL
	if resp.Request != nil && resp.Request.URL != nil {
		resolvedURL = resp.Request.URL.String()
	}
	redirected := resolvedURL != asset.BrowserDownloadURL

	buf, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, &rpmParser.ErrRpmFetch{Message: err.Error()}
	}

	var headerData *rpmParser.RpmHeaderData
	for step := 0; step <= rpmTailMaxSteps; step++ {
		hdr, parseErr := rpmParser.ParseRpmBuffer(buf)
		if parseErr == nil {
			headerData = hdr
			break
		}

		var truncErr *rpmParser.ErrRpmHeaderTruncated
		if !errors.As(parseErr, &truncErr) {
			return nil, parseErr // Bad magic / malformed
		}
		if gotFullBody {
			return nil, &rpmParser.ErrRpmFetch{Message: fmt.Sprintf("RPM header truncated in full response (need %d bytes, have %d)", truncErr.Required, len(buf))}
		}
		if truncErr.Required > rpmMaxHeaderSize {
			return nil, &rpmParser.ErrRpmFetch{Message: fmt.Sprintf("RPM header exceeded maximum size (%d bytes, need %d)", rpmMaxHeaderSize, truncErr.Required)}
		}
		if step == rpmTailMaxSteps {
			return nil, &rpmParser.ErrRpmFetch{Message: fmt.Sprintf("RPM header still truncated after %d tail fetches (need %d bytes, have %d)", rpmTailMaxSteps, truncErr.Required, len(buf))}
		}

		target := truncErr.Required + rpmHeaderLookahead
		if target > rpmMaxHeaderSize {
			target = rpmMaxHeaderSize
		}
		if asset.Size > 0 && int(asset.Size) < target {
			target = int(asset.Size)
		}
		if target <= len(buf) {
			return nil, &rpmParser.ErrRpmFetch{Message: "RPM header truncated with no additional bytes to fetch"}
		}

		tail, fullBody, fetchErr := s.fetchRpmTail(ctx, asset.BrowserDownloadURL, resolvedURL, redirected, len(buf), target-1)
		if fetchErr != nil {
			return nil, fetchErr
		}
		if fullBody {
			buf = tail
			gotFullBody = true
		} else {
			if len(tail) == 0 {
				return nil, &rpmParser.ErrRpmFetch{Message: "empty tail response for RPM header"}
			}
			buf = append(buf, tail...)
		}
	}

	if headerData == nil {
		return nil, &rpmParser.ErrRpmFetch{Message: fmt.Sprintf("RPM header exceeded maximum size (%d bytes)", rpmMaxHeaderSize)}
	}

	if headerData.Arch == "" {
		headerData.Arch = xutil.ExtractRpmArchFromFilename(asset.Name)
	}

	checksum := strings.TrimPrefix(asset.Digest, "sha256:")
	return &rpmParser.RpmPackageEntry{
		HeaderData:   *headerData,
		Filename:     asset.Name,
		Size:         asset.Size,
		Checksum:     checksum,
		ChecksumType: "sha256",
	}, nil
}

// fetchRpmTail downloads byte range [start, end] inclusive. When following a
// prior redirect to a signed CDN URL, Authorization is omitted to avoid CDN
// rejections (e.g. Azure SAS + GitHub token); on failure it falls back to the
// original asset URL with GitHub headers.
func (s *Service) fetchRpmTail(ctx context.Context, originalURL, resolvedURL string, redirected bool, start, end int) ([]byte, bool, error) {
	doTail := func(targetURL string, stripAuth bool) ([]byte, bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, false, &rpmParser.ErrRpmFetch{Message: err.Error()}
		}
		headers := s.github.Headers("octet-stream")
		if stripAuth {
			headers.Del("Authorization")
		}
		req.Header = headers
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

		resp, err := s.httpClient.Do(req)
		if err != nil {
			return nil, false, &rpmParser.ErrRpmFetch{Message: err.Error()}
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			return nil, false, &rpmParser.ErrRpmFetch{Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
		}

		if resp.StatusCode == http.StatusPartialContent {
			if cr := resp.Header.Get("Content-Range"); cr != "" {
				expectedPrefix := fmt.Sprintf("bytes %d-", start)
				if !strings.HasPrefix(cr, expectedPrefix) {
					return nil, false, &rpmParser.ErrRpmFetch{Message: fmt.Sprintf("unexpected Content-Range %q (expected prefix %q)", cr, expectedPrefix)}
				}
			}
		}

		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, false, &rpmParser.ErrRpmFetch{Message: err.Error()}
		}
		return data, resp.StatusCode == http.StatusOK, nil
	}

	if redirected {
		if data, fullBody, err := doTail(resolvedURL, true); err == nil {
			return data, fullBody, nil
		}
	}
	return doTail(originalURL, false)
}

// maybeTriggerRpmRefresh launches an asynchronous upstream check only when the
// 5-minute release-ids-hash gate has expired. While the gate is fresh the cached
// snapshot is served with zero upstream traffic.
func (s *Service) maybeTriggerRpmRefresh(ctx context.Context, rInfo route.RouteInfo, cachedReleaseIdsHash string) {
	if _, fresh, _ := s.store.Get(ctx, store.ReleaseIdsHashKey(rInfo.ReleaseVariant, rInfo.Owner, rInfo.Repo)); fresh {
		return
	}
	go s.triggerRpmRefresh(rInfo, cachedReleaseIdsHash)
}

func (s *Service) triggerRpmRefresh(rInfo route.RouteInfo, cachedReleaseIdsHash string) {
	owner, repo, variant := rInfo.Owner, rInfo.Repo, rInfo.ReleaseVariant

	_, _, _ = s.refreshSf.Do(fmt.Sprintf("rpm-refresh:%s:%s:%s", variant, owner, repo), func() (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		// Re-check the gate: a concurrent refresh may have just completed.
		if _, fresh, _ := s.store.Get(ctx, store.ReleaseIdsHashKey(variant, owner, repo)); fresh {
			return nil, nil
		}

		includePrerelease := variant == "prerelease"
		releases, err := s.github.GetAllReleases(ctx, owner, repo, includePrerelease)
		if err != nil {
			log.Printf("rpm refresh %s/%s[%s]: failed to fetch releases: %v", owner, repo, variant, err)
			return nil, nil
		}
		if len(releases) == 0 {
			// Keep serving the (possibly empty) cached snapshot; renew the gate so
			// empty repositories do not hammer the GitHub API on every request.
			s.putCache(ctx, store.ReleaseIdsHashKey(variant, owner, repo), "text/plain", []byte(cachedReleaseIdsHash), 5*time.Minute)
			return nil, nil
		}

		currentHash := computeReleaseIdsHash(releases)
		if currentHash == cachedReleaseIdsHash {
			s.putCache(ctx, store.ReleaseIdsHashKey(variant, owner, repo), "text/plain", []byte(currentHash), 5*time.Minute)
			return nil, nil
		}

		_, err = s.buildAndCacheRpmSnapshot(ctx, rInfo, releases)
		if err != nil {
			log.Printf("rpm refresh %s/%s[%s]: rebuild failed, keeping cached snapshot: %v", owner, repo, variant, err)
		}
		return nil, nil
	})
}
