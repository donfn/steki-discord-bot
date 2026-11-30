// Package s3 provides a minimal stdlib S3 client signed with AWS Signature
// Version 4.
package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultPartSize = 5 << 20 // 5 MiB, the S3 multipart minimum
	defaultRegion   = "us-east-1"
	maxErrorBody    = 64 << 10
)

var (
	// ErrNotFound is returned when a bucket or object does not exist (404 / NoSuchKey / NoSuchBucket).
	ErrNotFound = errors.New("s3: not found")
	// ErrConflict is returned when a conditional write fails (412 / 409 / PreconditionFailed).
	ErrConflict = errors.New("s3: conflict")
)

// Error represents an HTTP or S3 XML error response.
type Error struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *Error) Error() string {
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("s3: %s: %s (HTTP %d)", e.Code, e.Message, e.StatusCode)
	}
	if e.Code != "" {
		return fmt.Sprintf("s3: %s (HTTP %d)", e.Code, e.StatusCode)
	}
	return fmt.Sprintf("s3: HTTP %d", e.StatusCode)
}

func (e *Error) Unwrap() error {
	switch {
	case e.StatusCode == http.StatusNotFound || e.Code == "NoSuchKey" || e.Code == "NoSuchBucket":
		return ErrNotFound
	case e.StatusCode == http.StatusPreconditionFailed || e.StatusCode == http.StatusConflict ||
		e.Code == "PreconditionFailed" || e.Code == "ConditionalRequestConflict":
		return ErrConflict
	}
	return nil
}

// Config configures an S3 Client for a single bucket.
type Config struct {
	Endpoint   string       // Full URL such as "https://t3.storageapi.dev" or "http://127.0.0.1:9000".
	Region     string       // AWS region; defaults to "us-east-1" if empty.
	AccessKey  string       // AWS access key ID.
	SecretKey  string       // AWS secret access key.
	Bucket     string       // Bucket name.
	PathStyle  bool         // Use path-style URLs (endpoint/bucket/key) instead of virtual-hosted (bucket.endpoint/key).
	HTTPClient *http.Client // Optional; defaults to a transport without an overall request timeout.
}

// Client is a minimal S3 client bound to a single bucket.
type Client struct {
	scheme     string
	host       string
	basePath   string
	region     string
	accessKey  string
	secretKey  string
	bucket     string
	pathStyle  bool
	httpClient *http.Client
	partSize   int64
	now        func() time.Time
}

// New creates an S3 Client from cfg.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("s3: bad endpoint %q", cfg.Endpoint)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("s3: unsupported endpoint scheme %q", u.Scheme)
	}
	if cfg.Bucket == "" {
		return nil, errors.New("s3: bucket name is required")
	}
	region := cfg.Region
	if region == "" {
		region = defaultRegion
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Transport: http.DefaultTransport}
	}
	return &Client{
		scheme:     scheme,
		host:       u.Host,
		basePath:   strings.TrimRight(u.Path, "/"),
		region:     region,
		accessKey:  cfg.AccessKey,
		secretKey:  cfg.SecretKey,
		bucket:     cfg.Bucket,
		pathStyle:  cfg.PathStyle,
		httpClient: hc,
		partSize:   defaultPartSize,
		now:        time.Now,
	}, nil
}

// Bucket returns the configured bucket name.
func (c *Client) Bucket() string { return c.bucket }

func (c *Client) buildURL(key string, query url.Values) *url.URL {
	var host, decodedPath, rawPath string
	if c.pathStyle {
		host = c.host
		decodedPath = c.basePath + "/" + c.bucket
		rawPath = uriEncode(c.basePath, false) + "/" + uriEncode(c.bucket, true)
		if key != "" {
			key = strings.TrimPrefix(key, "/")
			decodedPath += "/" + key
			rawPath += "/" + uriEncode(key, false)
		}
	} else {
		host = c.bucket + "." + c.host
		if key == "" {
			decodedPath = c.basePath + "/"
			rawPath = uriEncode(c.basePath, false) + "/"
		} else {
			key = strings.TrimPrefix(key, "/")
			decodedPath = c.basePath + "/" + key
			rawPath = uriEncode(c.basePath, false) + "/" + uriEncode(key, false)
		}
	}
	return &url.URL{
		Scheme:   c.scheme,
		Host:     host,
		Path:     decodedPath,
		RawPath:  rawPath,
		RawQuery: encodeQuery(query),
	}
}

func (c *Client) newRequest(ctx context.Context, method, key string, query url.Values, body io.Reader, contentLength int64, payloadHash string) (*http.Request, error) {
	u := c.buildURL(key, query)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	// Preserve our exact RawPath and RawQuery so net/http sends what SigV4 signs.
	req.URL = u
	req.Host = u.Host
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	return req, nil
}

func (c *Client) do(req *http.Request, payloadHash string) (*http.Response, error) {
	signRequest(req, c.accessKey, c.secretKey, c.region, payloadHash, c.now())
	return c.httpClient.Do(req)
}

