// Package doclingclient is a small, idiomatic client for a docling-serve
// instance. It targets the core conversion endpoints (/v1/convert/source and
// /v1/convert/file) and a few status routes.
package doclingclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// maxErrorBody caps how much of a non-2xx response body is read into an
// APIError, so a large error page from a proxy cannot exhaust memory.
const maxErrorBody = 64 << 10

// DefaultBaseURL is the default docling-serve endpoint when running locally.
const DefaultBaseURL = "http://localhost:5001"

// Client talks to a docling-serve instance. The zero value is not usable;
// construct one with New.
type Client struct {
	// BaseURL is the docling-serve root, e.g. "http://localhost:5001".
	BaseURL string
	// HTTPClient is used for all requests. Defaults to a client with a 5 minute
	// timeout, since document conversion can take a while.
	HTTPClient *http.Client
	// APIKey, when set, is sent as the X-Api-Key header.
	APIKey string
	// TenantID, when set, is sent as the X-Tenant-Id header.
	TenantID string
	// UserAgent overrides the default user agent string.
	UserAgent string

	// timeout is set by WithTimeout and applied once all options have run,
	// so the result does not depend on option order.
	timeout *time.Duration
}

// Option configures a Client at construction time. Pass options to New.
type Option func(*Client)

// WithAPIKey sets the X-Api-Key header sent on every request.
func WithAPIKey(key string) Option { return func(c *Client) { c.APIKey = key } }

// WithTenantID sets the X-Tenant-Id header sent on every request.
func WithTenantID(id string) Option { return func(c *Client) { c.TenantID = id } }

// WithUserAgent overrides the default User-Agent header.
func WithUserAgent(ua string) Option { return func(c *Client) { c.UserAgent = ua } }

// WithHTTPClient replaces the http.Client used for all requests. Useful for
// tests, custom transports, or a non-default timeout. A nil client is
// ignored and the default client is kept.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.HTTPClient = h
		}
	}
}

// WithTimeout sets the overall request timeout (http.Client.Timeout). It
// applies regardless of option order. Combined with WithHTTPClient, the
// supplied client is copied rather than modified, so a shared client such as
// http.DefaultClient is left untouched.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) { c.timeout = &d }
}

// New returns a Client targeting baseURL. An empty baseURL falls back to
// DefaultBaseURL. Pass options to set credentials, a custom HTTP client, etc.
func New(baseURL string, opts ...Option) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	defaultHTTPClient := &http.Client{Timeout: 5 * time.Minute}
	c := &Client{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		HTTPClient: defaultHTTPClient,
		UserAgent:  "doclingclient-go",
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.timeout != nil {
		if c.HTTPClient != defaultHTTPClient {
			hc := *c.HTTPClient
			c.HTTPClient = &hc
		}
		c.HTTPClient.Timeout = *c.timeout
	}
	return c
}

// newRequest builds an http.Request relative to BaseURL and applies common
// headers. body may be nil.
func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		req.Header.Set("X-Api-Key", c.APIKey)
	}
	if c.TenantID != "" {
		req.Header.Set("X-Tenant-Id", c.TenantID)
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

// responseChecker is implemented by result types that can tell when a 2xx
// JSON body decoded without error but is not the result they describe.
type responseChecker interface {
	// checkResponse returns why body is not the expected result, or "".
	checkResponse(body []byte) string
}

// do sends req and decodes a JSON response into out. If out is nil the body
// is discarded. Non-2xx responses are returned as *APIError. A 2xx response
// that cannot be read into out (a zip archive, a non-JSON body, JSON of the
// wrong shape) is returned as *UnexpectedResponseError.
func (c *Client) do(req *http.Request, out any) error {
	hc := c.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return &APIError{
			Status: resp.StatusCode,
			Body:   string(b),
			Method: req.Method,
			Path:   req.URL.Path,
			URL:    req.URL.Redacted(),
			Header: resp.Header,
		}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}

	contentType := resp.Header.Get("Content-Type")
	unexpected := func(reason string, body []byte, err error) error {
		return &UnexpectedResponseError{
			Method:      req.Method,
			Path:        req.URL.Path,
			URL:         req.URL.Redacted(),
			Status:      resp.StatusCode,
			ContentType: contentType,
			Body:        cutUTF8(string(body), maxErrorBody),
			Reason:      reason,
			Err:         err,
		}
	}
	mediaType, _, _ := mime.ParseMediaType(contentType)
	if mediaType == "application/zip" {
		return unexpected("got a zip archive, which this method cannot decode", nil, nil)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("doclingclient: %s %s: reading response: %w", req.Method, req.URL.Redacted(), err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		reason := "invalid JSON: " + err.Error()
		if mediaType != "" && !isJSONMediaType(mediaType) {
			reason = fmt.Sprintf("unexpected content type %q (want application/json)", contentType)
		}
		return unexpected(reason, body, err)
	}
	if rc, ok := out.(responseChecker); ok {
		if reason := rc.checkResponse(body); reason != "" {
			return unexpected(reason, body, nil)
		}
	}
	return nil
}

func isJSONMediaType(mt string) bool {
	return mt == "application/json" || strings.HasSuffix(mt, "+json")
}

// postJSON marshals v as JSON and POSTs it to path.
func (c *Client) postJSON(ctx context.Context, path string, v, out any) error {
	buf, err := json.Marshal(v)
	if err != nil {
		return err
	}
	req, err := c.newRequest(ctx, http.MethodPost, path, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.do(req, out)
}

// postMultipart POSTs a multipart/form-data body to path and decodes the
// JSON response into out. write fills in the form; it runs in a goroutine
// that streams through a pipe, so large files are never held in memory.
//
// The goroutine is started only once the request exists, and the pipe is
// closed before returning, so it never outlives the call: an error building
// the request, an early server response, or a failed round trip all release
// it.
func (c *Client) postMultipart(ctx context.Context, path string, write func(*multipart.Writer) error, out any) error {
	pr, pw := io.Pipe()
	defer pr.Close()
	mw := multipart.NewWriter(pw)

	req, err := c.newRequest(ctx, http.MethodPost, path, pr)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	go func() {
		// Errors surface to the transport as a read error on the pipe.
		err := write(mw)
		if cerr := mw.Close(); err == nil {
			err = cerr
		}
		_ = pw.CloseWithError(err)
	}()

	return c.do(req, out)
}

// writeFiles adds one "files" part per file.
func writeFiles(mw *multipart.Writer, files []File) error {
	for _, f := range files {
		part, err := mw.CreateFormFile("files", filepath.Base(f.Name()))
		if err != nil {
			return err
		}
		if _, err := io.Copy(part, f); err != nil {
			return err
		}
	}
	return nil
}
