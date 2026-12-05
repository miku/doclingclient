package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miku/doclingclient"
)

func TestParseOutputFormats(t *testing.T) {
	cases := []struct {
		name    string
		in      []string
		wantErr bool
	}{
		{"single md", []string{"md"}, false},
		{"all valid", []string{"md", "json", "html", "text", "doctags"}, false},
		{"with whitespace", []string{" md ", "  json"}, false},
		{"unknown format", []string{"pdf"}, true},
		{"yaml is dropped", []string{"yaml"}, true},
		{"vtt is dropped", []string{"vtt"}, true},
		{"mixed valid + invalid", []string{"md", "bogus"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseOutputFormats(tc.in)
			if (err != nil) != tc.wantErr {
				t.Errorf("err=%v, wantErr=%v", err, tc.wantErr)
			}
			if err == nil && len(got) != len(tc.in) {
				t.Errorf("len(got)=%d, want %d", len(got), len(tc.in))
			}
		})
	}
}

func TestValidateStatusFormat(t *testing.T) {
	cases := []struct {
		in      string
		wantErr bool
	}{
		{"text", false},
		{"json", false},
		{"", true},
		{"JSON", true},
		{"yaml", true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			err := validateStatusFormat(tc.in)
			if (err != nil) != tc.wantErr {
				t.Errorf("err=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestSplitComma(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", []string{}},
		{"en", []string{"en"}},
		{"en,de", []string{"en", "de"}},
		{" en , de ", []string{"en", "de"}},
		{"en,,de", []string{"en", "de"}},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got := splitComma(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestParsePageRange(t *testing.T) {
	cases := []struct {
		in      string
		want    []int
		wantErr bool
	}{
		{"3", []int{3, 3}, false},
		{"1-10", []int{1, 10}, false},
		{" 2 - 4 ", []int{2, 4}, false},
		{"5-5", []int{5, 5}, false},
		{"abc", nil, true},
		{"-", nil, true},
		{"1-10abc", nil, true},
		{"3abc", nil, true},
		{"5-1", nil, true},
		{"0", nil, true},
		{"0-3", nil, true},
		{"-5", nil, true},
		{"1-", nil, true},
		{"1-2-3", nil, true},
		{"", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, err := parsePageRange(tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v, wantErr=%v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if len(got) != len(tc.want) || got[0] != tc.want[0] || got[1] != tc.want[1] {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsURL(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"https://example.org/x.pdf", true},
		{"http://localhost:5001", true},
		{"./paper.pdf", false},
		{"/abs/paper.pdf", false},
		{"ftp://example.org/x", false},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			if got := isURL(tc.in); got != tc.want {
				t.Errorf("isURL(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestEnvOr(t *testing.T) {
	t.Setenv("FOO_X", "from-env")
	if got := envOr("FOO_X", "fallback"); got != "from-env" {
		t.Errorf("got %q, want from-env", got)
	}
	t.Setenv("FOO_X", "")
	if got := envOr("FOO_X", "fallback"); got != "fallback" {
		t.Errorf("got %q, want fallback", got)
	}
}

func TestWriteContent(t *testing.T) {
	doc := doclingclient.Document{
		Filename: "x.pdf",
		Contents: []doclingclient.Content{
			doclingclient.MarkdownContent("# hi"),
			doclingclient.JSONContent(`{"a":1}`),
			doclingclient.HTMLContent("<p>hi</p>"),
			doclingclient.TextContent("hi"),
			doclingclient.DoctagsContent("<doc/>"),
		},
	}
	cases := []struct {
		format doclingclient.OutputFormat
		want   string
	}{
		{doclingclient.FormatMD, "# hi"},
		{doclingclient.FormatJSON, `{"a":1}`},
		{doclingclient.FormatHTML, "<p>hi</p>"},
		{doclingclient.FormatText, "hi"},
		{doclingclient.FormatDoctags, "<doc/>"},
	}
	for _, tc := range cases {
		t.Run(string(tc.format), func(t *testing.T) {
			var buf bytes.Buffer
			if err := writeContent(&buf, doc, tc.format); err != nil {
				t.Fatal(err)
			}
			if got := buf.String(); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWriteContent_EmptyContent(t *testing.T) {
	empty := doclingclient.Document{Filename: "x.pdf"}
	for _, f := range []doclingclient.OutputFormat{
		doclingclient.FormatMD, doclingclient.FormatJSON, doclingclient.FormatHTML,
		doclingclient.FormatText, doclingclient.FormatDoctags,
	} {
		t.Run(string(f), func(t *testing.T) {
			var buf bytes.Buffer
			if err := writeContent(&buf, empty, f); err == nil {
				t.Errorf("%s: expected error for empty content", f)
			}
		})
	}
}

func TestWriteContent_UnknownFormat(t *testing.T) {
	var buf bytes.Buffer
	doc := doclingclient.Document{Contents: []doclingclient.Content{doclingclient.MarkdownContent("x")}}
	err := writeContent(&buf, doc, doclingclient.OutputFormat("bogus"))
	if err == nil {
		t.Error("expected error for unknown format")
	}
}

func TestWriteStatus_Text(t *testing.T) {
	resp := &doclingclient.ConvertResponse{
		Status:         "success",
		ProcessingTime: 1.5,
		Document:       doclingclient.Document{Filename: "x.pdf"},
		Errors: []doclingclient.ErrorItem{
			{ComponentType: "pipeline", ModuleName: "ocr", ErrorMessage: "boom"},
		},
	}
	var buf bytes.Buffer
	if err := writeStatus(&buf, resp, true, "text"); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "status=success") || !strings.Contains(out, "source=cached") {
		t.Errorf("missing fields in text status: %q", out)
	}
	if !strings.Contains(out, "[pipeline/ocr] boom") {
		t.Errorf("missing error line: %q", out)
	}
}

func TestFormatExtension(t *testing.T) {
	cases := map[doclingclient.OutputFormat]string{
		doclingclient.FormatMD:              ".md",
		doclingclient.FormatJSON:            ".json",
		doclingclient.FormatHTML:            ".html",
		doclingclient.FormatText:            ".txt",
		doclingclient.FormatDoctags:         ".doctags",
		doclingclient.OutputFormat("bogus"): "",
	}
	for in, want := range cases {
		t.Run(string(in), func(t *testing.T) {
			if got := formatExtension(in); got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func TestWriteOutputs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out")
	doc := doclingclient.Document{
		Filename: "paper.pdf",
		Contents: []doclingclient.Content{
			doclingclient.MarkdownContent("# hi"),
			doclingclient.JSONContent(`{"a":1}`),
			doclingclient.HTMLContent("<p>hi</p>"),
		},
	}
	if err := writeOutputs(dir, doc, []doclingclient.OutputFormat{doclingclient.FormatMD, doclingclient.FormatJSON, doclingclient.FormatHTML}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"paper.md":   "# hi",
		"paper.json": `{"a":1}`,
		"paper.html": "<p>hi</p>",
	}
	for name, body := range want {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Errorf("missing %s: %v", name, err)
			continue
		}
		if string(got) != body {
			t.Errorf("%s: got %q, want %q", name, got, body)
		}
	}
}

func TestWriteOutputs_EmptyContent(t *testing.T) {
	dir := t.TempDir()
	doc := doclingclient.Document{Filename: "x.pdf"}
	if err := writeOutputs(dir, doc, []doclingclient.OutputFormat{doclingclient.FormatMD}); err == nil {
		t.Error("expected error for empty content")
	}
}

func TestWriteOutputs_NothingWrittenWhenAFormatIsMissing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out")
	doc := doclingclient.Document{
		Filename: "paper.pdf",
		Contents: []doclingclient.Content{doclingclient.MarkdownContent("# hi")},
	}
	err := writeOutputs(dir, doc, []doclingclient.OutputFormat{doclingclient.FormatMD, doclingclient.FormatHTML})
	if err == nil {
		t.Fatal("expected error for missing html")
	}
	want := "server returned no html content for " + filepath.Join(dir, "paper.html") + "; no files written"
	if err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("output dir should not exist: %v", err)
	}
}

func TestWriteOutputs_ServerFilenameCannotEscapeDir(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a", "out")
	doc := doclingclient.Document{
		Filename: "../../escaped.pdf",
		Contents: []doclingclient.Content{doclingclient.MarkdownContent("# hi")},
	}
	if err := writeOutputs(dir, doc, []doclingclient.OutputFormat{doclingclient.FormatMD}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "escaped.md")); err != nil {
		t.Errorf("expected escaped.md inside dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "escaped.md")); !os.IsNotExist(err) {
		t.Errorf("file written outside dir: %v", err)
	}
}

func TestOutputBase(t *testing.T) {
	cases := map[string]string{
		"paper.pdf":          "paper",
		"paper.tar.gz":       "paper.tar",
		"noext":              "noext",
		"../../etc/x.pdf":    "x",
		"/abs/path/y.docx":   "y",
		`..\..\win\z.pdf`:    "z",
		"dir/":               "dir",
		"":                   "output",
		".":                  "output",
		"..":                 "output",
		"/":                  "output",
		".pdf":               "output",
		"../..":              "output",
		"a/b/../../..":       "output",
		"ünïcødé name.pdf":   "ünïcødé name",
		"report.v2.final.md": "report.v2.final",
	}
	for in, want := range cases {
		if got := outputBase(in); got != want {
			t.Errorf("outputBase(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseInputFormats(t *testing.T) {
	got, err := parseInputFormats([]string{"pdf", " docx ", ""})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "pdf" || got[1] != "docx" {
		t.Errorf("got %v", got)
	}
	if got, err := parseInputFormats(nil); err != nil || got != nil {
		t.Errorf("nil input: got %v, %v", got, err)
	}
	_, err = parseInputFormats([]string{"pdf", "docxx"})
	if err == nil || !strings.Contains(err.Error(), `"docxx"`) || !strings.Contains(err.Error(), "xml_jats") {
		t.Errorf("err = %v, want invalid format with list of valid ones", err)
	}
}

// fakeServer is a docling-serve stand-in. It answers every endpoint docli
// uses, records the requests it receives, and lets tests change the
// conversion status and response delay between requests.
type fakeServer struct {
	*httptest.Server
	status   atomic.Value // doclingclient.ConversionStatus
	delay    atomic.Int64 // time.Duration before answering a conversion
	converts atomic.Int32

	mu       sync.Mutex
	requests []recordedRequest
}

// recordedRequest is what fakeServer saw of one request.
type recordedRequest struct {
	Method, Path string
	Header       http.Header
	JSON         map[string]any      // body of a JSON request
	Form         map[string][]string // non-file fields of a multipart request
	Files        []string            // names of uploaded files
}

func newFakeServer(t *testing.T, version string) *fakeServer {
	t.Helper()
	fs := &fakeServer{}
	fs.status.Store(doclingclient.StatusSuccess)
	fs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fs.record(t, r)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			select {
			case <-time.After(time.Duration(fs.delay.Load())):
			case <-r.Context().Done():
				return
			}
		}
		switch r.URL.Path {
		case "/health":
			fmt.Fprint(w, `{"status":"ok"}`)
		case "/ready":
			fmt.Fprint(w, `{"status":"ready"}`)
		case "/version":
			fmt.Fprintf(w, `{"docling-serve":%q}`, version)
		case "/v1/convert/source", "/v1/convert/file":
			n := fs.converts.Add(1)
			fmt.Fprintf(w, `{"status":%q,"processing_time":1,"document":{"filename":"x.pdf",`+
				`"md_content":"run %d","json_content":{"run":%d},"html_content":"<p>run %d</p>",`+
				`"text_content":"run %d","doctags_content":"<doctag>run %d</doctag>"}}`,
				fs.status.Load(), n, n, n, n, n)
		case "/v1/chunk/hybrid/source", "/v1/chunk/hybrid/file",
			"/v1/chunk/hierarchical/source", "/v1/chunk/hierarchical/file":
			fmt.Fprint(w, `{"chunks":[`+
				`{"filename":"x.pdf","chunk_index":0,"text":"first","doc_items":[]},`+
				`{"filename":"x.pdf","chunk_index":1,"text":"second","doc_items":[]}],`+
				`"documents":[],"processing_time":1}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fs.Close)
	return fs
}

func (fs *fakeServer) record(t *testing.T, r *http.Request) {
	rec := recordedRequest{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone()}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch mediaType {
	case "application/json":
		if err := json.NewDecoder(r.Body).Decode(&rec.JSON); err != nil {
			t.Errorf("fake server: decoding JSON body: %v", err)
		}
	case "multipart/form-data":
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			t.Errorf("fake server: parsing multipart body: %v", err)
			break
		}
		rec.Form = r.MultipartForm.Value
		for _, fhs := range r.MultipartForm.File {
			for _, fh := range fhs {
				rec.Files = append(rec.Files, fh.Filename)
			}
		}
	}
	fs.mu.Lock()
	fs.requests = append(fs.requests, rec)
	fs.mu.Unlock()
}

// last returns the most recent request to path.
func (fs *fakeServer) last(t *testing.T, path string) recordedRequest {
	t.Helper()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for i := len(fs.requests) - 1; i >= 0; i-- {
		if fs.requests[i].Path == path {
			return fs.requests[i]
		}
	}
	t.Fatalf("no request to %s", path)
	return recordedRequest{}
}

const testURL = "https://example.org/x.pdf"

func convertCached(t *testing.T, srv *fakeServer, cs cacheSettings) (*doclingclient.ConvertResponse, bool) {
	t.Helper()
	var warnings bytes.Buffer
	resp, cached, err := runConvertCached(context.Background(), doclingclient.New(srv.URL), testURL, doclingclient.ConvertOptions{}, cs, &warnings)
	if err != nil {
		t.Fatal(err)
	}
	if warnings.Len() > 0 {
		t.Errorf("unexpected cache warnings: %s", warnings.String())
	}
	return resp, cached
}

func TestRunConvertCached_FailuresAreNotCached(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	cs := cacheSettings{dir: t.TempDir()}

	srv.status.Store(doclingclient.StatusFailure)
	for range 2 {
		if _, cached := convertCached(t, srv, cs); cached {
			t.Fatal("a failure was served from cache")
		}
	}
	if n := srv.converts.Load(); n != 2 {
		t.Errorf("conversions = %d, want 2", n)
	}

	srv.status.Store(doclingclient.StatusSuccess)
	convertCached(t, srv, cs)
	resp, cached := convertCached(t, srv, cs)
	if !cached || resp.Document.MarkdownContent() != "run 3" {
		t.Errorf("cached = %v, md = %q; want the 3rd (successful) run from cache", cached, resp.Document.MarkdownContent())
	}
}

func TestRunConvertCached_PartialSuccessIsCached(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	srv.status.Store(doclingclient.StatusPartialSuccess)
	cs := cacheSettings{dir: t.TempDir()}
	convertCached(t, srv, cs)
	if _, cached := convertCached(t, srv, cs); !cached {
		t.Error("partial_success should be cached")
	}
}

func TestRunConvertCached_MaxAge(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	cs := cacheSettings{dir: t.TempDir()}
	convertCached(t, srv, cs)

	entries, _ := filepath.Glob(filepath.Join(cs.dir, "*", "*.json.zst"))
	if len(entries) != 1 {
		t.Fatalf("cache entries = %v, want 1", entries)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(entries[0], old, old); err != nil {
		t.Fatal(err)
	}

	cs.maxAge = 3 * time.Hour
	if _, cached := convertCached(t, srv, cs); !cached {
		t.Error("entry younger than --max-age should be served from cache")
	}
	cs.maxAge = time.Hour
	if _, cached := convertCached(t, srv, cs); cached {
		t.Error("entry older than --max-age should be converted again")
	}
	if n := srv.converts.Load(); n != 2 {
		t.Errorf("conversions = %d, want 2", n)
	}
}

func TestRunConvertCached_ServersDoNotShareResults(t *testing.T) {
	dir := t.TempDir()
	a := newFakeServer(t, "1.0.0")
	b := newFakeServer(t, "1.0.0") // same version, different server
	convertCached(t, a, cacheSettings{dir: dir})
	if _, cached := convertCached(t, b, cacheSettings{dir: dir}); cached {
		t.Error("server B was served server A's cached result")
	}
	if a.converts.Load() != 1 || b.converts.Load() != 1 {
		t.Errorf("conversions A=%d B=%d, want 1 each", a.converts.Load(), b.converts.Load())
	}
}

func TestWriteOutputs_FallbackBasename(t *testing.T) {
	dir := t.TempDir()
	doc := doclingclient.Document{Contents: []doclingclient.Content{doclingclient.MarkdownContent("# hi")}}
	if err := writeOutputs(dir, doc, []doclingclient.OutputFormat{doclingclient.FormatMD}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "output.md")); err != nil {
		t.Errorf("expected output.md fallback: %v", err)
	}
}

func TestWriteStatus_JSON(t *testing.T) {
	resp := &doclingclient.ConvertResponse{
		Status:         "success",
		ProcessingTime: 1.5,
		Document:       doclingclient.Document{Filename: "x.pdf"},
	}
	var buf bytes.Buffer
	if err := writeStatus(&buf, resp, false, "json"); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Status         string                    `json:"status"`
		ProcessingTime float64                   `json:"processing_time"`
		Source         string                    `json:"source"`
		Filename       string                    `json:"filename"`
		Errors         []doclingclient.ErrorItem `json:"errors"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, buf.String())
	}
	if got.Status != "success" || got.Source != "fresh" || got.Filename != "x.pdf" {
		t.Errorf("decoded mismatch: %+v", got)
	}
	if got.Errors == nil {
		t.Error("errors should be [] not null when empty")
	}
}
