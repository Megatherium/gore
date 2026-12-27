package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Megatherium/gore/internal/github"
	"github.com/Megatherium/gore/internal/route"
	"github.com/Megatherium/gore/internal/sign"
	"github.com/Megatherium/gore/internal/store"
)

const (
	snapshotBuildTimeout = 2 * time.Minute
	minEntryTTL          = 7 * 24 * time.Hour
)

var (
	validNamePattern = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`)
)

// IncompleteSnapshotError indicates one or more packages could not be fetched.
type IncompleteSnapshotError struct {
	Failed []string
}

func (e *IncompleteSnapshotError) Error() string {
	return fmt.Sprintf("could not fetch RPM headers for: %s", strings.Join(e.Failed, ", "))
}

// ServiceConfig holds service options.
type ServiceConfig struct {
	GitHubClient *github.Client
	Store        store.Store
	Signer       *sign.Signer
	HTTPClient   *http.Client
	CacheTTL     time.Duration
	WebHandler   http.Handler
}

// Service coordinates repository metadata building, caching, and serving.
type Service struct {
	github     *github.Client
	store      store.Store
	signer     *sign.Signer
	httpClient *http.Client
	cacheTTL   time.Duration
	webHandler http.Handler
	sf         singleflight.Group
	refreshSf  singleflight.Group
}

// NewService creates a new Service instance.
func NewService(cfg ServiceConfig) *Service {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	cacheTTL := cfg.CacheTTL
	if cacheTTL == 0 {
		cacheTTL = 24 * time.Hour
	}

	return &Service{
		github:     cfg.GitHubClient,
		store:      cfg.Store,
		signer:     cfg.Signer,
		httpClient: httpClient,
		cacheTTL:   cacheTTL,
		webHandler: cfg.WebHandler,
	}
}

// doSingleflight executes fn under singleflight key using a detached context so
// client disconnects do not abort shared metadata builds.
func (s *Service) doSingleflight(reqCtx context.Context, key string, fn func(ctx context.Context) (any, error)) (any, error) {
	ch := s.sf.DoChan(key, func() (any, error) {
		buildCtx, cancel := context.WithTimeout(context.Background(), snapshotBuildTimeout)
		defer cancel()
		return fn(buildCtx)
	})

	select {
	case <-reqCtx.Done():
		return nil, reqCtx.Err()
	case res := <-ch:
		return res.Val, res.Err
	}
}

// writeResponse writes a 200 OK HTTP response with the given headers and body.
func writeResponse(w http.ResponseWriter, contentType, cacheControl string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Service) putCache(ctx context.Context, key, contentType string, body []byte, ttl time.Duration) {
	_ = s.store.Put(ctx, key, store.Entry{
		Body:        body,
		ContentType: contentType,
		ExpiresAt:   time.Now().Add(ttl),
	})
}

func computeReleaseIdsHash(releases []github.GitHubRelease) string {
	minimal := make([]store.GitHubReleaseMinimal, len(releases))
	for i, r := range releases {
		minAssets := make([]store.GitHubAssetMinimal, len(r.Assets))
		for j, a := range r.Assets {
			minAssets[j] = store.GitHubAssetMinimal{
				Name:   a.Name,
				Size:   a.Size,
				Digest: a.Digest,
			}
		}
		minimal[i] = store.GitHubReleaseMinimal{
			ID:     r.ID,
			Assets: minAssets,
		}
	}
	return store.ComputeReleaseIdsHash(minimal)
}

func collectReleaseAssets(releases []github.GitHubRelease) []github.GitHubAsset {
	var all []github.GitHubAsset
	for _, rel := range releases {
		all = append(all, rel.Assets...)
	}
	return all
}

func mostRecentPublishedAt(releases []github.GitHubRelease) time.Time {
	for _, rel := range releases {
		if rel.PublishedAt != nil {
			if t, err := time.Parse(time.RFC3339, *rel.PublishedAt); err == nil {
				return t
			}
		}
	}
	return time.Now()
}

func (s *Service) entryTTL() time.Duration {
	if s.cacheTTL > minEntryTTL {
		return s.cacheTTL
	}
	return minEntryTTL
}

// ServeHTTP handles incoming HTTP requests.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Root or web handler requests
	if r.URL.Path == "/" || r.URL.Path == "/favicon.ico" || r.URL.Path == "/favicon.svg" ||
		strings.HasPrefix(r.URL.Path, "/_/") {
		if s.webHandler != nil {
			s.webHandler.ServeHTTP(w, r)
			return
		}
	}

	rInfo := route.ParseRoute(r.URL.Path)

	if rInfo.Owner == "" || rInfo.Repo == "" {
		http.Error(w, "Invalid repository path. Use /{owner}/{repo}/...", http.StatusBadRequest)
		return
	}

	if !validNamePattern.MatchString(rInfo.Owner) || len(rInfo.Owner) > 39 {
		http.Error(w, "Invalid owner name", http.StatusBadRequest)
		return
	}
	if !validNamePattern.MatchString(rInfo.Repo) || len(rInfo.Repo) > 100 {
		http.Error(w, "Invalid repository name", http.StatusBadRequest)
		return
	}

	// Invalidate cache if ?cache=false
	if r.URL.Query().Get("cache") == "false" {
		_ = s.store.ClearRepo(r.Context(), rInfo.Owner, rInfo.Repo)
	}

	ctx := r.Context()
	var err error

	switch rInfo.Type {
	case route.TypePublicKey:
		err = s.handlePublicKey(w)
	case route.TypeInRelease:
		err = s.handleInRelease(ctx, w, rInfo)
	case route.TypeRelease:
		err = s.handleRelease(ctx, w, rInfo)
	case route.TypeReleaseGpg:
		err = s.handleReleaseGpg(ctx, w, rInfo)
	case route.TypePackages:
		err = s.handlePackages(ctx, w, rInfo, false)
	case route.TypePackagesGz:
		err = s.handlePackages(ctx, w, rInfo, true)
	case route.TypeByHash:
		err = s.handleByHash(ctx, w, rInfo)
	case route.TypeBinary:
		err = s.handleBinaryRedirect(ctx, w, r, rInfo, "deb")
	case route.TypeRepomd:
		err = s.handleRepomd(ctx, w, rInfo)
	case route.TypeRepomdAsc:
		err = s.handleRepomdAsc(ctx, w, rInfo)
	case route.TypePrimary:
		err = s.handleRpmXml(ctx, w, rInfo, "primary", false)
	case route.TypePrimaryGz:
		err = s.handleRpmXml(ctx, w, rInfo, "primary", true)
	case route.TypeFilelists:
		err = s.handleRpmXml(ctx, w, rInfo, "filelists", false)
	case route.TypeFilelistsGz:
		err = s.handleRpmXml(ctx, w, rInfo, "filelists", true)
	case route.TypeOther:
		err = s.handleRpmXml(ctx, w, rInfo, "other", false)
	case route.TypeOtherGz:
		err = s.handleRpmXml(ctx, w, rInfo, "other", true)
	case route.TypeRpmBinary:
		err = s.handleBinaryRedirect(ctx, w, r, rInfo, "rpm")
	default:
		http.NotFound(w, r)
		return
	}

	if err != nil {
		if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
			return
		}
		var incErr *IncompleteSnapshotError
		if errors.As(err, &incErr) {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "Upstream package fetch failed, retry shortly", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Service) handlePublicKey(w http.ResponseWriter) error {
	if s.signer == nil {
		http.Error(w, "No GPG key configured", http.StatusNotFound)
		return nil
	}

	pubKey, err := s.signer.PublicKey()
	if err != nil {
		return err
	}

	writeResponse(w, "application/pgp-keys", "public, max-age=86400", []byte(pubKey))
	return nil
}
