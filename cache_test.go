package doclingclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCacheKey_Deterministic(t *testing.T) {
	src := []Source{NewHTTPSource("https://example.org/a.pdf")}
	opts := ConvertOptions{ToFormats: []OutputFormat{FormatMD, FormatJSON}, DoOCR: Ptr(true)}

	a := CacheKey(src, opts)
	b := CacheKey(src, opts)
	if a != b {
		t.Fatalf("CacheKey not deterministic: %s vs %s", a, b)
	}
	if len(a) != 64 {
		t.Errorf("expected 64-hex-char key, got %d chars", len(a))
	}
}

func TestCacheKey_SensitiveToInputs(t *testing.T) {
	base := []Source{NewHTTPSource("https://example.org/a.pdf")}
	baseOpts := ConvertOptions{ToFormats: []OutputFormat{FormatMD}}
	baseKey := CacheKey(base, baseOpts)

	cases := []struct {
		name string
		src  []Source
		opts ConvertOptions
	}{
		{"different url", []Source{NewHTTPSource("https://example.org/b.pdf")}, baseOpts},
		{"different to_formats", base, ConvertOptions{ToFormats: []OutputFormat{FormatJSON}}},
		{"extra to_format", base, ConvertOptions{ToFormats: []OutputFormat{FormatMD, FormatJSON}}},
		{"toggle ocr", base, ConvertOptions{ToFormats: []OutputFormat{FormatMD}, DoOCR: Ptr(true)}},
		{"different page range", base, ConvertOptions{ToFormats: []OutputFormat{FormatMD}, PageRange: []int{1, 5}}},
		{"zero opts", base, ConvertOptions{}},
	}
	seen := map[string]string{baseKey: "base"}
	for _, tc := range cases {
		k := CacheKey(tc.src, tc.opts)
		if k == baseKey {
			t.Errorf("%s: key collided with base", tc.name)
		}
		if other, ok := seen[k]; ok {
			t.Errorf("%s: key collided with %s", tc.name, other)
		}
		seen[k] = tc.name
	}
}

func TestHashFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(path, []byte("hello docling"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := HashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 64 {
		t.Errorf("expected 64 hex chars, got %d", len(h))
	}
	h2, err := HashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if h != h2 {
		t.Errorf("HashFile not deterministic: %s vs %s", h, h2)
	}
}

func TestSourceForFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "doc.pdf")
	if err := os.WriteFile(path, []byte("pdf-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := SourceForFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Kind() != SourceKindFile {
		t.Errorf("Kind = %q, want file", s.Kind())
	}
	if s.Filename != "doc.pdf" {
		t.Errorf("Filename = %q, want doc.pdf", s.Filename)
	}
	if got := s.Base64String; len(got) != len("sha256:")+64 || got[:7] != "sha256:" {
		t.Errorf("Base64String = %q, want sha256:<64hex>", got)
	}
}

func TestFileCache_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	fc, err := NewFileCache(dir, "vtest")
	if err != nil {
		t.Fatal(err)
	}

	if _, ok, err := fc.Get("missing"); err != nil || ok {
		t.Errorf("Get(missing) = (_, %v, %v), want (false, nil)", ok, err)
	}

	want := &ConvertResponse{
		Status:         "success",
		ProcessingTime: 1.25,
		Document:       Document{Filename: "x.pdf", Contents: []Content{MarkdownContent("# title")}},
	}
	if err := fc.Put("k1", want); err != nil {
		t.Fatal(err)
	}

	got, ok, err := fc.Get("k1")
	if err != nil || !ok {
		t.Fatalf("Get(k1) = (_, %v, %v), want (true, nil)", ok, err)
	}
	if got.Status != want.Status || got.Document.MarkdownContent() != want.Document.MarkdownContent() {
		t.Errorf("roundtrip mismatch: got %+v want %+v", got, want)
	}

	if _, err := os.Stat(filepath.Join(dir, "vtest", "k1.json.zst")); err != nil {
		t.Errorf("expected cache file on disk: %v", err)
	}
}

func TestFileCache_WriteVersionInfo(t *testing.T) {
	dir := t.TempDir()
	fc, err := NewFileCache(dir, "vtest")
	if err != nil {
		t.Fatal(err)
	}
	v := map[string]any{"docling": "1.2.3", "platform": "linux"}
	if err := fc.WriteVersionInfo(v); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "vtest", "server_info.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 {
		t.Error("expected non-empty server_info.json")
	}
}

