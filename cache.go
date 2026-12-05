package doclingclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Cache stores and retrieves ConvertResponse payloads keyed by an opaque
// string. Implementations must be safe for concurrent use across goroutines
// within a process. Cross-process atomicity is provided by FileCache via
// rename-on-write.
type Cache interface {
	Get(key string) (resp *ConvertResponse, ok bool, err error)
	Put(key string, resp *ConvertResponse) error
}

// CacheKey returns a stable hex SHA-256 of the inputs that influence the
// conversion output. For local files, pass a synthetic Source whose
// Base64String is "sha256:<filehash>" instead of the actual base64 — see
// SourceForFile.
func CacheKey(sources []Source, opts ConvertOptions) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct {
		Sources []Source       `json:"sources"`
		Options ConvertOptions `json:"options,omitzero"`
	}{sources, opts})
	return hex.EncodeToString(h.Sum(nil))
}

// HashFile returns a hex SHA-256 of the file at path. Used to fingerprint
// local files for cache keys without base64-encoding them.
func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SourceForFile builds a synthetic FileSource for a local file suitable for
// CacheKey. It does NOT read the file contents into the Source — only its
// hash. Use this when keying a cache; for actual upload, use ConvertPath.
func SourceForFile(path string) (FileSource, error) {
	h, err := HashFile(path)
	if err != nil {
		return FileSource{}, err
	}
	return FileSource{
		Filename:     filepath.Base(path),
		Base64String: "sha256:" + h,
	}, nil
}

