package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awscfg "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"

	"github.com/drycc/signpost/internal/config"
)

// Object layout constants, design specification section 9.
const (
	blobPrefix     = "sha256/"
	manifestPrefix = "manifests/sha256/"
	tagPrefix      = "tags/"
)

// Part and threshold sizes for explicit multipart uploads.
const (
	PartSize           = 8 << 20
	multipartThreshold = 8 << 20
)

// S3Writer copies objects into one bucket. The transport manager is never used;
// multipart uploads are explicit calls.
type S3Writer struct {
	client *s3.Client
	bucket string
	prefix string
}

// NewS3Writer returns a writer over any S3-compatible endpoint.
func NewS3Writer(client *s3.Client, bucket, prefix string) *S3Writer {
	return &S3Writer{client: client, bucket: bucket, prefix: prefix}
}

// NewTarget builds a writer for one configured target. A target with an auth
// block resolves its two credentials, literal or ${NAME}; a target without one
// uses the SDK default credential chain.
func NewTarget(ctx context.Context, name string, t config.Target) (*S3Writer, error) {
	awsCfg := aws.Config{Region: t.Region}
	if t.Auth != nil {
		key, err := t.Auth.AccessKey.Resolve()
		if err != nil {
			return nil, fmt.Errorf("target %s: access_key: %w", name, err)
		}
		secret, err := t.Auth.SecretKey.Resolve()
		if err != nil {
			return nil, fmt.Errorf("target %s: secret_key: %w", name, err)
		}
		awsCfg.Credentials = credentials.NewStaticCredentialsProvider(key, secret, "")
	} else {
		loaded, err := awscfg.LoadDefaultConfig(ctx, awscfg.WithRegion(t.Region))
		if err != nil {
			return nil, fmt.Errorf("target %s: %w", name, err)
		}
		awsCfg = loaded
	}
	client := s3.NewFromConfig(awsCfg, clientOptions(t.Endpoint, t.PathStyle))
	return NewS3Writer(client, t.Bucket, t.Prefix), nil
}

// ClientOptions returns the S3 client options used for every target: the
// configured endpoint and path style, and an unsigned payload so a stream is
// sent without being buffered to compute a payload hash. The body is still
// covered by the transport's integrity and by the digest the caller knows.
func clientOptions(endpoint string, pathStyle bool) func(*s3.Options) {
	return func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = pathStyle
		o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
			return v4.AddUnsignedPayloadMiddleware(stack)
		})
	}
}

// Put writes one object with an explicit Content-Length. Objects above the
// threshold use explicit multipart calls.
func (w *S3Writer) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	if size < 0 {
		return fmt.Errorf("size of %s is unknown", key)
	}
	if size <= multipartThreshold {
		// The body streams straight through: the client signs an unsigned
		// payload, so the object is never held in memory.
		input := &s3.PutObjectInput{
			Bucket:        aws.String(w.bucket),
			Key:           aws.String(key),
			Body:          body,
			ContentLength: aws.Int64(size),
		}
		if contentType != "" {
			input.ContentType = aws.String(contentType)
		}
		if _, err := w.client.PutObject(ctx, input); err != nil {
			return fmt.Errorf("put %s: %w", key, err)
		}
		return nil
	}
	return w.putMultipart(ctx, key, body, size, contentType)
}

