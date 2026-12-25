package store

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Megatherium/gore/internal/xutil"
)

const (
	defaultBlobRetention  = 48 * time.Hour
	defaultEntryRetention = 30 * 24 * time.Hour
	tempFileGracePeriod   = 10 * time.Minute
)

// MemoryStore is a thread-safe in-memory cache with optional disk backing for
// content-addressed blobs and immutable parsed package entries.
type MemoryStore struct {
	mu               sync.RWMutex
	items            map[string]Entry
	cacheDir         string
	restoreTTL       time.Duration
	blobRetention    time.Duration
	entryRetention   time.Duration
	customRetention  bool
	closeOnce        sync.Once
	stop             chan struct{}
}

// NewMemoryStore creates a new MemoryStore. If cacheDir is non-empty, content-addressed
// blobs and immutable parsed package entries will also be persisted to and restored from disk.
func NewMemoryStore(cacheDir string) (*MemoryStore, error) {
	if cacheDir != "" {
		blobDir := filepath.Join(cacheDir, "blobs")
		if err := os.MkdirAll(blobDir, 0700); err != nil {
			return nil, err
		}
		entryDir := filepath.Join(cacheDir, "entries")
		if err := os.MkdirAll(entryDir, 0700); err != nil {
			return nil, err
		}
	}

	ms := &MemoryStore{
		items:          make(map[string]Entry),
		cacheDir:       cacheDir,
		restoreTTL:     24 * time.Hour,
		blobRetention:  defaultBlobRetention,
		entryRetention: defaultEntryRetention,
		stop:           make(chan struct{}),
	}
	go ms.janitor()

	return ms, nil
}

// SetRestoreTTL sets the TTL applied to blobs and entries restored from disk (defaults to 24h).
func (s *MemoryStore) SetRestoreTTL(ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restoreTTL = ttl
	if !s.customRetention {
		minBlob := 2 * ttl
		if minBlob < defaultBlobRetention {
			minBlob = defaultBlobRetention
		}
		s.blobRetention = minBlob
	}
}

// SetDiskRetention explicitly sets retention durations for on-disk blobs and
// parsed package entries. Non-positive values leave the corresponding setting unchanged.
func (s *MemoryStore) SetDiskRetention(blobRetention, entryRetention time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if blobRetention > 0 {
		s.blobRetention = blobRetention
		s.customRetention = true
	}
	if entryRetention > 0 {
		s.entryRetention = entryRetention
	}
}

// Close stops the background eviction janitor.
func (s *MemoryStore) Close() {
	s.closeOnce.Do(func() {
		close(s.stop)
	})
}

// janitor periodically evicts expired entries from RAM and prunes stale files from disk.
func (s *MemoryStore) janitor() {
	ramTicker := time.NewTicker(60 * time.Second)
	diskTicker := time.NewTicker(time.Hour)
	defer ramTicker.Stop()
	defer diskTicker.Stop()

	for {
		select {
		case <-s.stop:
			return
		case <-ramTicker.C:
			now := time.Now()
			s.mu.Lock()
			for key, entry := range s.items {
				if !entry.ExpiresAt.IsZero() && now.After(entry.ExpiresAt) {
					delete(s.items, key)
				}
			}
			s.mu.Unlock()
		case <-diskTicker.C:
			s.PruneDisk(time.Now())
		}
	}
}

func isBlobKey(key string) bool {
	return strings.HasPrefix(key, "packages-blob/") || strings.HasPrefix(key, "rpm/blob/")
}

func isEntryKey(key string) bool {
	return strings.HasPrefix(key, "rpm/entry/") || strings.HasPrefix(key, "deb/entry/")
}

func extractBlobSha(key string) string {
	parts := strings.Split(key, "/")
	if len(parts) > 0 {
		return parts[len(parts)-1]
	}
	return ""
}

func entryFileName(key string) string {
	return xutil.SHA256String(key) + ".json"
}

