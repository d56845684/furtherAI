package ingest

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// S3Store reads documents from the bucket SFTPGo writes to. Works against
// AWS S3 (IRSA in prod) or MinIO locally (S3_ENDPOINT + path style).
type S3Store struct {
	Client *s3.Client
	Bucket string
}

// NewS3Client builds a client from env:
//
//	S3_ENDPOINT (optional, MinIO), S3_USE_PATH_STYLE=true, AWS_REGION,
//	AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY (or the default chain / IRSA).
//
// publicEndpoint, when set, is used instead of S3_ENDPOINT — for presigning
// URLs a browser must be able to open (gateway).
func NewS3Client(ctx context.Context, publicEndpoint string) (*s3.Client, error) {
	opts := []func(*config.LoadOptions) error{config.WithRegion(envOr("AWS_REGION", "us-east-1"))}
	if ak, sk := os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"); ak != "" && sk != "" {
		opts = append(opts, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(ak, sk, os.Getenv("AWS_SESSION_TOKEN"))))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}
	endpoint := publicEndpoint
	if endpoint == "" {
		endpoint = os.Getenv("S3_ENDPOINT")
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = os.Getenv("S3_USE_PATH_STYLE") == "true" || endpoint != ""
	}), nil
}

func (st *S3Store) Get(ctx context.Context, key string) (io.ReadCloser, ObjectMeta, error) {
	out, err := st.Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(st.Bucket), Key: aws.String(key)})
	if err != nil {
		var nsk *types.NoSuchKey
		if errors.As(err, &nsk) || strings.Contains(err.Error(), "NoSuchKey") || strings.Contains(err.Error(), "NotFound") {
			return nil, ObjectMeta{}, ErrNotFound
		}
		return nil, ObjectMeta{}, err
	}
	meta := ObjectMeta{ETag: strings.Trim(aws.ToString(out.ETag), `"`), Size: aws.ToInt64(out.ContentLength), ContentType: aws.ToString(out.ContentType)}
	return out.Body, meta, nil
}

// PresignGet returns a time-limited GET URL (gateway, after authz /v1/check).
func PresignGet(ctx context.Context, client *s3.Client, bucket, key string, ttl time.Duration) (string, time.Time, error) {
	ps := s3.NewPresignClient(client)
	out, err := ps.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", time.Time{}, err
	}
	return out.URL, time.Now().Add(ttl), nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
