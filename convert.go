package doclingclient

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
)

// ProcessURLRequest is the body of POST /v1/convert/source. Sources is
// required; Target defaults to inbody (server's choice when omitted), and
// ConvertOptions stays at server defaults when left zero.
type ProcessURLRequest struct {
	Sources        []Source       `json:"sources"`
	Target         Target         `json:"target,omitempty"`
	ConvertOptions ConvertOptions `json:"options,omitzero"`
}

// ProcessFileRequest bundles the inputs to POST /v1/convert/file (multipart).
// Files is required. TargetType defaults to inbody when empty; the file
// endpoint only supports inbody or zip. ConvertOptions stays at server
// defaults when left zero.
type ProcessFileRequest struct {
	Files          []File
	TargetType     TargetType
	ConvertOptions ConvertOptions
}

// ProcessURL sends a JSON request to /v1/convert/source. Use this when your
// inputs are URLs or already base64-encoded files.
//
// With a PutTarget or S3Target the server delivers the result elsewhere and
// the returned ConvertResponse carries a Summary instead of a Document.
// ZipTarget is rejected, since this method cannot return a zip archive.
func (c *Client) ProcessURL(ctx context.Context, req ProcessURLRequest) (*ConvertResponse, error) {
	if len(req.Sources) == 0 {
		return nil, fmt.Errorf("doclingclient: no sources provided")
	}
	if req.Target != nil {
		if err := checkDecodableTarget("ProcessURL", req.Target.Kind()); err != nil {
			return nil, err
		}
	}
	var out ConvertResponse
	if err := c.postJSON(ctx, "/v1/convert/source", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ProcessFile uploads files via multipart/form-data to /v1/convert/file.
// Prefer this over ProcessURL for large local files to avoid base64 overhead.
// TargetTypeZip is rejected, since this method cannot return a zip archive.
func (c *Client) ProcessFile(ctx context.Context, req ProcessFileRequest) (*ConvertResponse, error) {
	if len(req.Files) == 0 {
		return nil, fmt.Errorf("doclingclient: no files provided")
	}
	if err := checkDecodableTarget("ProcessFile", TargetKind(req.TargetType)); err != nil {
		return nil, err
	}

	write := func(mw *multipart.Writer) error {
		if err := encodeFormFields(mw, req.ConvertOptions, ""); err != nil {
			return err
		}
		if req.TargetType != "" {
			if err := mw.WriteField("target_type", string(req.TargetType)); err != nil {
				return err
			}
		}
		return writeFiles(mw, req.Files)
	}
	var out ConvertResponse
	if err := c.postMultipart(ctx, "/v1/convert/file", write, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// checkDecodableTarget fails for targets whose result is a zip archive
// rather than JSON. Rejecting them before sending spares the server a
// conversion whose result could not be returned.
func checkDecodableTarget(method string, kind TargetKind) error {
	if kind == TargetKindZip {
		return fmt.Errorf("doclingclient: %s: a zip target returns a zip archive, which %s cannot return", method, method)
	}
	return nil
}

// ConvertURL is a convenience wrapper around ProcessURL for a single HTTP
// source. Pass a zero ConvertOptions value to accept all server defaults.
func (c *Client) ConvertURL(ctx context.Context, url string, opts ConvertOptions) (*ConvertResponse, error) {
	return c.ProcessURL(ctx, ProcessURLRequest{
		Sources:        []Source{NewHTTPSource(url)},
		ConvertOptions: opts,
	})
}

// ConvertReader is a convenience wrapper for converting a single file from
// an io.Reader. The filename is reported to the server in the multipart
// upload.
func (c *Client) ConvertReader(ctx context.Context, r io.Reader, filename string, opts ConvertOptions) (*ConvertResponse, error) {
	return c.ProcessFile(ctx, ProcessFileRequest{
		Files:          []File{FileReader{Filename: filename, Reader: r}},
		ConvertOptions: opts,
	})
}

// ConvertPath opens a local file and uploads it via /v1/convert/file.
func (c *Client) ConvertPath(ctx context.Context, path string, opts ConvertOptions) (*ConvertResponse, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return c.ConvertReader(ctx, f, filepath.Base(path), opts)
}

// EncodeFile reads path and returns a base64-encoded FileSource suitable for
// ProcessURL. Most callers should prefer ConvertPath, which streams the
// upload.
func EncodeFile(path string) (FileSource, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return FileSource{}, err
	}
	return NewFileSource(filepath.Base(path), base64.StdEncoding.EncodeToString(b)), nil
}
