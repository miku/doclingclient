package doclingclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const validation422 = `{"detail":[` +
	`{"type":"enum","loc":["body","options","to_formats",0],"msg":"Input should be 'md' or 'json'","input":"mdx"},` +
	`{"type":"missing","loc":["body","sources"],"msg":"Field required"}]}`

func TestAPIError_Detail(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"validation list", validation422,
			"body.options.to_formats.0: Input should be 'md' or 'json'; body.sources: Field required"},
		{"string detail", `{"detail":"Not Found"}`, "Not Found"},
		{"no location", `{"detail":[{"msg":"bad"}]}`, "bad"},
		{"not json", "oops", ""},
		{"no detail", `{"error":"x"}`, ""},
		{"object detail", `{"detail":{"a":1}}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := (&APIError{Body: tc.body}).Detail(); got != tc.want {
				t.Errorf("Detail() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAPIError_RequestContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "req-42")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(validation422))
	}))
	defer srv.Close()

	_, err := New(srv.URL).ConvertURL(context.Background(), "https://example.org/x.pdf", ConvertOptions{})
	apiErr, ok := AsAPIError(fmt.Errorf("wrapped: %w", err))
	if !ok {
		t.Fatalf("want *APIError, got %T: %v", err, err)
	}
	if apiErr.Method != "POST" || apiErr.Path != "/v1/convert/source" {
		t.Errorf("Method/Path = %q %q", apiErr.Method, apiErr.Path)
	}
	if got := apiErr.Header.Get("X-Request-Id"); got != "req-42" {
		t.Errorf("X-Request-Id = %q", got)
	}
	want := "doclingclient: POST " + srv.URL + "/v1/convert/source: HTTP 422: body.options.to_formats.0: Input should be 'md' or 'json'; body.sources: Field required"
	if err.Error() != want {
		t.Errorf("Error() =\n  %s\nwant\n  %s", err, want)
	}
}

func TestAPIError_HTMLBodyOnOneLine(t *testing.T) {
	e := &APIError{Status: 502, Method: "GET", Path: "/health", Body: "<html>\n  <body>\n\tBad   gateway\n  </body>\n</html>\n"}
	want := "doclingclient: GET /health: HTTP 502: <html> <body> Bad gateway </body> </html>"
	if e.Error() != want {
		t.Errorf("Error() = %q, want %q", e.Error(), want)
	}
	if !strings.Contains(e.Body, "\n") {
		t.Error("Body should stay raw")
	}
}

func TestAPIError_URLPasswordRedacted(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	withPassword := strings.Replace(srv.URL, "http://", "http://user:s3cret@", 1)
	_, err := New(withPassword).Health(context.Background())
	if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "user:xxxxx@") {
		t.Errorf("Error() = %v, want the password redacted", err)
	}
}

func TestIsNotFound(t *testing.T) {
	if !IsNotFound(fmt.Errorf("x: %w", &APIError{Status: 404})) {
		t.Error("wrapped 404 not detected")
	}
	if IsNotFound(&APIError{Status: 500}) || IsNotFound(errors.New("404")) || IsNotFound(nil) {
		t.Error("false positive")
	}
}

// serve returns a server that answers every request with the given content
// type and body, and counts the requests it receives.
func serve(t *testing.T, contentType, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func wantUnexpected(t *testing.T, err error) *UnexpectedResponseError {
	t.Helper()
	var ue *UnexpectedResponseError
	if !errors.As(err, &ue) {
		t.Fatalf("want *UnexpectedResponseError, got %T: %v", err, err)
	}
	return ue
}

func TestUnexpectedResponse_HTMLFromProxy(t *testing.T) {
	srv, _ := serve(t, "text/html", "<html>login required</html>")
	_, err := New(srv.URL).ConvertURL(context.Background(), "https://example.org/x.pdf", ConvertOptions{})
	ue := wantUnexpected(t, err)
	want := "doclingclient: POST " + srv.URL + `/v1/convert/source: 200 OK: unexpected content type "text/html" (want application/json); body starts: "<html>login required</html>"`
	if err.Error() != want {
		t.Errorf("Error() =\n  %s\nwant\n  %s", err, want)
	}
	var syntaxErr *json.SyntaxError
	if !errors.As(ue, &syntaxErr) {
		t.Errorf("Unwrap should expose the JSON error, got %v", ue.Err)
	}
}

func TestUnexpectedResponse_InvalidJSON(t *testing.T) {
	srv, _ := serve(t, "application/json", `{"status":`)
	_, err := New(srv.URL).Health(context.Background())
	ue := wantUnexpected(t, err)
	if !strings.HasPrefix(ue.Reason, "invalid JSON: ") {
		t.Errorf("Reason = %q", ue.Reason)
	}
}

func TestUnexpectedResponse_Zip(t *testing.T) {
	srv, _ := serve(t, "application/zip", "PK\x03\x04binary")
	_, err := New(srv.URL).ChunkHybridURL(context.Background(), ChunkHybridURLRequest{
		Sources: []Source{NewHTTPSource("https://example.org/x.pdf")},
	})
	ue := wantUnexpected(t, err)
	if !strings.Contains(ue.Reason, "zip archive") || ue.Body != "" {
		t.Errorf("Reason = %q, Body = %q", ue.Reason, ue.Body)
	}
}

func TestUnexpectedResponse_ConvertWithoutStatus(t *testing.T) {
	srv, _ := serve(t, "application/json", `{"something":"else"}`)
	_, err := New(srv.URL).ConvertURL(context.Background(), "https://example.org/x.pdf", ConvertOptions{})
	ue := wantUnexpected(t, err)
	if !strings.Contains(ue.Reason, `no "status" field`) {
		t.Errorf("Reason = %q", ue.Reason)
	}
}

func TestUnexpectedResponse_ChunkWithoutChunks(t *testing.T) {
	srv, _ := serve(t, "application/json", `{"processing_time":1}`)
	_, err := New(srv.URL).ChunkHybridURL(context.Background(), ChunkHybridURLRequest{
		Sources: []Source{NewHTTPSource("https://example.org/x.pdf")},
	})
	ue := wantUnexpected(t, err)
	if !strings.Contains(ue.Reason, `no "chunks" field`) {
		t.Errorf("Reason = %q", ue.Reason)
	}
}

func TestChunk_EmptyChunksIsNotAnError(t *testing.T) {
	srv, _ := serve(t, "application/json", `{"chunks":[],"documents":[],"processing_time":1}`)
	resp, err := New(srv.URL).ChunkHybridURL(context.Background(), ChunkHybridURLRequest{
		Sources: []Source{NewHTTPSource("https://example.org/x.pdf")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Chunks) != 0 {
		t.Errorf("chunks = %v", resp.Chunks)
	}
}

func TestProcessURL_TargetSummary(t *testing.T) {
	cases := []struct {
		name                 string
		body                 string
		errPartial, errFatal string // want Err(true), Err(false); "" = nil
	}{
		{"all succeeded",
			`{"processing_time":1.5,"num_converted":2,"num_succeeded":2,"num_failed":0}`, "", ""},
		{"some failed",
			`{"processing_time":1.5,"num_converted":2,"num_succeeded":1,"num_failed":1}`,
			"doclingclient: conversion partial_success: 1 of 2 documents failed", ""},
		{"all failed",
			`{"processing_time":1.5,"num_converted":2,"num_succeeded":0,"num_failed":2}`,
			"doclingclient: conversion failure: 2 of 2 documents failed",
			"doclingclient: conversion failure: 2 of 2 documents failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := serve(t, "application/json", tc.body)
			resp, err := New(srv.URL).ProcessURL(context.Background(), ProcessURLRequest{
				Sources: []Source{NewHTTPSource("https://example.org/x.pdf")},
				Target:  PutTarget{URL: "https://sink.example/r"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if resp.Summary == nil || resp.Summary.NumConverted != 2 || resp.ProcessingTime != 1.5 {
				t.Fatalf("resp = %+v, Summary = %+v", resp, resp.Summary)
			}
			for partial, want := range map[bool]string{true: tc.errPartial, false: tc.errFatal} {
				got := ""
				if err := resp.Err(partial); err != nil {
					got = err.Error()
				}
				if got != want {
					t.Errorf("Err(%v) = %q, want %q", partial, got, want)
				}
			}
		})
	}
}

func TestZipTargetsRejectedBeforeSending(t *testing.T) {
	srv, hits := serve(t, "application/json", `{"status":"success"}`)
	c := New(srv.URL)
	ctx := context.Background()

	_, err := c.ProcessURL(ctx, ProcessURLRequest{
		Sources: []Source{NewHTTPSource("https://example.org/x.pdf")},
		Target:  ZipTarget{},
	})
	if err == nil || !strings.Contains(err.Error(), "zip") {
		t.Errorf("ProcessURL(ZipTarget) err = %v", err)
	}
	_, err = c.ProcessFile(ctx, ProcessFileRequest{
		Files:      []File{FileReader{Filename: "x.pdf", Reader: strings.NewReader("pdf")}},
		TargetType: TargetTypeZip,
	})
	if err == nil || !strings.Contains(err.Error(), "zip") {
		t.Errorf("ProcessFile(TargetTypeZip) err = %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("server received %d requests, want 0", n)
	}
}
