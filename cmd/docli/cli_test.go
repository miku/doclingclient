package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/miku/doclingclient"
)

// runCLI runs docli with args, as main would, and returns its output and
// exit status. The DOCLING_* variables and the XDG cache are isolated from
// the developer's environment; env sets variables for this run.
func runCLI(t *testing.T, env map[string]string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	for _, k := range []string{"DOCLING_SERVER", "DOCLING_API_KEY", "DOCLING_TENANT_ID", "DOCLING_CACHE_DIR", "DOCLING_TIMEOUT"} {
		t.Setenv(k, "")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for k, v := range env {
		t.Setenv(k, v)
	}
	var out, errOut bytes.Buffer
	code = run(context.Background(), args, &out, &errOut)
	return out.String(), errOut.String(), code
}

func TestCLI_ConvertURLToStdout(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	stdout, stderr, code := runCLI(t, nil, "-s", srv.URL, "convert", "--no-cache", testURL)
	if code != 0 || stdout != "run 1" || stderr != "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	req := srv.last(t, "/v1/convert/source")
	opts, _ := req.JSON["options"].(map[string]any)
	want := map[string]any{"to_formats": []any{"md"}, "image_export_mode": "placeholder"}
	if !reflect.DeepEqual(opts, want) {
		t.Errorf("options = %v, want %v (only the CLI's own defaults)", opts, want)
	}
}

func TestCLI_ConvertFileSendsFlagsAsFormFields(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	path := filepath.Join(t.TempDir(), "paper.pdf")
	if err := os.WriteFile(path, []byte("%PDF-fake"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runCLI(t, nil, "-s", srv.URL, "convert", "--no-cache",
		"--to", "md", "--to", "json,md",
		"--ocr-lang", "en", "--ocr-lang", "de, fr",
		"--from", "pdf", "--pages", "2-3", "--ocr=false",
		path)
	if code != 0 || stdout != "run 1" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if want := "docli: only \"md\" written to stdout (2 formats requested); pass --output <dir> to write all\n"; stderr != want {
		t.Errorf("stderr = %q, want %q", stderr, want)
	}
	req := srv.last(t, "/v1/convert/file")
	want := map[string][]string{
		"to_formats":        {"md", "json"},
		"ocr_lang":          {"en", "de", "fr"},
		"from_formats":      {"pdf"},
		"page_range":        {"2", "3"},
		"do_ocr":            {"false"},
		"image_export_mode": {"placeholder"},
	}
	if !reflect.DeepEqual(req.Form, want) {
		t.Errorf("form = %v\nwant   %v", req.Form, want)
	}
	if !reflect.DeepEqual(req.Files, []string{"paper.pdf"}) {
		t.Errorf("files = %v", req.Files)
	}
}

func TestCLI_ConvertOutputDir(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	dir := filepath.Join(t.TempDir(), "out")
	stdout, stderr, code := runCLI(t, nil, "-s", srv.URL, "convert", "--no-cache", "--to", "md,json,md", "--output", dir, testURL)
	if code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	for name, want := range map[string]string{"x.md": "run 1", "x.json": `{"run":1}`} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("output dir has %d files, want 2", len(entries))
	}
}

// The --status line is meant for scripts, so its exact format is part of
// the CLI's contract.
func TestCLI_StatusOutputIsStable(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	cacheDir := t.TempDir()
	convert := func(extra ...string) string {
		t.Helper()
		args := append([]string{"-s", srv.URL, "convert", "--status", "--cache-dir", cacheDir}, extra...)
		_, stderr, code := runCLI(t, nil, append(args, testURL)...)
		if code != 0 {
			t.Fatalf("code=%d stderr=%q", code, stderr)
		}
		return stderr
	}
	if got, want := convert(), "status=success processing_time=1.00s source=fresh\n"; got != want {
		t.Errorf("first run: %q, want %q", got, want)
	}
	if got, want := convert(), "status=success processing_time=1.00s source=cached\n"; got != want {
		t.Errorf("second run: %q, want %q", got, want)
	}
	want := `{"status":"success","processing_time":1,"source":"cached","filename":"x.pdf","errors":[]}` + "\n"
	if got := convert("--status-format", "json"); got != want {
		t.Errorf("json: %q, want %q", got, want)
	}
}

func TestCLI_ConversionFailureExitsNonZero(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	srv.status.Store(doclingclient.StatusFailure)
	stdout, stderr, code := runCLI(t, nil, "-s", srv.URL, "convert", "--no-cache", testURL)
	if code != 1 || stdout != "" || stderr != "docli: doclingclient: conversion failure with no error details\n" {
		t.Errorf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestCLI_Chunk(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")

	stdout, stderr, code := runCLI(t, nil, "-s", srv.URL, "chunk", "--max-tokens", "512", testURL)
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"text":"first"`) || !strings.Contains(lines[1], `"text":"second"`) {
		t.Errorf("stdout = %q, want two JSONL chunks", stdout)
	}
	req := srv.last(t, "/v1/chunk/hybrid/source")
	if got := req.JSON["chunking_options"]; !reflect.DeepEqual(got, map[string]any{"max_tokens": float64(512)}) {
		t.Errorf("chunking_options = %v, want only max_tokens", got)
	}

	path := filepath.Join(t.TempDir(), "x.pdf")
	if err := os.WriteFile(path, []byte("%PDF-fake"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code = runCLI(t, nil, "-s", srv.URL, "chunk", "--chunker", "hierarchical", "--pretty", path)
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	var resp doclingclient.ChunkResponse
	if err := json.Unmarshal([]byte(stdout), &resp); err != nil || len(resp.Chunks) != 2 {
		t.Errorf("--pretty output = %q (%v), want the full response", stdout, err)
	}
	if req := srv.last(t, "/v1/chunk/hierarchical/file"); !reflect.DeepEqual(req.Files, []string{"x.pdf"}) {
		t.Errorf("files = %v", req.Files)
	}
}

func TestCLI_HealthReadyVersion(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	for cmd, want := range map[string]string{
		"health":  "ok\n",
		"ready":   "ready\n",
		"version": "{\n  \"docling-serve\": \"1.0.0\"\n}\n",
	} {
		stdout, stderr, code := runCLI(t, nil, "-s", srv.URL, cmd)
		if code != 0 || stdout != want || stderr != "" {
			t.Errorf("%s: code=%d stdout=%q stderr=%q", cmd, code, stdout, stderr)
		}
	}
}

func TestCLI_ServerWithoutScheme(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	hostPort := strings.TrimPrefix(srv.URL, "http://")
	if stdout, stderr, code := runCLI(t, nil, "-s", hostPort, "health"); code != 0 || stdout != "ok\n" {
		t.Errorf("-s %s: code=%d stdout=%q stderr=%q", hostPort, code, stdout, stderr)
	}
	for _, bad := range []string{"http://", "ftp://example.org", "http:///path"} {
		_, stderr, code := runCLI(t, nil, "-s", bad, "health")
		if code != 1 || !strings.Contains(stderr, "invalid --server") {
			t.Errorf("-s %q: code=%d stderr=%q", bad, code, stderr)
		}
	}
}

func TestCLI_ErrorsNameTheServer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	_, stderr, code := runCLI(t, nil, "-s", srv.URL, "health")
	if want := "docli: doclingclient: GET " + srv.URL + "/health: HTTP 404"; code != 1 || !strings.HasPrefix(stderr, want) {
		t.Errorf("code=%d stderr=%q, want prefix %q", code, stderr, want)
	}
}

func TestCLI_MissingLocalFile(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	_, stderr, code := runCLI(t, nil, "-s", srv.URL, "convert", "--no-cache", "missing-file.pdf")
	if code != 1 || !strings.Contains(stderr, "missing-file.pdf") {
		t.Errorf("code=%d stderr=%q", code, stderr)
	}
}

func TestCLI_Timeout(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	srv.delay.Store(int64(5 * time.Second))
	cases := []struct {
		name string
		env  map[string]string
		args []string
	}{
		{"flag", nil, []string{"--timeout", "100ms"}},
		{"env", map[string]string{"DOCLING_TIMEOUT": "100ms"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			args := append(append([]string{"-s", srv.URL}, tc.args...), "convert", "--no-cache", testURL)
			_, stderr, code := runCLI(t, tc.env, args...)
			if code != 1 || !strings.Contains(stderr, "raise the limit with --timeout") {
				t.Errorf("code=%d stderr=%q", code, stderr)
			}
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Errorf("took %s; the timeout did not apply", elapsed)
			}
		})
	}
}

func TestCLI_InvalidTimeout(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	if _, stderr, code := runCLI(t, map[string]string{"DOCLING_TIMEOUT": "5"}, "-s", srv.URL, "health"); code != 1 || !strings.Contains(stderr, "invalid DOCLING_TIMEOUT") {
		t.Errorf("bad env: code=%d stderr=%q", code, stderr)
	}
	if _, stderr, code := runCLI(t, nil, "-s", srv.URL, "--timeout", "-1s", "health"); code != 1 || !strings.Contains(stderr, "must not be negative") {
		t.Errorf("negative: code=%d stderr=%q", code, stderr)
	}
	// The flag wins over a broken env value.
	if _, stderr, code := runCLI(t, map[string]string{"DOCLING_TIMEOUT": "bogus"}, "-s", srv.URL, "--timeout", "10s", "health"); code != 0 {
		t.Errorf("flag over env: code=%d stderr=%q", code, stderr)
	}
}

func TestCLI_APIKeyFromEnvIsSentButNotShownInHelp(t *testing.T) {
	srv := newFakeServer(t, "1.0.0")
	env := map[string]string{"DOCLING_API_KEY": "sk-from-env"}

	stdout, _, code := runCLI(t, env, "--help")
	if code != 0 || strings.Contains(stdout, "sk-from-env") {
		t.Errorf("help shows the API key (code=%d):\n%s", code, stdout)
	}
	if _, stderr, code := runCLI(t, env, "-s", srv.URL, "health"); code != 0 {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if got := srv.last(t, "/health").Header.Get("X-Api-Key"); got != "sk-from-env" {
		t.Errorf("X-Api-Key = %q, want the env value", got)
	}
	if _, stderr, code := runCLI(t, env, "-s", srv.URL, "-K", "sk-flag", "health"); code != 0 {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if got := srv.last(t, "/health").Header.Get("X-Api-Key"); got != "sk-flag" {
		t.Errorf("X-Api-Key = %q, want the flag value", got)
	}
}

func TestCLI_UsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"convert"},
		{"convert", "--bogus", testURL},
		{"convert", "--pages", "0", testURL},
		{"convert", "--to", "pdf", testURL},
		{"nope"},
	} {
		stdout, stderr, code := runCLI(t, nil, args...)
		if code != 1 || stdout != "" || !strings.HasPrefix(stderr, "docli: ") {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}
