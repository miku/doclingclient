package doclingclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// APIError is returned for non-2xx responses from the docling-serve API.
type APIError struct {
	// Status is the HTTP status code.
	Status int
	// Body holds at most the first 64 KiB of the response body.
	Body string
	// Method and Path identify the request, e.g. "POST" and
	// "/v1/convert/source"; URL is the full request URL, with any password
	// redacted.
	Method string
	Path   string
	URL    string
	// Header is the response header, e.g. for Retry-After or a request ID.
	Header http.Header
}

// Error reports the request, the status and the server's detail message,
// or else the start of the body with whitespace collapsed, so an HTML error
// page stays on one line.
func (e *APIError) Error() string {
	msg := e.Detail()
	if msg == "" {
		msg = truncate(strings.Join(strings.Fields(e.Body), " "), 512)
	}
	if e.Method == "" && e.Path == "" && e.URL == "" {
		return fmt.Sprintf("doclingclient: HTTP %d: %s", e.Status, msg)
	}
	return fmt.Sprintf("doclingclient: %s %s: HTTP %d: %s", e.Method, requestTarget(e.URL, e.Path), e.Status, msg)
}

// requestTarget returns the URL for error messages, or the path when the
// URL is not known.
func requestTarget(url, path string) string {
	if url != "" {
		return url
	}
	return path
}

// Detail returns the message from a FastAPI error body: the "detail" string,
// or for validation errors (HTTP 422) one "location: message" entry per
// problem, joined by "; ". It returns "" when the body carries no detail.
func (e *APIError) Detail() string {
	var body struct {
		Detail json.RawMessage `json:"detail"`
	}
	if json.Unmarshal([]byte(e.Body), &body) != nil || len(body.Detail) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(body.Detail, &s) == nil {
		return s
	}
	var items []struct {
		Loc []any  `json:"loc"`
		Msg string `json:"msg"`
	}
	if json.Unmarshal(body.Detail, &items) != nil {
		return ""
	}
	parts := make([]string, 0, len(items))
	for _, it := range items {
		loc := make([]string, len(it.Loc))
		for i, l := range it.Loc {
			loc[i] = fmt.Sprint(l)
		}
		if len(loc) == 0 {
			parts = append(parts, it.Msg)
			continue
		}
		parts = append(parts, strings.Join(loc, ".")+": "+it.Msg)
	}
	return strings.Join(parts, "; ")
}

// AsAPIError reports whether err is or wraps an *APIError, and returns it.
func AsAPIError(err error) (*APIError, bool) {
	var e *APIError
	ok := errors.As(err, &e)
	return e, ok
}

// IsNotFound reports whether err is or wraps an *APIError with HTTP status
// 404.
func IsNotFound(err error) bool {
	e, ok := AsAPIError(err)
	return ok && e.Status == http.StatusNotFound
}

// UnexpectedResponseError is returned when a 2xx response cannot be read as
// the result the method returns: the body is a zip archive, it is not JSON
// (for example an HTML login page from a proxy), or it is JSON of another
// shape.
type UnexpectedResponseError struct {
	// Method and Path identify the request; URL is the full request URL,
	// with any password redacted.
	Method string
	Path   string
	URL    string
	// Status is the HTTP status code.
	Status int
	// ContentType is the response's Content-Type header.
	ContentType string
	// Body holds at most the first 64 KiB of the response body. It is empty
	// for zip archives.
	Body string
	// Reason says what is wrong with the response.
	Reason string
	// Err is the JSON decoding error, if decoding failed.
	Err error
}

func (e *UnexpectedResponseError) Error() string {
	s := fmt.Sprintf("doclingclient: %s %s: %d %s: %s", e.Method, requestTarget(e.URL, e.Path), e.Status, http.StatusText(e.Status), e.Reason)
	if e.Body != "" {
		s += fmt.Sprintf("; body starts: %q", truncate(e.Body, 200))
	}
	return s
}

// Unwrap returns the JSON decoding error, if any.
func (e *UnexpectedResponseError) Unwrap() error { return e.Err }

// truncate shortens s to at most n bytes plus an ellipsis, cutting on a rune
// boundary so the result stays valid UTF-8.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return cutUTF8(s, n) + "..."
}

// cutUTF8 returns at most the first n bytes of s, without splitting a rune.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