// Open opens the object at key for streaming reads. The caller must close the
// returned ReadCloser. Returns the unquoted ETag and Content-Length (-1 if unknown).
func (c *Client) Open(ctx context.Context, key string) (io.ReadCloser, string, int64, error) {
	req, err := c.newRequest(ctx, http.MethodGet, key, nil, nil, 0, emptyPayloadHash)
	if err != nil {
		return nil, "", 0, err
	}
	resp, err := c.do(req, emptyPayloadHash)
	if err != nil {
		return nil, "", 0, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, "", 0, parseError(resp)
	}
	return resp.Body, cleanETag(resp.Header.Get("ETag")), resp.ContentLength, nil
}

// Get writes the object at key to w and returns its unquoted ETag.
func (c *Client) Get(ctx context.Context, key string, w io.Writer) (string, error) {
	rc, etag, _, err := c.Open(ctx, key)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	if _, err := io.Copy(w, rc); err != nil {
		return "", err
	}
	return etag, nil
}

// Stat sends a HEAD request for key and returns its unquoted ETag and size.
func (c *Client) Stat(ctx context.Context, key string) (etag string, size int64, err error) {
	req, err := c.newRequest(ctx, http.MethodHead, key, nil, nil, 0, emptyPayloadHash)
	if err != nil {
		return "", 0, err
	}
	resp, err := c.do(req, emptyPayloadHash)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, parseError(resp)
	}
	return cleanETag(resp.Header.Get("ETag")), resp.ContentLength, nil
}

// Put writes an object from r to key. When size > 5 MiB or size < 0 (and the
// stream exceeds 5 MiB), it performs a sequential 5 MiB multipart upload and
// aborts the upload on error. Otherwise it performs a single PUT.
func (c *Client) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if size >= 0 && size <= c.partSize {
		buf := make([]byte, size)
		if size > 0 {
			if _, err := io.ReadFull(r, buf); err != nil {
				return err
			}
		}
		_, err := c.putSingle(ctx, key, buf, contentType, "", false)
		return err
	}
	return c.putMultipart(ctx, key, r, size, contentType)
}

// PutIf performs a conditional single PUT with Content-MD5. When etag == "",
// it sends If-None-Match: * (create only if absent); otherwise it sends
// If-Match: "<etag>" (overwrite only if current). Returns the new unquoted ETag.
func (c *Client) PutIf(ctx context.Context, key string, body []byte, etag, contentType string) (string, error) {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	return c.putSingle(ctx, key, body, contentType, etag, true)
}

func (c *Client) putSingle(ctx context.Context, key string, body []byte, contentType, etag string, conditional bool) (string, error) {
	payloadHash := sha256Hex(body)
	var r io.Reader
	if len(body) > 0 {
		r = bytes.NewReader(body)
	}
	req, err := c.newRequest(ctx, http.MethodPut, key, nil, r, int64(len(body)), payloadHash)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Content-MD5", md5Base64(body))
	if conditional {
		if etag == "" {
			req.Header.Set("If-None-Match", "*")
		} else {
			req.Header.Set("If-Match", quoteETag(etag))
		}
	}
	resp, err := c.do(req, payloadHash)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", parseError(resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return cleanETag(resp.Header.Get("ETag")), nil
}

type initiateMultipartResult struct {
	UploadID string `xml:"UploadId"`
}

type completeMultipartRequest struct {
	XMLName xml.Name        `xml:"CompleteMultipartUpload"`
	Parts   []completedPart `xml:"Part"`
}

type completedPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

func (c *Client) putMultipart(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	buf := make([]byte, c.partSize)

	// Read the first part before initiating multipart so unknown-size streams
	// that fit in a single part (including empty streams) use a single PUT.
	n, readErr := io.ReadFull(r, buf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return readErr
	}
	if size < 0 && (errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF)) {
		_, err := c.putSingle(ctx, key, buf[:n], contentType, "", false)
		return err
	}

	uploadID, err := c.createMultipartUpload(ctx, key, contentType)
	if err != nil {
		return err
	}

	var parts []completedPart
	partNum := 1
	var totalRead int64
	uploadErr := func() error {
		for {
			if n > 0 {
				totalRead += int64(n)
				etag, err := c.uploadPart(ctx, key, uploadID, partNum, buf[:n])
				if err != nil {
					return err
				}
				parts = append(parts, completedPart{PartNumber: partNum, ETag: etag})
				partNum++
			}
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				break
			}
			n, readErr = io.ReadFull(r, buf)
			if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
				return readErr
			}
		}
		if size >= 0 && totalRead != size {
			return fmt.Errorf("s3: short read: got %d of %d bytes: %w", totalRead, size, io.ErrUnexpectedEOF)
		}
		if len(parts) == 0 {
			return errors.New("s3: multipart upload has no parts")
		}
		return c.completeMultipartUpload(ctx, key, uploadID, parts)
	}()

	if uploadErr != nil {
		_ = c.abortMultipartUpload(context.WithoutCancel(ctx), key, uploadID)
		return uploadErr
	}
	return nil
}

