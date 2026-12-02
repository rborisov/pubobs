// backend/internal/renderstore/s3.go
package renderstore

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3RenderStore stores encrypted blobs in any S3-compatible service (AWS S3,
// Yandex Object Storage, MinIO, etc.). Object key layout:
// <keyPrefix><repoID>/<notePath>.enc
type S3RenderStore struct {
	client    *minio.Client
	bucket    string
	keyPrefix string

	// Some providers cap write requests (e.g. 5 req/sec). Mutating calls are
	// spaced by writeGap and retried with backoff when the provider still
	// answers with a rate-limit error.
	mu        sync.Mutex
	nextWrite time.Time
}

const (
	writeGap     = 250 * time.Millisecond // <= 4 mutating requests/sec
	rateRetries  = 8
	rateBackoff0 = 500 * time.Millisecond
)

// isRateLimited reports whether err is a provider throttling response.
func isRateLimited(err error) bool {
	if err == nil {
		return false
	}
	r := minio.ToErrorResponse(err)
	switch r.Code {
	case "SlowDown", "TooManyRequests", "RequestLimitExceeded", "Throttling", "ThrottlingException":
		return true
	}
	if r.StatusCode == 429 || r.StatusCode == 503 {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "rate limit")
}

// throttle blocks until the next mutating request may be sent.
func (s *S3RenderStore) throttle() {
	s.mu.Lock()
	now := time.Now()
	at := s.nextWrite
	if at.Before(now) {
		at = now
	}
	s.nextWrite = at.Add(writeGap)
	s.mu.Unlock()
	if d := at.Sub(now); d > 0 {
		time.Sleep(d)
	}
}

// mutate runs a mutating request under the spacing gate, retrying rate-limit
// errors with exponential backoff.
func (s *S3RenderStore) mutate(fn func() error) error {
	return retryRateLimited(s.throttle, fn, rateBackoff0, rateRetries)
}

func retryRateLimited(before func(), fn func() error, backoff time.Duration, attempts int) error {
	var err error
	for i := 0; i < attempts; i++ {
		before()
		if err = fn(); !isRateLimited(err) {
			return err
		}
		time.Sleep(backoff)
		if backoff < 8*time.Second {
			backoff *= 2
		}
	}
	return err
}

func NewS3(endpoint, bucket, accessKey, secretKey, region string, useSSL bool, keyPrefix string) (*S3RenderStore, error) {
	client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
		Region: region,
	})
	if err != nil {
		return nil, err
	}
	return &S3RenderStore{client: client, bucket: bucket, keyPrefix: keyPrefix}, nil
}

// ObjectKey returns the S3 key for (repoID, notePath) — exported so the
// disk-usage listing code (Task 8) can recognize which prefix a listed
// object belongs to.
func (s *S3RenderStore) ObjectKey(repoID, notePath string) string {
	return s.keyPrefix + repoID + "/" + notePath + ".enc"
}

func (s *S3RenderStore) Write(repoID, notePath string, data []byte) error {
	return s.mutate(func() error {
		_, err := s.client.PutObject(
			context.Background(), s.bucket, s.ObjectKey(repoID, notePath),
			bytes.NewReader(data), int64(len(data)),
			minio.PutObjectOptions{ContentType: "application/octet-stream"},
		)
		return err
	})
}

func (s *S3RenderStore) Read(repoID, notePath string) ([]byte, error) {
	obj, err := s.client.GetObject(context.Background(), s.bucket, s.ObjectKey(repoID, notePath), minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer obj.Close()
	data, err := io.ReadAll(obj)
	if err != nil {
		if minio.ToErrorResponse(err).Code == "NoSuchKey" {
			return nil, nil
		}
		return nil, err
	}
	return data, nil
}

func (s *S3RenderStore) Delete(repoID, notePath string) error {
	err := s.mutate(func() error {
		return s.client.RemoveObject(context.Background(), s.bucket, s.ObjectKey(repoID, notePath), minio.RemoveObjectOptions{})
	})
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return nil
	}
	return err
}

// ListAllObjects returns every object currently in the bucket (across all
// prefixes) — the caller filters/sums by prefix as needed. Uses minio's
// recursive listing so it pages through the full bucket regardless of size.
func (s *S3RenderStore) ListAllObjects() ([]minio.ObjectInfo, error) {
	var all []minio.ObjectInfo
	for obj := range s.client.ListObjects(context.Background(), s.bucket, minio.ListObjectsOptions{Recursive: true}) {
		if obj.Err != nil {
			return nil, obj.Err
		}
		all = append(all, obj)
	}
	return all, nil
}

// WalkRepoEntries calls fn for every notePath stored under repoID in this
// store's namespace, by listing objects under the <keyPrefix><repoID>/
// prefix and stripping the prefix and the .enc suffix.
func (s *S3RenderStore) WalkRepoEntries(repoID string, fn func(notePath string) error) error {
	prefix := s.keyPrefix + repoID + "/"
	ctx := context.Background()
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			return obj.Err
		}
		notePath := strings.TrimSuffix(strings.TrimPrefix(obj.Key, prefix), ".enc")
		if err := fn(notePath); err != nil {
			return err
		}
	}
	return nil
}

// SumObjectSizesWithPrefix sums the sizes of objects whose key starts with
// prefix — a small pure function so the filtering logic is unit-testable
// without a live S3 endpoint.
func SumObjectSizesWithPrefix(objects []minio.ObjectInfo, prefix string) int64 {
	var total int64
	for _, obj := range objects {
		if strings.HasPrefix(obj.Key, prefix) {
			total += obj.Size
		}
	}
	return total
}