// DefaultCacheDir returns the XDG cache directory for doclingclient (typically
// ~/.cache/doclingclient or $XDG_CACHE_HOME/doclingclient).
func DefaultCacheDir() (string, error) {
	if dir := os.Getenv("XDG_CACHE_HOME"); dir != "" {
		return filepath.Join(dir, "doclingclient"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cache", "doclingclient"), nil
}

// FileCache stores ConvertResponse payloads as zstd-compressed JSON in
// <Root>/<Version>/<key>.json.zst. Version is intended to be the namespace
// returned by ServerVersion, so that each server, and each release of it,
// gets its own namespace without invalidating older ones — useful for
// diffing or pruning by version.
type FileCache struct {
	Root    string
	Version string
	// MaxAge, when positive, makes Get ignore entries written longer ago
	// than this. Zero keeps entries forever.
	MaxAge time.Duration
}

// NewFileCache prepares the namespace directory and returns a FileCache.
// Directories it creates are private to the user (mode 0700).
func NewFileCache(root, version string) (*FileCache, error) {
	if root == "" {
		return nil, fmt.Errorf("doclingclient: cache root is empty")
	}
	if version == "" {
		version = "unknown"
	}
	dir := filepath.Join(root, version)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("doclingclient: cache: %w", err)
	}
	return &FileCache{Root: root, Version: version}, nil
}

// Dir returns the namespace directory (<Root>/<Version>).
func (c *FileCache) Dir() string { return filepath.Join(c.Root, c.Version) }

func (c *FileCache) path(key string) string {
	return filepath.Join(c.Dir(), key+".json.zst")
}

// Get returns the cached ConvertResponse for key, if any. With MaxAge set,
// an entry older than MaxAge counts as missing.
func (c *FileCache) Get(key string) (*ConvertResponse, bool, error) {
	f, err := os.Open(c.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()

	if c.MaxAge > 0 {
		fi, err := f.Stat()
		if err != nil {
			return nil, false, err
		}
		if time.Since(fi.ModTime()) > c.MaxAge {
			return nil, false, nil
		}
	}

	dec, err := zstd.NewReader(f)
	if err != nil {
		return nil, false, err
	}
	defer dec.Close()

	var resp ConvertResponse
	if err := json.NewDecoder(dec).Decode(&resp); err != nil {
		return nil, false, fmt.Errorf("doclingclient: cache decode: %w", err)
	}
	return &resp, true, nil
}

// Put writes resp under key, replacing any existing entry atomically.
func (c *FileCache) Put(key string, resp *ConvertResponse) error {
	final := c.path(key)
	tmp, err := os.CreateTemp(filepath.Dir(final), ".tmp-*.zst")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	enc, err := zstd.NewWriter(tmp)
	if err != nil {
		cleanup()
		return err
	}
	if err := json.NewEncoder(enc).Encode(resp); err != nil {
		_ = enc.Close()
		cleanup()
		return err
	}
	if err := enc.Close(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, final); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// writeFileAtomic writes data to path through a temporary file and a rename,
// so a concurrent reader sees the old file or the new one, never a partial
// one. The file gets mode 0600.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// cacheLayout is mixed into every namespace ServerVersion returns. Bump it
// whenever CacheKey or the stored entry format changes, so entries written
// under the old scheme are never read under the new one.
const cacheLayout = "v1"

// versionTTL bounds how long a cached /version result is reused before being
// refreshed. Long enough to make CLI invocations cheap, short enough to pick
// up a new server release within a day.
const versionTTL = 24 * time.Hour

type cachedVersion struct {
	FetchedAt time.Time      `json:"fetched_at"`
	ServerURL string         `json:"server_url"`
	Version   map[string]any `json:"version"`
}

// versionLocks holds a one-slot semaphore per version file, so concurrent
// ServerVersion calls for the same server make a single /version request.
var versionLocks sync.Map // path → chan struct{}

// ServerVersion returns the docling-serve /version payload and a short hash
// to use as the FileCache namespace. The namespace covers the server URL
// (c.BaseURL), its /version output and the cache layout, so two servers
// never share cached results and a server upgrade starts a fresh namespace.
//
// When cacheDir is set, the /version result is kept in
// <cacheDir>/server_version-<hash of server URL>.json for up to 24 h, to
// save a round trip per call; concurrent calls for one server share a
// single request. If the result was fetched but could not be saved,
// ServerVersion returns it together with the error.
func ServerVersion(ctx context.Context, c *Client, cacheDir string) (map[string]any, string, error) {
	if cacheDir == "" {
		v, err := c.Version(ctx)
		if err != nil {
			return nil, "", err
		}
		return v, cacheNamespace(c.BaseURL, v), nil
	}

	path := versionFilePath(cacheDir, c.BaseURL)
	l, _ := versionLocks.LoadOrStore(path, make(chan struct{}, 1))
	sem := l.(chan struct{})
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}

	if v, ok := readCachedVersion(path, c.BaseURL); ok {
		return v, cacheNamespace(c.BaseURL, v), nil
	}
	v, err := c.Version(ctx)
	if err != nil {
		return nil, "", err
	}
	ns := cacheNamespace(c.BaseURL, v)
	if err := writeCachedVersion(path, c.BaseURL, v); err != nil {
		return v, ns, fmt.Errorf("doclingclient: saving server version: %w", err)
	}
	return v, ns, nil
}

// versionFilePath returns where the /version result of serverURL is cached.
func versionFilePath(cacheDir, serverURL string) string {
	sum := sha256.Sum256([]byte(serverURL))
	return filepath.Join(cacheDir, "server_version-"+hex.EncodeToString(sum[:])[:12]+".json")
}

// cacheNamespace derives the FileCache namespace for a server and its
// /version output.
func cacheNamespace(serverURL string, v map[string]any) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s", cacheLayout, serverURL, versionHash(v))
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func readCachedVersion(path, serverURL string) (map[string]any, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var cv cachedVersion
	if err := json.Unmarshal(b, &cv); err != nil {
		return nil, false
	}
	if cv.ServerURL != serverURL || cv.Version == nil {
		return nil, false
	}
	if age := time.Since(cv.FetchedAt); age < 0 || age > versionTTL {
		return nil, false
	}
	return cv.Version, true
}

func writeCachedVersion(path, serverURL string, v map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(cachedVersion{FetchedAt: time.Now(), ServerURL: serverURL, Version: v})
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b)
}

// versionHash produces a deterministic short hex digest of a version map.
// Order-independent across map iteration: keys are sorted before hashing.
func versionHash(v map[string]any) string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		vb, _ := json.Marshal(v[k])
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write(vb)
		_, _ = h.Write([]byte{';'})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// WriteVersionInfo records the full version map alongside cached results, so
// `cat <cache-dir>/<hash>/server_info.json` reveals which server build that
// namespace corresponds to.
func (c *FileCache) WriteVersionInfo(v map[string]any) error {
	if v == nil {
		return nil
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(c.Dir(), "server_info.json"), b)
}