func TestFileCache_ConcurrentPut(t *testing.T) {
	dir := t.TempDir()
	fc, err := NewFileCache(dir, "v")
	if err != nil {
		t.Fatal(err)
	}
	resp := &ConvertResponse{Status: "success", Document: Document{Filename: "x"}}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fc.Put("same", resp); err != nil {
				t.Errorf("put: %v", err)
			}
		}()
	}
	wg.Wait()

	got, ok, err := fc.Get("same")
	if err != nil || !ok || got.Status != "success" {
		t.Errorf("after concurrent Put: got=%v ok=%v err=%v", got, ok, err)
	}
}

func TestNewFileCache_EmptyRoot(t *testing.T) {
	if _, err := NewFileCache("", "v"); err == nil {
		t.Error("expected error for empty root")
	}
}

func TestVersionHash_Deterministic(t *testing.T) {
	v1 := map[string]any{"a": 1, "b": "x", "c": []int{1, 2}}
	v2 := map[string]any{"c": []int{1, 2}, "a": 1, "b": "x"}

	h1 := versionHash(v1)
	h2 := versionHash(v2)
	if h1 != h2 {
		t.Errorf("versionHash not order-independent: %s vs %s", h1, h2)
	}
	if len(h1) != 12 {
		t.Errorf("expected 12-char hash, got %d", len(h1))
	}

	v3 := map[string]any{"a": 2, "b": "x"}
	if versionHash(v3) == h1 {
		t.Error("versionHash collided across distinct inputs")
	}
}

// The cache key and namespace formats are a contract with entries already on
// disk. If one of these golden values changes, bump cacheLayout (so old
// entries are not misread) and update the value here.
func TestCacheKey_Golden(t *testing.T) {
	got := CacheKey(
		[]Source{NewHTTPSource("https://example.org/a.pdf")},
		ConvertOptions{ToFormats: []OutputFormat{FormatMD}, DoOCR: Ptr(true), PageRange: []int{1, 3}},
	)
	if want := "5a7b569b472e892a509ae6eb5ac1fa0e8a041210c0d463a2b2105517f422a14a"; got != want {
		t.Errorf("CacheKey = %s, want %s (bump cacheLayout if this change is intended)", got, want)
	}
}

func TestCacheNamespace_Golden(t *testing.T) {
	got := cacheNamespace("http://localhost:5001", map[string]any{"docling-serve": "1.0.0"})
	if want := "a62337ffe579"; got != want {
		t.Errorf("cacheNamespace = %s, want %s (bump cacheLayout if this change is intended)", got, want)
	}
}

// versionServer serves /version with the given payload and counts requests.
func versionServer(t *testing.T, payload string, delay time.Duration) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/version" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		hits.Add(1)
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestServerVersion_CachedPerServer(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	srvA, hitsA := versionServer(t, `{"docling-serve":"1.0.0"}`, 0)
	srvB, hitsB := versionServer(t, `{"docling-serve":"2.0.0"}`, 0)

	vA, nsA, err := ServerVersion(ctx, New(srvA.URL), dir)
	if err != nil {
		t.Fatal(err)
	}
	vA2, nsA2, err := ServerVersion(ctx, New(srvA.URL), dir)
	if err != nil {
		t.Fatal(err)
	}
	if hitsA.Load() != 1 {
		t.Errorf("server A /version requests = %d, want 1 (second call should read the file)", hitsA.Load())
	}
	if nsA != nsA2 || vA["docling-serve"] != "1.0.0" || vA2["docling-serve"] != "1.0.0" {
		t.Errorf("A: ns %s/%s, versions %v/%v", nsA, nsA2, vA, vA2)
	}

	// Server B must get its own version and namespace, not A's cached one.
	vB, nsB, err := ServerVersion(ctx, New(srvB.URL), dir)
	if err != nil {
		t.Fatal(err)
	}
	if hitsB.Load() != 1 || vB["docling-serve"] != "2.0.0" {
		t.Errorf("B: hits = %d, version = %v", hitsB.Load(), vB)
	}
	if nsB == nsA {
		t.Error("servers A and B share a namespace")
	}

	files, _ := filepath.Glob(filepath.Join(dir, "server_version-*.json"))
	if len(files) != 2 {
		t.Errorf("version files = %v, want one per server", files)
	}
	if tmp, _ := filepath.Glob(filepath.Join(dir, ".tmp-*")); len(tmp) != 0 {
		t.Errorf("leftover temp files: %v", tmp)
	}
}