func writeFileAtomic(dir, targetPath string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Get retrieves an item from cache. If not found in memory, checks disk for
// content-addressed blobs and immutable parsed package entries.
func (s *MemoryStore) Get(ctx context.Context, key string) (Entry, bool, error) {
	s.mu.RLock()
	entry, found := s.items[key]
	restoreTTL := s.restoreTTL
	s.mu.RUnlock()

	now := time.Now()
	if found {
		if !entry.ExpiresAt.IsZero() && now.After(entry.ExpiresAt) {
			s.mu.Lock()
			delete(s.items, key)
			s.mu.Unlock()
			return Entry{}, false, nil
		}
		return entry, true, nil
	}

	if s.cacheDir == "" {
		return Entry{}, false, nil
	}

	// If it's a content-addressed blob and not in memory, try loading from disk
	if isBlobKey(key) {
		sha := extractBlobSha(key)
		if sha != "" {
			blobPath := filepath.Join(s.cacheDir, "blobs", sha)
			data, err := os.ReadFile(blobPath)
			if err == nil {
				_ = os.Chtimes(blobPath, now, now)
				_ = os.Chtimes(blobPath+".ct", now, now)
				contentType := s.readBlobContentType(sha, data)
				loaded := Entry{
					Body:        data,
					ContentType: contentType,
					ExpiresAt:   now.Add(restoreTTL),
				}
				s.mu.Lock()
				s.items[key] = loaded
				s.mu.Unlock()
				return loaded, true, nil
			}
		}
	}

	// If it's an immutable parsed package entry and not in memory, try loading from disk
	if isEntryKey(key) {
		entryPath := filepath.Join(s.cacheDir, "entries", entryFileName(key))
		data, err := os.ReadFile(entryPath)
		if err == nil {
			_ = os.Chtimes(entryPath, now, now)
			loaded := Entry{
				Body:        data,
				ContentType: "application/json",
				ExpiresAt:   now.Add(restoreTTL),
			}
			s.mu.Lock()
			s.items[key] = loaded
			s.mu.Unlock()
			return loaded, true, nil
		}
	}

	return Entry{}, false, nil
}

// readBlobContentType restores the persisted content type from the sidecar file,
// falling back to sniffing the blob bytes for legacy blobs written without one.
func (s *MemoryStore) readBlobContentType(sha string, data []byte) string {
	if ct, err := os.ReadFile(filepath.Join(s.cacheDir, "blobs", sha+".ct")); err == nil {
		if ct := strings.TrimSpace(string(ct)); ct != "" {
			return ct
		}
	}
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		return "application/gzip"
	}
	if len(data) > 0 && data[0] == '<' {
		return "application/xml"
	}
	return "text/plain"
}

// Put stores an item in cache and optionally writes blobs and parsed entries to disk.
func (s *MemoryStore) Put(ctx context.Context, key string, entry Entry) error {
	s.mu.Lock()
	s.items[key] = entry
	s.mu.Unlock()

	if s.cacheDir == "" {
		return nil
	}

	// Persist blobs to disk atomically
	if isBlobKey(key) {
		sha := extractBlobSha(key)
		if sha != "" {
			blobDir := filepath.Join(s.cacheDir, "blobs")
			blobPath := filepath.Join(blobDir, sha)
			if err := writeFileAtomic(blobDir, blobPath, entry.Body); err != nil {
				log.Printf("store: failed to persist blob %s to disk: %v", sha, err)
			}
			if err := writeFileAtomic(blobDir, blobPath+".ct", []byte(entry.ContentType)); err != nil {
				log.Printf("store: failed to persist blob %s content type: %v", sha, err)
			}
		}
	}

	// Persist immutable parsed package entries to disk atomically
	if isEntryKey(key) {
		entryDir := filepath.Join(s.cacheDir, "entries")
		entryPath := filepath.Join(entryDir, entryFileName(key))
		if err := writeFileAtomic(entryDir, entryPath, entry.Body); err != nil {
			log.Printf("store: failed to persist entry %s to disk: %v", key, err)
		}
	}

	return nil
}

// PruneDisk removes on-disk blobs and parsed entries whose modification time
// exceeds the configured retention periods.
func (s *MemoryStore) PruneDisk(now time.Time) {
	if s.cacheDir == "" {
		return
	}
	s.mu.RLock()
	blobRetention := s.blobRetention
	entryRetention := s.entryRetention
	s.mu.RUnlock()

	pruneDir(filepath.Join(s.cacheDir, "blobs"), blobRetention, now)
	pruneDir(filepath.Join(s.cacheDir, "entries"), entryRetention, now)
}

func pruneDir(dir string, retention time.Duration, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, de := range entries {
		if !de.Type().IsRegular() {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		age := now.Sub(info.ModTime())
		if strings.HasPrefix(de.Name(), ".tmp-") && age < tempFileGracePeriod {
			continue
		}
		if age > retention {
			_ = os.Remove(filepath.Join(dir, de.Name()))
		}
	}
}

// Delete removes an item from cache.
func (s *MemoryStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	delete(s.items, key)
	s.mu.Unlock()
	return nil
}

// ClearRepo removes cached top-level metadata for an owner/repo across both stable and prerelease variants.
func (s *MemoryStore) ClearRepo(ctx context.Context, owner, repo string) error {
	variants := []string{"stable", "prerelease"}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, v := range variants {
		delete(s.items, ReleaseKey(v, owner, repo))
		delete(s.items, InReleaseKey(v, owner, repo))
		delete(s.items, ReleaseGpgKey(v, owner, repo))
		delete(s.items, ReleaseIdsHashKey(v, owner, repo))
		delete(s.items, LastReleaseIdsHashKey(v, owner, repo))
		delete(s.items, RpmSnapshotKey(v, owner, repo))
	}

	return nil
}