func (w *S3Writer) putMultipart(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	create := &s3.CreateMultipartUploadInput{
		Bucket: aws.String(w.bucket),
		Key:    aws.String(key),
	}
	if contentType != "" {
		create.ContentType = aws.String(contentType)
	}
	created, err := w.client.CreateMultipartUpload(ctx, create)
	if err != nil {
		return fmt.Errorf("start multipart %s: %w", key, err)
	}
	uploadID := created.UploadId
	abort := func() {
		_, _ = w.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
			Bucket: aws.String(w.bucket), Key: aws.String(key), UploadId: uploadID,
		})
	}

	buffer := make([]byte, PartSize)
	var parts []types.CompletedPart
	remaining := size
	for number := int32(1); remaining > 0; number++ {
		chunk := int64(PartSize)
		if remaining < chunk {
			chunk = remaining
		}
		if _, err := io.ReadFull(body, buffer[:chunk]); err != nil {
			abort()
			return fmt.Errorf("read %s part %d: %w", key, number, err)
		}
		part, err := w.client.UploadPart(ctx, &s3.UploadPartInput{
			Bucket:        aws.String(w.bucket),
			Key:           aws.String(key),
			UploadId:      uploadID,
			PartNumber:    aws.Int32(number),
			Body:          bytes.NewReader(buffer[:chunk]),
			ContentLength: aws.Int64(chunk),
		})
		if err != nil {
			abort()
			return fmt.Errorf("upload %s part %d: %w", key, number, err)
		}
		parts = append(parts, types.CompletedPart{ETag: part.ETag, PartNumber: aws.Int32(number)})
		remaining -= chunk
	}
	if _, err := w.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(w.bucket),
		Key:             aws.String(key),
		UploadId:        uploadID,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	}); err != nil {
		abort()
		return fmt.Errorf("complete multipart %s: %w", key, err)
	}
	return nil
}

// Get reads an object back, used by restore.
func (w *S3Writer) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	out, err := w.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(w.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, 0, err
	}
	var size int64
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	return out.Body, size, nil
}

// Exists reports whether the object is already present.
func (w *S3Writer) Exists(ctx context.Context, key string) (bool, error) {
	_, err := w.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(w.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		var notFound *types.NotFound
		if errors.As(err, &notFound) {
			return false, nil
		}
		var noKey *types.NoSuchKey
		if errors.As(err, &noKey) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// List returns the keys under a prefix.
func (w *S3Writer) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	input := &s3.ListObjectsV2Input{
		Bucket: aws.String(w.bucket),
		Prefix: aws.String(prefix),
	}
	for {
		out, err := w.client.ListObjectsV2(ctx, input)
		if err != nil {
			return nil, err
		}
		for _, object := range out.Contents {
			if object.Key != nil {
				keys = append(keys, *object.Key)
			}
		}
		if out.IsTruncated == nil || !*out.IsTruncated {
			return keys, nil
		}
		input.ContinuationToken = out.NextContinuationToken
	}
}

// KeyPrefix is the bucket prefix used for every object of this target.
func (w *S3Writer) KeyPrefix() string { return w.prefix }

// BlobKey is <prefix>sha256/<hex>.
func BlobKey(prefix, digest string) (string, error) {
	hexPart, err := DigestHex(digest)
	if err != nil {
		return "", err
	}
	return prefix + blobPrefix + hexPart, nil
}

// ManifestKey is <prefix>manifests/sha256/<hex>.
func ManifestKey(prefix, digest string) (string, error) {
	hexPart, err := DigestHex(digest)
	if err != nil {
		return "", err
	}
	return prefix + manifestPrefix + hexPart, nil
}

// ManifestTypeKey is <prefix>manifests/sha256/<hex>.type.
func ManifestTypeKey(prefix, digest string) (string, error) {
	key, err := ManifestKey(prefix, digest)
	if err != nil {
		return "", err
	}
	return key + ".type", nil
}

// TagKey is <prefix>tags/<repo>/<tag>.json.
func TagKey(prefix, repo, tag string) string {
	return prefix + tagPrefix + repo + "/" + tag + ".json"
}

// DigestHex validates a digest and returns its hex part.
func DigestHex(digest string) (string, error) {
	const prefix = "sha256:"
	if !strings.HasPrefix(digest, prefix) {
		return "", fmt.Errorf("digest %q is not sha256", digest)
	}
	hexPart := strings.TrimPrefix(digest, prefix)
	if len(hexPart) != 64 {
		return "", fmt.Errorf("digest %q is not 64 hex characters", digest)
	}
	for _, c := range hexPart {
		isDigit := c >= '0' && c <= '9'
		isLowerHex := c >= 'a' && c <= 'f'
		if !isDigit && !isLowerHex {
			return "", fmt.Errorf("digest %q is not lowercase hex", digest)
		}
	}
	return hexPart, nil
}
