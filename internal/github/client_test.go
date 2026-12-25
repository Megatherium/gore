package github_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/Megatherium/gore/internal/github"
)

func TestGitHubClientPaginationAndFiltering(t *testing.T) {
	published := "2024-01-01T00:00:00Z"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		if page == "1" {
			// Page 1: 100 releases (including 1 draft and 1 prerelease)
			var releases []github.GitHubRelease
			for i := 1; i <= 100; i++ {
				rel := github.GitHubRelease{
					ID:          int64(i),
					TagName:     fmt.Sprintf("v%d.0.0", i),
					PublishedAt: &published,
				}
				if i == 50 {
					rel.PublishedAt = nil // Draft
				}
				if i == 51 {
					rel.Prerelease = true
				}
				releases = append(releases, rel)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releases)
		} else if page == "2" {
			// Page 2: 50 releases
			var releases []github.GitHubRelease
			for i := 101; i <= 150; i++ {
				releases = append(releases, github.GitHubRelease{
					ID:          int64(i),
					TagName:     fmt.Sprintf("v%d.0.0", i),
					PublishedAt: &published,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releases)
		} else {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]github.GitHubRelease{})
		}
	}))
	defer server.Close()

	client := github.NewClient("fake-token", server.Client())
	client.SetBaseURL(server.URL)

	ctx := context.Background()

	t.Run("stable only", func(t *testing.T) {
		releases, err := client.GetAllReleases(ctx, "owner", "repo", false)
		if err != nil {
			t.Fatalf("GetAllReleases error: %v", err)
		}
		// 150 total - 1 draft (i=50) - 1 prerelease (i=51) = 148 releases
		if len(releases) != 148 {
			t.Errorf("expected 148 releases, got %d", len(releases))
		}
	})

	t.Run("include prereleases", func(t *testing.T) {
		releases, err := client.GetAllReleases(ctx, "owner", "repo", true)
		if err != nil {
			t.Fatalf("GetAllReleases error: %v", err)
		}
		// 150 total - 1 draft = 149 releases
		if len(releases) != 149 {
			t.Errorf("expected 149 releases, got %d", len(releases))
		}
	})
}

func TestAssetFilters(t *testing.T) {
	assets := []github.GitHubAsset{
		{Name: "app_1.0_amd64.deb", Digest: "sha256:1234"},
		{Name: "old_1.0_amd64.deb", Digest: ""}, // No digest -> excluded
		{Name: "app-1.0-1.x86_64.rpm", Digest: "sha256:5678"},
		{Name: "old-1.0-1.x86_64.rpm", Digest: ""}, // No digest -> excluded
		{Name: "app_1.0_arm64.deb", Digest: "sha256:9999"},
		{Name: "source.tar.gz", Digest: "sha256:aaaa"},
	}

	debAssets := github.FilterDebAssets(assets)
	if len(debAssets) != 2 {
		t.Fatalf("expected 2 deb assets, got %d", len(debAssets))
	}

	rpmAssets := github.FilterRpmAssets(assets)
	if len(rpmAssets) != 1 {
		t.Fatalf("expected 1 rpm asset, got %d", len(rpmAssets))
	}

	archs := github.GetArchitecturesFromAssets(debAssets)
	if len(archs) != 2 || archs[0] != "amd64" || archs[1] != "arm64" {
		t.Errorf("unexpected architectures: %v", archs)
	}
}

func TestParallelPaginationAndMaxReleases(t *testing.T) {
	published := "2024-01-01T00:00:00Z"
	var pageCalls int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&pageCalls, 1)
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == 1 {
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/owner/repo/releases?per_page=100&page=2>; rel="next", <%s/repos/owner/repo/releases?per_page=100&page=4>; rel="last"`, "http://"+r.Host, "http://"+r.Host))
		}
		var releases []github.GitHubRelease
		count := 100
		if page == 4 {
			count = 50
		}
		for i := 1; i <= count; i++ {
			id := int64((page-1)*100 + i)
			rel := github.GitHubRelease{
				ID:          id,
				TagName:     fmt.Sprintf("v%d", id),
				PublishedAt: &published,
			}
			// Make half of page 1 drafts and prereleases so eligible cap crosses pages
			if page == 1 && i <= 30 {
				rel.PublishedAt = nil
			} else if page == 1 && i <= 50 {
				rel.Prerelease = true
			}
			releases = append(releases, rel)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(releases)
	}))
	defer server.Close()

	client := github.NewClient("fake-token", server.Client())
	client.SetBaseURL(server.URL)

	t.Run("parallel fetch preserves order", func(t *testing.T) {
		atomic.StoreInt32(&pageCalls, 0)
		client.SetMaxReleases(0)
		rels, err := client.GetAllReleases(context.Background(), "owner", "repo", false)
		if err != nil {
			t.Fatalf("GetAllReleases error: %v", err)
		}
		// 350 total - 30 drafts - 20 prereleases = 300
		if len(rels) != 300 {
			t.Fatalf("got %d releases, want 300", len(rels))
		}
		if got := atomic.LoadInt32(&pageCalls); got != 4 {
			t.Fatalf("expected 4 page requests, got %d", got)
		}
		for i := 1; i < len(rels); i++ {
			if rels[i].ID <= rels[i-1].ID {
				t.Fatalf("releases out of order at index %d: %d <= %d", i, rels[i].ID, rels[i-1].ID)
			}
		}
	})

	t.Run("maxReleases caps after filtering", func(t *testing.T) {
		atomic.StoreInt32(&pageCalls, 0)
		client.SetMaxReleases(100)
		rels, err := client.GetAllReleases(context.Background(), "owner", "repo", false)
		if err != nil {
			t.Fatalf("GetAllReleases error: %v", err)
		}
		if len(rels) != 100 {
			t.Fatalf("got %d releases, want 100", len(rels))
		}
		// First 50 eligible are IDs 51..100 (page 1), next 50 are IDs 101..150 (page 2)
		if rels[0].ID != 51 || rels[99].ID != 150 {
			t.Fatalf("unexpected ID range: [%d..%d], want [51..150]", rels[0].ID, rels[99].ID)
		}
	})

	t.Run("maxReleases satisfied by page 1 avoids extra pages", func(t *testing.T) {
		atomic.StoreInt32(&pageCalls, 0)
		client.SetMaxReleases(40)
		rels, err := client.GetAllReleases(context.Background(), "owner", "repo", false)
		if err != nil {
			t.Fatalf("GetAllReleases error: %v", err)
		}
		if len(rels) != 40 {
			t.Fatalf("got %d releases, want 40", len(rels))
		}
		if got := atomic.LoadInt32(&pageCalls); got != 1 {
			t.Fatalf("expected only 1 page request, got %d", got)
		}
	})
}
