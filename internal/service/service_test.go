package service_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Megatherium/gore/internal/github"
	rpmParser "github.com/Megatherium/gore/internal/parse/rpm"
	"github.com/Megatherium/gore/internal/service"
	"github.com/Megatherium/gore/internal/sign"
	"github.com/Megatherium/gore/internal/store"
	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
)

func createTestDeb(pkg, ver, arch string) []byte {
	var buf bytes.Buffer
	buf.WriteString("!<arch>\n")

	// debian-binary
	debBin := []byte("2.0\n")
	buf.WriteString(fmt.Sprintf("%-16s%-12s%-6s%-6s%-8s%-10d`\n", "debian-binary/", "0", "0", "0", "100644", len(debBin)))
	buf.Write(debBin)

	// control.tar.gz
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	ctrlContent := []byte(fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: Test\nDescription: Test package\n", pkg, ver, arch))
	_ = tw.WriteHeader(&tar.Header{
		Name: "./control",
		Mode: 0644,
		Size: int64(len(ctrlContent)),
	})
	_, _ = tw.Write(ctrlContent)
	_ = tw.Close()

	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(tarBuf.Bytes())
	_ = gw.Close()

	gzBytes := gzBuf.Bytes()
	buf.WriteString(fmt.Sprintf("%-16s%-12s%-6s%-6s%-8s%-10d`\n", "control.tar.gz/", "0", "0", "0", "100644", len(gzBytes)))
	buf.Write(gzBytes)
	if len(gzBytes)%2 != 0 {
		buf.WriteByte(0x0a)
	}

	return buf.Bytes()
}

func setupMockServer(t *testing.T) (*httptest.Server, []byte) {
	t.Helper()

	debFile := createTestDeb("hello", "1.0.0", "amd64")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases"):
			pub := "2024-01-01T00:00:00Z"
			releases := []github.GitHubRelease{
				{
					ID:          1,
					TagName:     "v1.0.0",
					PublishedAt: &pub,
					Assets: []github.GitHubAsset{
						{
							ID:                 10,
							Name:               "hello_1.0.0_amd64.deb",
							Size:               int64(len(debFile)),
							BrowserDownloadURL: "http://" + r.Host + "/download/hello_1.0.0_amd64.deb",
							Digest:             "sha256:1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff",
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releases)

		case strings.HasSuffix(r.URL.Path, "/hello_1.0.0_amd64.deb"):
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			rangeHdr := r.Header.Get("Range")
			if strings.HasPrefix(rangeHdr, "bytes=0-") {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(debFile)-1, len(debFile)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(debFile)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(debFile)

		default:
			http.NotFound(w, r)
		}
	}))

	return server, debFile
}

func TestServiceAptEndpoints(t *testing.T) {
	mockServer, _ := setupMockServer(t)
	defer mockServer.Close()

	ghClient := github.NewClient("fake-token", mockServer.Client())
	ghClient.SetBaseURL(mockServer.URL)

	memStore, err := store.NewMemoryStore("")
	if err != nil {
		t.Fatalf("NewMemoryStore error: %v", err)
	}

	entity, err := openpgp.NewEntity("gore", "Test", "gore@example.com", nil)
	if err != nil {
		t.Fatalf("openpgp.NewEntity error: %v", err)
	}
	var privBuf bytes.Buffer
	w, err := armor.Encode(&privBuf, openpgp.PrivateKeyType, nil)
	if err != nil {
		t.Fatalf("armor.Encode error: %v", err)
	}
	_ = entity.SerializePrivate(w, nil)
	_ = w.Close()

	signer, err := sign.NewSigner(privBuf.String(), "")
	if err != nil {
		t.Fatalf("NewSigner error: %v", err)
	}

	svc := service.NewService(service.ServiceConfig{
		GitHubClient: ghClient,
		Store:        memStore,
		Signer:       signer,
		HTTPClient:   mockServer.Client(),
		CacheTTL:     1 * time.Hour,
	})

	t.Run("public-key", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/owner/repo/public.key", nil)
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "-----BEGIN PGP PUBLIC KEY BLOCK-----") {
			t.Errorf("missing public key block")
		}
	})

	t.Run("InRelease and Release", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/owner/repo/dists/stable/InRelease", nil)
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "-----BEGIN PGP SIGNED MESSAGE-----") {
			t.Errorf("missing cleartext header")
		}
		if !strings.Contains(body, "Origin: owner/repo") {
			t.Errorf("missing Origin field")
		}
		if !strings.Contains(body, "Acquire-By-Hash: yes") {
			t.Errorf("missing Acquire-By-Hash")
		}

		// Subsequent Release request should serve from cache
		relReq := httptest.NewRequest(http.MethodGet, "/owner/repo/dists/stable/Release", nil)
		relRec := httptest.NewRecorder()
		svc.ServeHTTP(relRec, relReq)

		if relRec.Code != http.StatusOK {
			t.Fatalf("expected 200 for Release, got %d", relRec.Code)
		}
		if !strings.Contains(relRec.Body.String(), "Origin: owner/repo") {
			t.Errorf("Release content mismatch")
		}
	})

	t.Run("Packages and by-hash", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/owner/repo/dists/stable/main/binary-amd64/Packages", nil)
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "Package: hello") {
			t.Errorf("Packages missing Package field")
		}
		if !strings.Contains(body, "Filename: pool/main/h/hello/hello_1.0.0_amd64.deb") {
			t.Errorf("Packages missing Filename: %s", body)
		}
	})

	t.Run("binary redirect", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/owner/repo/pool/main/h/hello/hello_1.0.0_amd64.deb", nil)
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)

		if rec.Code != http.StatusFound {
			t.Fatalf("expected 302 Found, got %d: %s", rec.Code, rec.Body.String())
		}
		loc := rec.Header().Get("Location")
		if !strings.Contains(loc, "hello_1.0.0_amd64.deb") {
			t.Errorf("unexpected redirect location: %s", loc)
		}
	})
}