func (c *Client) createMultipartUpload(ctx context.Context, key, contentType string) (string, error) {
	q := url.Values{"uploads": {""}}
	req, err := c.newRequest(ctx, http.MethodPost, key, q, nil, 0, emptyPayloadHash)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.do(req, emptyPayloadHash)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", parseError(resp)
	}
	var res initiateMultipartResult
	if err := xml.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", fmt.Errorf("s3: decode CreateMultipartUpload: %w", err)
	}
	if res.UploadID == "" {
		return "", errors.New("s3: CreateMultipartUpload returned empty UploadId")
	}
	return res.UploadID, nil
}

func (c *Client) uploadPart(ctx context.Context, key, uploadID string, partNumber int, body []byte) (string, error) {
	q := url.Values{
		"partNumber": {strconv.Itoa(partNumber)},
		"uploadId":   {uploadID},
	}
	payloadHash := sha256Hex(body)
	req, err := c.newRequest(ctx, http.MethodPut, key, q, bytes.NewReader(body), int64(len(body)), payloadHash)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-MD5", md5Base64(body))
	resp, err := c.do(req, payloadHash)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", parseError(resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return "", fmt.Errorf("s3: UploadPart %d returned empty ETag", partNumber)
	}
	return quoteETag(etag), nil
}

func (c *Client) completeMultipartUpload(ctx context.Context, key, uploadID string, parts []completedPart) error {
	body, err := xml.Marshal(completeMultipartRequest{Parts: parts})
	if err != nil {
		return err
	}
	q := url.Values{"uploadId": {uploadID}}
	payloadHash := sha256Hex(body)
	req, err := c.newRequest(ctx, http.MethodPost, key, q, bytes.NewReader(body), int64(len(body)), payloadHash)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/xml")
	resp, err := c.do(req, payloadHash)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return parseError(resp)
	}
	// S3 can return an <Error> body with HTTP 200 on CompleteMultipartUpload.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if err != nil {
		return err
	}
	var xmlErr xmlErrorResponse
	if xml.Unmarshal(raw, &xmlErr) == nil && xmlErr.XMLName.Local == "Error" && xmlErr.Code != "" {
		return &Error{StatusCode: resp.StatusCode, Code: xmlErr.Code, Message: xmlErr.Message}
	}
	return nil
}

func (c *Client) abortMultipartUpload(ctx context.Context, key, uploadID string) error {
	q := url.Values{"uploadId": {uploadID}}
	req, err := c.newRequest(ctx, http.MethodDelete, key, q, nil, 0, emptyPayloadHash)
	if err != nil {
		return err
	}
	resp, err := c.do(req, emptyPayloadHash)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// Delete deletes the object at key. Deleting a missing object (404) succeeds.
func (c *Client) Delete(ctx context.Context, key string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, key, nil, nil, 0, emptyPayloadHash)
	if err != nil {
		return err
	}
	resp, err := c.do(req, emptyPayloadHash)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return parseError(resp)
}

type listBucketResult struct {
	Contents []struct {
		Key string `xml:"Key"`
	} `xml:"Contents"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

// List returns all object keys under prefix using ListObjectsV2 pagination.
func (c *Client) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	var token string
	for {
		q := url.Values{"list-type": {"2"}}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		req, err := c.newRequest(ctx, http.MethodGet, "", q, nil, 0, emptyPayloadHash)
		if err != nil {
			return nil, err
		}
		resp, err := c.do(req, emptyPayloadHash)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			err := parseError(resp)
			resp.Body.Close()
			return nil, err
		}
		var page listBucketResult
		err = xml.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("s3: decode ListObjectsV2: %w", err)
		}
		for _, obj := range page.Contents {
			keys = append(keys, obj.Key)
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return keys, nil
		}
		token = page.NextContinuationToken
	}
}

// BucketExists reports whether the configured bucket exists via HEAD.
func (c *Client) BucketExists(ctx context.Context) (bool, error) {
	req, err := c.newRequest(ctx, http.MethodHead, "", nil, nil, 0, emptyPayloadHash)
	if err != nil {
		return false, err
	}
	resp, err := c.do(req, emptyPayloadHash)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, parseError(resp)
	}
}

// CreateBucket creates the configured bucket via PUT.
func (c *Client) CreateBucket(ctx context.Context) error {
	req, err := c.newRequest(ctx, http.MethodPut, "", nil, nil, 0, emptyPayloadHash)
	if err != nil {
		return err
	}
	resp, err := c.do(req, emptyPayloadHash)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return parseError(resp)
}

type xmlErrorResponse struct {
	XMLName xml.Name
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func parseError(resp *http.Response) error {
	e := &Error{StatusCode: resp.StatusCode}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	var xmlErr xmlErrorResponse
	if len(raw) > 0 && xml.Unmarshal(raw, &xmlErr) == nil && xmlErr.Code != "" {
		e.Code = xmlErr.Code
		e.Message = xmlErr.Message
	}
	return e
}

func cleanETag(etag string) string {
	return strings.Trim(strings.TrimSpace(etag), "\"")
}

func quoteETag(etag string) string {
	return `"` + cleanETag(etag) + `"`
}

func md5Base64(b []byte) string {
	sum := md5.Sum(b)
	return base64.StdEncoding.EncodeToString(sum[:])
}