func TestServerVersion_SameVersionDifferentServers(t *testing.T) {
	ctx := context.Background()
	srvA, _ := versionServer(t, `{"docling-serve":"1.0.0"}`, 0)
	srvB, _ := versionServer(t, `{"docling-serve":"1.0.0"}`, 0)
	_, nsA, err := ServerVersion(ctx, New(srvA.URL), "")
	if err != nil {
		t.Fatal(err)
	}
	_, nsB, err := ServerVersion(ctx, New(srvB.URL), "")
	if err != nil {
		t.Fatal(err)
	}
	if nsA == nsB {
		t.Error("two servers reporting the same /version share a namespace")
	}
}

func TestServerVersion_RefetchesStaleOrBrokenFile(t *testing.T) {
	srv, hits := versionServer(t, `{"docling-serve":"1.0.0"}`, 0)
	c := New(srv.URL)
	path := versionFilePath("", c.BaseURL) // just the file name
	stale, _ := json.Marshal(cachedVersion{
		FetchedAt: time.Now().Add(-versionTTL - time.Hour),
		ServerURL: c.BaseURL,
		Version:   map[string]any{"docling-serve": "0.9.0"},
	})
	otherServer, _ := json.Marshal(cachedVersion{
		FetchedAt: time.Now(),
		ServerURL: "http://elsewhere:5001",
		Version:   map[string]any{"docling-serve": "0.9.0"},
	})
	cases := map[string][]byte{
		"stale":        stale,
		"broken":       []byte("{not json"),
		"other server": otherServer,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, path), content, 0o600); err != nil {
				t.Fatal(err)
			}
			before := hits.Load()
			v, _, err := ServerVersion(context.Background(), c, dir)
			if err != nil {
				t.Fatal(err)
			}
			if hits.Load() != before+1 || v["docling-serve"] != "1.0.0" {
				t.Errorf("hits +%d, version %v; want a fresh fetch", hits.Load()-before, v)
			}
		})
	}
}

func TestServerVersion_ConcurrentCallsShareOneFetch(t *testing.T) {
	srv, hits := versionServer(t, `{"docling-serve":"1.0.0"}`, 50*time.Millisecond)
	dir := t.TempDir()
	c := New(srv.URL)

	var wg sync.WaitGroup
	namespaces := make([]string, 20)
	for i := range namespaces {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ns, err := ServerVersion(context.Background(), c, dir)
			if err != nil {
				t.Error(err)
			}
			namespaces[i] = ns
		}()
	}
	wg.Wait()
	if n := hits.Load(); n != 1 {
		t.Errorf("/version requests = %d, want 1", n)
	}
	for _, ns := range namespaces {
		if ns != namespaces[0] {
			t.Fatalf("namespaces differ: %v", namespaces)
		}
	}
}

func TestServerVersion_ReturnsSaveError(t *testing.T) {
	srv, _ := versionServer(t, `{"docling-serve":"1.0.0"}`, 0)
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	v, ns, err := ServerVersion(context.Background(), New(srv.URL), notADir)
	if err == nil {
		t.Fatal("expected an error saving the version")
	}
	if v["docling-serve"] != "1.0.0" || ns == "" {
		t.Errorf("version and namespace should still be returned: %v %q", v, ns)
	}
}

func TestServerVersion_FetchError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	v, ns, err := ServerVersion(context.Background(), New(srv.URL), t.TempDir())
	if !IsNotFound(err) || v != nil || ns != "" {
		t.Errorf("got %v, %q, %v; want a 404 and no result", v, ns, err)
	}
}

func TestFileCache_MaxAge(t *testing.T) {
	fc, err := NewFileCache(t.TempDir(), "v")
	if err != nil {
		t.Fatal(err)
	}
	if err := fc.Put("k", &ConvertResponse{Status: StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(fc.path("k"), old, old); err != nil {
		t.Fatal(err)
	}
	for maxAge, wantHit := range map[time.Duration]bool{0: true, time.Hour: false, 3 * time.Hour: true} {
		fc.MaxAge = maxAge
		_, ok, err := fc.Get("k")
		if err != nil || ok != wantHit {
			t.Errorf("MaxAge %v: hit = %v, err = %v; want hit = %v", maxAge, ok, err, wantHit)
		}
	}
}

func TestNewFileCache_PrivateDirs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix permissions")
	}
	root := filepath.Join(t.TempDir(), "cache")
	fc, err := NewFileCache(root, "ns")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, fc.Dir()} {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o700 {
			t.Errorf("%s: mode %o, want 700", dir, perm)
		}
	}
}

func TestDefaultCacheDir(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "/tmp/xdg")
	got, err := DefaultCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	want := "/tmp/xdg/doclingclient"
	if got != want {
		t.Errorf("DefaultCacheDir = %q, want %q", got, want)
	}
}