func TestAptStaleWhileRevalidateGate(t *testing.T) {
	var releasesCalls int32
	debFile := createTestDeb("hello", "1.0.0", "amd64")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases"):
			atomic.AddInt32(&releasesCalls, 1)
			pub := "2024-01-01T00:00:00Z"
			releases := []github.GitHubRelease{
				{
					ID:          1,
					TagName:     "v1.0.0",
					PublishedAt: &pub,
					Assets: []github.GitHubAsset{
						{
							ID:                 10,
							Name:               "hello_1.0.0_amd64.deb",
							Size:               int64(len(debFile)),
							BrowserDownloadURL: "http://" + r.Host + "/download/hello_1.0.0_amd64.deb",
							Digest:             "sha256:1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff",
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releases)

		case strings.HasSuffix(r.URL.Path, "/hello_1.0.0_amd64.deb"):
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(debFile)-1, len(debFile)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(debFile)

		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ghClient := github.NewClient("fake-token", server.Client())
	ghClient.SetBaseURL(server.URL)

	memStore, err := store.NewMemoryStore("")
	if err != nil {
		t.Fatalf("NewMemoryStore error: %v", err)
	}

	svc := service.NewService(service.ServiceConfig{
		GitHubClient: ghClient,
		Store:        memStore,
		HTTPClient:   server.Client(),
		CacheTTL:     1 * time.Hour,
	})

	fetch := func() int {
		req := httptest.NewRequest(http.MethodGet, "/owner/repo/dists/stable/InRelease", nil)
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		return int(atomic.LoadInt32(&releasesCalls))
	}

	if got := fetch(); got != 1 {
		t.Fatalf("initial request should trigger exactly one upstream fetch, got %d", got)
	}

	// Requests served from cache while the 5-minute release-ids-hash gate is
	// fresh must not trigger any upstream API traffic.
	for i := 0; i < 5; i++ {
		if got := fetch(); got != 1 {
			t.Fatalf("cached request %d triggered extra upstream fetches (total %d), want 1", i+1, got)
		}
	}
}

func createLargeTestRpm(name, version, arch string, extraDescBytes int) []byte {
	var buf bytes.Buffer
	lead := make([]byte, 96)
	copy(lead[:4], rpmParser.RpmMagic)
	lead[4] = 3
	buf.Write(lead)

	sigHdr := make([]byte, 16)
	copy(sigHdr[:4], rpmParser.HeaderMagic)
	buf.Write(sigHdr)

	type tag struct {
		id     int
		typ    int
		strVal string
	}
	tags := []tag{
		{rpmParser.TagNAME, rpmParser.TypeSTRING, name},
		{rpmParser.TagVERSION, rpmParser.TypeSTRING, version},
		{rpmParser.TagRELEASE, rpmParser.TypeSTRING, "1"},
		{rpmParser.TagARCH, rpmParser.TypeSTRING, arch},
		{rpmParser.TagSUMMARY, rpmParser.TypeSTRING, "Large test RPM"},
		{rpmParser.TagDESCRIPTION, rpmParser.TypeSTRING, strings.Repeat("a", extraDescBytes)},
	}

	var dataBuf bytes.Buffer
	type idxEntry struct{ id, typ, off, cnt int }
	var idxs []idxEntry
	for _, t := range tags {
		off := dataBuf.Len()
		dataBuf.WriteString(t.strVal)
		dataBuf.WriteByte(0)
		idxs = append(idxs, idxEntry{t.id, t.typ, off, 1})
	}

	mainHdr := make([]byte, 16)
	copy(mainHdr[:4], rpmParser.HeaderMagic)
	binary.BigEndian.PutUint32(mainHdr[8:12], uint32(len(idxs)))
	binary.BigEndian.PutUint32(mainHdr[12:16], uint32(dataBuf.Len()))
	buf.Write(mainHdr)

	for _, idx := range idxs {
		var b [16]byte
		binary.BigEndian.PutUint32(b[0:4], uint32(idx.id))
		binary.BigEndian.PutUint32(b[4:8], uint32(idx.typ))
		binary.BigEndian.PutUint32(b[8:12], uint32(idx.off))
		binary.BigEndian.PutUint32(b[12:16], uint32(idx.cnt))
		buf.Write(b[:])
	}
	buf.Write(dataBuf.Bytes())
	// Append dummy payload bytes so Range requests behave like real RPM files.
	buf.Write(make([]byte, 64*1024))
	return buf.Bytes()
}

func serveByteRange(w http.ResponseWriter, r *http.Request, data []byte) {
	rangeHdr := r.Header.Get("Range")
	if !strings.HasPrefix(rangeHdr, "bytes=") {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	parts := strings.Split(strings.TrimPrefix(rangeHdr, "bytes="), "-")
	start, _ := strconv.Atoi(parts[0])
	end := len(data) - 1
	if len(parts) > 1 && parts[1] != "" {
		if parsed, err := strconv.Atoi(parts[1]); err == nil && parsed < end {
			end = parsed
		}
	}
	if start >= len(data) || end < start {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(data[start : end+1])
}

func TestRpmTailRangeFetchAndRedirectAuthStrip(t *testing.T) {
	rpmBytes := createLargeTestRpm("bigpkg", "1.0.0", "x86_64", 300*1024)

	var mu sync.Mutex
	var cdnRanges []string
	var cdnAuthHeaders []string

	cdnServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cdnRanges = append(cdnRanges, r.Header.Get("Range"))
		cdnAuthHeaders = append(cdnAuthHeaders, r.Header.Get("Authorization"))
		mu.Unlock()
		serveByteRange(w, r, rpmBytes)
	}))
	defer cdnServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases"):
			pub := "2025-01-01T00:00:00Z"
			releases := []github.GitHubRelease{
				{
					ID:          1,
					TagName:     "v1.0.0",
					PublishedAt: &pub,
					Assets: []github.GitHubAsset{
						{
							ID:                 1,
							Name:               "bigpkg-1.0.0.x86_64.rpm",
							Size:               int64(len(rpmBytes)),
							BrowserDownloadURL: "http://" + r.Host + "/download/bigpkg-1.0.0.x86_64.rpm",
							Digest:             "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releases)
		case strings.HasSuffix(r.URL.Path, "/bigpkg-1.0.0.x86_64.rpm"):
			http.Redirect(w, r, cdnServer.URL+"/asset/bigpkg-1.0.0.x86_64.rpm", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	ghClient := github.NewClient("secret-token", apiServer.Client())
	ghClient.SetBaseURL(apiServer.URL)
	memStore, err := store.NewMemoryStore("")
	if err != nil {
		t.Fatalf("NewMemoryStore error: %v", err)
	}
	defer memStore.Close()

	svc := service.NewService(service.ServiceConfig{
		GitHubClient: ghClient,
		Store:        memStore,
		HTTPClient:   apiServer.Client(),
		CacheTTL:     time.Hour,
	})

	req := httptest.NewRequest(http.MethodGet, "/owner/repo/repodata/repomd.xml", nil)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("repomd.xml failed: %d %s", rec.Code, rec.Body.String())
	}
	repomd := rec.Body.String()

	mu.Lock()
	gotRanges := append([]string(nil), cdnRanges...)
	gotAuth := append([]string(nil), cdnAuthHeaders...)
	mu.Unlock()

	if len(gotRanges) != 2 {
		t.Fatalf("expected 2 Range requests (head + tail), got %d: %v", len(gotRanges), gotRanges)
	}
	if gotRanges[0] != "bytes=0-262143" {
		t.Errorf("first range = %q, want bytes=0-262143", gotRanges[0])
	}
	if !strings.HasPrefix(gotRanges[1], "bytes=262144-") {
		t.Errorf("second range = %q, want prefix bytes=262144- (must not restart at 0)", gotRanges[1])
	}
	if gotAuth[1] != "" {
		t.Errorf("Authorization header was leaked on redirected CDN tail request: %q", gotAuth[1])
	}

	// Verify uncompressed primary.xml blob is NOT stored, while serving it succeeds on demand.
	reOpen := regexp.MustCompile(`<data type="primary">.*?<open-checksum type="sha256">([0-9a-f]{64})</open-checksum>`)
	m := reOpen.FindStringSubmatch(strings.ReplaceAll(repomd, "\n", ""))
	if len(m) != 2 {
		t.Fatalf("could not find primary open-checksum in repomd: %s", repomd)
	}
	openSha := m[1]
	if _, found, _ := memStore.Get(context.Background(), store.RpmBlobKey("stable", "owner", "repo", openSha)); found {
		t.Fatalf("uncompressed primary.xml blob %s should not be persisted in store", openSha)
	}

	xmlReq := httptest.NewRequest(http.MethodGet, "/owner/repo/repodata/primary.xml", nil)
	xmlRec := httptest.NewRecorder()
	svc.ServeHTTP(xmlRec, xmlReq)
	if xmlRec.Code != http.StatusOK {
		t.Fatalf("primary.xml failed: %d %s", xmlRec.Code, xmlRec.Body.String())
	}
	if !strings.Contains(xmlRec.Body.String(), "bigpkg") {
		t.Errorf("decompressed primary.xml missing package name")
	}

	hashedReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/owner/repo/repodata/%s-primary.xml", openSha), nil)
	hashedRec := httptest.NewRecorder()
	svc.ServeHTTP(hashedRec, hashedReq)
	if hashedRec.Code != http.StatusOK {
		t.Fatalf("hashed primary.xml failed: %d %s", hashedRec.Code, hashedRec.Body.String())
	}
}

func TestDetachedSingleflightAndRefreshReuse(t *testing.T) {
	rpm1 := createLargeTestRpm("pkg", "1.0.0", "x86_64", 1024)
	rpm2 := createLargeTestRpm("pkg", "2.0.0", "x86_64", 1024)

	var releaseCalls int32
	var rpm1Fetches int32
	var rpm2Fetches int32
	var version int32 = 1
	fetchStarted := make(chan struct{}, 1)
	releaseFetch := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases"):
			atomic.AddInt32(&releaseCalls, 1)
			pub := "2025-01-01T00:00:00Z"
			rels := []github.GitHubRelease{
				{
					ID:          1,
					TagName:     "v1.0.0",
					PublishedAt: &pub,
					Assets: []github.GitHubAsset{
						{
							ID:                 1,
							Name:               "pkg-1.0.0.x86_64.rpm",
							Size:               int64(len(rpm1)),
							BrowserDownloadURL: "http://" + r.Host + "/dl/pkg-1.0.0.x86_64.rpm",
							Digest:             "sha256:1111111111111111111111111111111111111111111111111111111111111111",
						},
					},
				},
			}
			if atomic.LoadInt32(&version) >= 2 {
				rels = append(rels, github.GitHubRelease{
					ID:          2,
					TagName:     "v2.0.0",
					PublishedAt: &pub,
					Assets: []github.GitHubAsset{
						{
							ID:                 2,
							Name:               "pkg-2.0.0.x86_64.rpm",
							Size:               int64(len(rpm2)),
							BrowserDownloadURL: "http://" + r.Host + "/dl/pkg-2.0.0.x86_64.rpm",
							Digest:             "sha256:2222222222222222222222222222222222222222222222222222222222222222",
						},
					},
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(rels)
		case strings.HasSuffix(r.URL.Path, "/pkg-1.0.0.x86_64.rpm"):
			if atomic.AddInt32(&rpm1Fetches, 1) == 1 {
				select {
				case fetchStarted <- struct{}{}:
				default:
				}
				<-releaseFetch
			}
			serveByteRange(w, r, rpm1)
		case strings.HasSuffix(r.URL.Path, "/pkg-2.0.0.x86_64.rpm"):
			atomic.AddInt32(&rpm2Fetches, 1)
			serveByteRange(w, r, rpm2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ghClient := github.NewClient("tok", server.Client())
	ghClient.SetBaseURL(server.URL)
	memStore, err := store.NewMemoryStore("")
	if err != nil {
		t.Fatalf("NewMemoryStore error: %v", err)
	}
	defer memStore.Close()

	svc := service.NewService(service.ServiceConfig{
		GitHubClient: ghClient,
		Store:        memStore,
		HTTPClient:   server.Client(),
		CacheTTL:     time.Hour,
	})

	// 1. Caller 1 disconnects while build is in progress; detached build must still complete.
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		req := httptest.NewRequest(http.MethodGet, "/owner/repo/repodata/repomd.xml", nil).WithContext(ctx1)
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
	}()

	<-fetchStarted
	cancel1()
	<-done1
	close(releaseFetch)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, found, _ := memStore.Get(context.Background(), store.RpmSnapshotKey("stable", "owner", "repo")); found {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, found, _ := memStore.Get(context.Background(), store.RpmSnapshotKey("stable", "owner", "repo")); !found {
		t.Fatalf("expected detached build to populate RPM snapshot cache after caller 1 canceled")
	}

	// 2. Simulate new release + expired gate; refresh should call /releases ONCE and NOT re-fetch rpm1.
	atomic.StoreInt32(&version, 2)
	atomic.StoreInt32(&releaseCalls, 0)
	_ = memStore.Delete(context.Background(), store.ReleaseIdsHashKey("stable", "owner", "repo"))

	req2 := httptest.NewRequest(http.MethodGet, "/owner/repo/repodata/repomd.xml", nil)
	rec2 := httptest.NewRecorder()
	svc.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("repomd.xml refresh trigger failed: %d", rec2.Code)
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if atomic.LoadInt32(&rpm2Fetches) > 0 {
			if _, fresh, _ := memStore.Get(context.Background(), store.ReleaseIdsHashKey("stable", "owner", "repo")); fresh {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	if got := atomic.LoadInt32(&releaseCalls); got != 1 {
		t.Errorf("refresh called /releases %d times, want 1", got)
	}
	if got := atomic.LoadInt32(&rpm1Fetches); got != 1 {
		t.Errorf("unchanged rpm1 was fetched %d times, want 1 (should reuse cached entry)", got)
	}
	if got := atomic.LoadInt32(&rpm2Fetches); got != 1 {
		t.Errorf("new rpm2 was fetched %d times, want 1", got)
	}
}

func TestDebEntryCachingAvoidsRefetch(t *testing.T) {
	deb1 := createTestDeb("hello", "1.0.0", "amd64")
	deb2 := createTestDeb("hello", "2.0.0", "amd64")
	var deb1Fetches, deb2Fetches int32
	var version int32 = 1

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases"):
			pub := "2025-01-01T00:00:00Z"
			rels := []github.GitHubRelease{
				{
					ID:          1,
					TagName:     "v1.0.0",
					PublishedAt: &pub,
					Assets: []github.GitHubAsset{
						{
							ID:                 1,
							Name:               "hello_1.0.0_amd64.deb",
							Size:               int64(len(deb1)),
							BrowserDownloadURL: "http://" + r.Host + "/dl/hello_1.0.0_amd64.deb",
							Digest:             "sha256:1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff",
						},
					},
				},
			}
			if atomic.LoadInt32(&version) >= 2 {
				rels = append(rels, github.GitHubRelease{
					ID:          2,
					TagName:     "v2.0.0",
					PublishedAt: &pub,
					Assets: []github.GitHubAsset{
						{
							ID:                 2,
							Name:               "hello_2.0.0_amd64.deb",
							Size:               int64(len(deb2)),
							BrowserDownloadURL: "http://" + r.Host + "/dl/hello_2.0.0_amd64.deb",
							Digest:             "sha256:222233334444555566667777888899990000aaaabbbbccccddddeeeeffff1111",
						},
					},
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(rels)
		case strings.HasSuffix(r.URL.Path, "/hello_1.0.0_amd64.deb"):
			atomic.AddInt32(&deb1Fetches, 1)
			serveByteRange(w, r, deb1)
		case strings.HasSuffix(r.URL.Path, "/hello_2.0.0_amd64.deb"):
			atomic.AddInt32(&deb2Fetches, 1)
			serveByteRange(w, r, deb2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ghClient := github.NewClient("tok", server.Client())
	ghClient.SetBaseURL(server.URL)
	memStore, err := store.NewMemoryStore("")
	if err != nil {
		t.Fatalf("NewMemoryStore error: %v", err)
	}
	defer memStore.Close()

	svc := service.NewService(service.ServiceConfig{
		GitHubClient: ghClient,
		Store:        memStore,
		HTTPClient:   server.Client(),
		CacheTTL:     time.Hour,
	})

	req := httptest.NewRequest(http.MethodGet, "/owner/repo/dists/stable/Release", nil)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("initial Release failed: %d", rec.Code)
	}

	// Clear top-level repo keys (like ?cache=false) and add a new release; deb1 must come from deb/entry cache.
	atomic.StoreInt32(&version, 2)
	_ = memStore.ClearRepo(context.Background(), "owner", "repo")

	req2 := httptest.NewRequest(http.MethodGet, "/owner/repo/dists/stable/Release", nil)
	rec2 := httptest.NewRecorder()
	svc.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second Release failed: %d", rec2.Code)
	}

	if got := atomic.LoadInt32(&deb1Fetches); got != 1 {
		t.Errorf("unchanged deb1 was fetched %d times, want 1", got)
	}
	if got := atomic.LoadInt32(&deb2Fetches); got != 1 {
		t.Errorf("new deb2 was fetched %d times, want 1", got)
	}
}
