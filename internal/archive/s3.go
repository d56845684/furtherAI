package archive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// S3Store writes to the audit archive bucket with Object Lock. Lock is
// COMPLIANCE (prod: nobody can shorten it), GOVERNANCE (staging) or "" for a
// bucket without lock (tests / scratch).
type S3Store struct {
	Client *s3.Client
	Bucket string
	Lock   types.ObjectLockMode
}

// EnsureBucket creates the bucket with Object Lock enabled when it does not
// exist (local MinIO). In prod the bucket is provisioned by IaC and the job
// role has PutObject only, so this is a no-op there.
func (s *S3Store) EnsureBucket(ctx context.Context) error {
	if _, err := s.Client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(s.Bucket)}); err == nil {
		return nil
	}
	_, err := s.Client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(s.Bucket), ObjectLockEnabledForBucket: aws.Bool(s.Lock != "")})
	if err != nil && strings.Contains(err.Error(), "BucketAlreadyOwnedByYou") {
		return nil
	}
	return err
}

func (s *S3Store) Put(ctx context.Context, key string, body []byte, retainUntil time.Time) error {
	in := &s3.PutObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key), Body: bytes.NewReader(body), ContentLength: aws.Int64(int64(len(body))),
		ContentType: aws.String("application/octet-stream"), IfNoneMatch: aws.String("*")} // never overwrite
	if strings.HasSuffix(key, ".json") {
		in.ContentType = aws.String("application/json")
	}
	if s.Lock != "" {
		in.ObjectLockMode, in.ObjectLockRetainUntilDate = s.Lock, aws.Time(retainUntil)
	}
	_, err := s.Client.PutObject(ctx, in)
	return err
}

func (s *S3Store) Get(ctx context.Context, key string) ([]byte, error) {
	out, err := s.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(key)})
	if err != nil {
		var nsk *types.NoSuchKey
		if errors.As(err, &nsk) || strings.Contains(err.Error(), "NoSuchKey") || strings.Contains(err.Error(), "NotFound") {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(out.Body)
}
