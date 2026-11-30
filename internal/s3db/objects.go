package s3db

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"steki-bot/internal/s3"
)

var (
	// ErrNotFound is returned when an object does not exist.
	ErrNotFound = errors.New("s3db: object not found")
	// ErrConflict is returned when a conditional write lost: the object is not
	// in the state the writer expected.
	ErrConflict = errors.New("s3db: conditional write refused")
)

// Objects is what a shard needs from the bucket.
type Objects interface {
	// Get writes the object at key to w and returns its etag.
	Get(ctx context.Context, key string, w io.Writer) (etag string, err error)
	// Put writes the object at key, whatever is there.
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	// PutIf writes the object only if its etag is still etag, or, with an empty
	// etag, only if it does not exist. It returns the new etag.
	PutIf(ctx context.Context, key string, body []byte, etag string) (newEtag string, err error)
	Delete(ctx context.Context, key string) error
	// List returns the keys under prefix.
	List(ctx context.Context, prefix string) ([]string, error)
}

// Bucket is Objects on an S3-compatible bucket.
type Bucket struct {
	client *s3.Client
}

// NewBucket connects to a bucket at endpoint (a URL such as
// https://t3.storageapi.dev). pathStyle is for servers without virtual-hosted
// buckets, such as a local MinIO; Railway's use virtual-hosted URLs.
func NewBucket(endpoint, region, accessKey, secretKey, name string, pathStyle bool) (*Bucket, error) {
	client, err := s3.New(s3.Config{
		Endpoint:  endpoint,
		Region:    region,
		AccessKey: accessKey,
		SecretKey: secretKey,
		Bucket:    name,
		PathStyle: pathStyle,
	})
	if err != nil {
		return nil, fmt.Errorf("s3db: bucket client: %w", err)
	}
	return &Bucket{client: client}, nil
}

func (b *Bucket) Get(ctx context.Context, key string, w io.Writer) (string, error) {
	etag, err := b.client.Get(ctx, key, w)
	if err != nil {
		return "", classify(err)
	}
	return etag, nil
}

func (b *Bucket) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	return classify(b.client.Put(ctx, key, r, size, "application/octet-stream"))
}

func (b *Bucket) PutIf(ctx context.Context, key string, body []byte, etag string) (string, error) {
	newEtag, err := b.client.PutIf(ctx, key, body, etag, "application/json")
	if err != nil {
		return "", classify(err)
	}
	return newEtag, nil
}

func (b *Bucket) Delete(ctx context.Context, key string) error {
	return classify(b.client.Delete(ctx, key))
}

func (b *Bucket) List(ctx context.Context, prefix string) ([]string, error) {
	keys, err := b.client.List(ctx, prefix)
	if err != nil {
		return nil, classify(err)
	}
	return keys, nil
}

// classify maps the server's refusals onto the package's errors.
func classify(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, s3.ErrNotFound):
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	case errors.Is(err, s3.ErrConflict):
		return fmt.Errorf("%w: %v", ErrConflict, err)
	}
	return err
}

// Verify proves that the bucket refuses a conditional write it should refuse,
// using a throwaway object. Fencing rests entirely on this, and an S3 server
// that ignores the headers would let two writers overwrite each other without
// a sound, so a service refuses to start on a bucket that fails it.
func Verify(ctx context.Context, o Objects) (err error) {
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	key := "db/.verify-" + hex.EncodeToString(id[:])
	defer func() {
		if derr := o.Delete(context.WithoutCancel(ctx), key); derr != nil && err == nil {
			err = fmt.Errorf("s3db: remove the probe object: %w", derr)
		}
	}()

	first, err := o.PutIf(ctx, key, []byte("1"), "")
	if err != nil {
		return fmt.Errorf("s3db: create with If-None-Match: %w", err)
	}
	if first == "" {
		return errors.New("s3db: the bucket returned no etag for a write")
	}
	if _, err := o.PutIf(ctx, key, []byte("2"), ""); !errors.Is(err, ErrConflict) {
		return fmt.Errorf("s3db: the bucket did not refuse a create over an existing object (got %v)", err)
	}
	second, err := o.PutIf(ctx, key, []byte("3"), first)
	if err != nil {
		return fmt.Errorf("s3db: write with a current If-Match: %w", err)
	}
	if second == first {
		return errors.New("s3db: the object's etag did not change when it was written")
	}
	if _, err := o.PutIf(ctx, key, []byte("4"), first); !errors.Is(err, ErrConflict) {
		return fmt.Errorf("s3db: the bucket did not refuse a stale If-Match (got %v)", err)
	}
	var got bytes.Buffer
	if _, err := o.Get(ctx, key, &got); err != nil {
		return fmt.Errorf("s3db: read the probe back: %w", err)
	}
	if got.String() != "3" {
		return fmt.Errorf("s3db: a refused write changed the object (read %q, want %q)", got.String(), "3")
	}
	return nil
}
