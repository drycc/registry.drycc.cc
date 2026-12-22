package sync

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/drycc/signpost/internal/config"
)

type s3Request struct {
	Method           string
	Path             string
	RawQuery         string
	ContentLength    int64
	TransferEncoding []string
	ContentType      string
	BodyLen          int
}

type fakeS3 struct {
	mu       sync.Mutex
	requests []s3Request
	objects  map[string][]byte
}

func newFakeS3Objects() *fakeS3 { return &fakeS3{objects: map[string][]byte{}} }

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, s3Request{
		Method:           r.Method,
		Path:             r.URL.Path,
		RawQuery:         r.URL.RawQuery,
		ContentLength:    r.ContentLength,
		TransferEncoding: r.TransferEncoding,
		ContentType:      r.Header.Get("Content-Type"),
		BodyLen:          len(body),
	})
	if f.objects == nil {
		f.objects = map[string][]byte{}
	}
	if r.Method == http.MethodHead {
		_, exists := f.objects[r.URL.Path]
		f.mu.Unlock()
		if exists {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
		prefix := r.URL.Query().Get("prefix")
		var keys []string
		for key := range f.objects {
			objectKey := strings.TrimPrefix(key, "/b/")
			if strings.HasPrefix(objectKey, prefix) {
				keys = append(keys, objectKey)
			}
		}
		sort.Strings(keys)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated>`)
		for _, key := range keys {
			_, _ = fmt.Fprintf(w, `<Contents><Key>%s</Key><Size>1</Size></Contents>`, key)
		}
		_, _ = io.WriteString(w, `</ListBucketResult>`)
		return
	}
	if r.Method == http.MethodGet {
		object, exists := f.objects[r.URL.Path]
		f.mu.Unlock()
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(object)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(object)
		return
	}
	f.objects[r.URL.Path] = body
	f.mu.Unlock()

	switch {
	case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>b</Bucket><Key>%s</Key><UploadId>up1</UploadId></InitiateMultipartUploadResult>`, strings.TrimPrefix(r.URL.Path, "/b/"))
	case r.Method == http.MethodPut && r.URL.Query().Has("partNumber"):
		w.Header().Set("ETag", fmt.Sprintf(`"etag-%s"`, r.URL.Query().Get("partNumber")))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && r.URL.Query().Has("uploadId"):
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<CompleteMultipartUploadResult><Bucket>b</Bucket><Key>%s</Key><ETag>"done"</ETag></CompleteMultipartUploadResult>`, strings.TrimPrefix(r.URL.Path, "/b/"))
	default:
		w.WriteHeader(http.StatusOK)
	}
}

func (f *fakeS3) all() []s3Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]s3Request(nil), f.requests...)
}

func newFakeS3(t *testing.T) (*fakeS3, *S3Writer) {
	t.Helper()
	fake := newFakeS3Objects()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	client := s3.NewFromConfig(aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("key", "secret", ""),
	}, clientOptions(server.URL, true))
	return fake, NewS3Writer(client, "b", "registry/")
}

func TestPutSetsContentLengthAndNeverChunks(t *testing.T) {
	fake, writer := newFakeS3(t)
	payload := []byte("hello blob")
	if err := writer.Put(context.Background(), "registry/sha256/abc", bytes.NewReader(payload), int64(len(payload)), "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	requests := fake.all()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	got := requests[0]
	if got.Method != http.MethodPut || got.Path != "/b/registry/sha256/abc" {
		t.Errorf("request = %s %s", got.Method, got.Path)
	}
	if got.ContentLength != int64(len(payload)) {
		t.Errorf("Content-Length = %d, want %d", got.ContentLength, len(payload))
	}
	if len(got.TransferEncoding) != 0 {
		t.Errorf("Transfer-Encoding = %v, want none", got.TransferEncoding)
	}
	if got.ContentType != "application/octet-stream" {
		t.Errorf("Content-Type = %q", got.ContentType)
	}
	if !bytes.Equal(fake.objects["/b/registry/sha256/abc"], payload) {
		t.Errorf("stored body = %q", fake.objects["/b/registry/sha256/abc"])
	}
}

// nonSeekable hides the Seeker interface, like a network stream.
type nonSeekable struct{ io.Reader }

func TestPutStreamsNonSeekableBody(t *testing.T) {
	fake, writer := newFakeS3(t)
	payload := []byte("streamed without buffering")
	if err := writer.Put(context.Background(), "registry/sha256/stream", nonSeekable{bytes.NewReader(payload)}, int64(len(payload)), ""); err != nil {
		t.Fatal(err)
	}
	got := fake.all()
	if len(got) != 1 {
		t.Fatalf("requests = %d, want 1", len(got))
	}
	if got[0].ContentLength != int64(len(payload)) || len(got[0].TransferEncoding) != 0 {
		t.Errorf("content-length = %d, transfer-encoding = %v", got[0].ContentLength, got[0].TransferEncoding)
	}
	if !bytes.Equal(fake.objects["/b/registry/sha256/stream"], payload) {
		t.Errorf("stored body = %q", fake.objects["/b/registry/sha256/stream"])
	}
}

func TestPutUsesExplicitMultipartForLargeObjects(t *testing.T) {
	fake, writer := newFakeS3(t)
	payload := bytes.Repeat([]byte("x"), multipartThreshold+1024)
	if err := writer.Put(context.Background(), "registry/sha256/big", bytes.NewReader(payload), int64(len(payload)), ""); err != nil {
		t.Fatal(err)
	}
	requests := fake.all()
	if len(requests) != 4 {
		t.Fatalf("requests = %d, want initiate, two parts and complete: %+v", len(requests), requests)
	}
	if requests[0].Method != http.MethodPost || !strings.Contains(requests[0].RawQuery, "uploads") {
		t.Errorf("first request = %s ?%s, want multipart initiate", requests[0].Method, requests[0].RawQuery)
	}
	if requests[1].ContentLength != PartSize || requests[2].ContentLength != 1024 {
		t.Errorf("part sizes = %d, %d; want %d, 1024", requests[1].ContentLength, requests[2].ContentLength, PartSize)
	}
	for _, r := range requests[1:3] {
		if len(r.TransferEncoding) != 0 {
			t.Errorf("part request used chunked encoding: %v", r.TransferEncoding)
		}
	}
	if requests[3].Method != http.MethodPost || !strings.Contains(requests[3].RawQuery, "uploadId") {
		t.Errorf("last request = %s ?%s, want complete", requests[3].Method, requests[3].RawQuery)
	}
}

func TestKeyLayout(t *testing.T) {
	digest := digestA
	hexPart := strings.TrimPrefix(digest, "sha256:")

	blobPrefixed, err := BlobKey("registry/", digest)
	if err != nil {
		t.Fatal(err)
	}
	blobBare, err := BlobKey("", digest)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := ManifestKey("registry/", digest)
	if err != nil {
		t.Fatal(err)
	}
	manifestType, err := ManifestTypeKey("registry/", digest)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		got  string
		want string
	}{
		{"blob with prefix", blobPrefixed, "registry/sha256/" + hexPart},
		{"blob without prefix", blobBare, "sha256/" + hexPart},
		{"manifest", manifest, "registry/manifests/sha256/" + hexPart},
		{"manifest type", manifestType, "registry/manifests/sha256/" + hexPart + ".type"},
		{"tag", TagKey("registry/", "drycc/app", "v1"), "registry/tags/drycc/app/v1.json"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

func TestKeyRejectsBadDigests(t *testing.T) {
	for _, digest := range []string{
		"sha512:" + strings.Repeat("a", 64),
		"sha256:abc",
		"sha256:" + strings.Repeat("A", 64),
		"",
	} {
		if _, err := BlobKey("", digest); err == nil {
			t.Errorf("digest %q accepted", digest)
		}
		if _, err := ManifestKey("", digest); err == nil {
			t.Errorf("digest %q accepted for manifests", digest)
		}
	}
}

func TestNewTargetResolvesCredentials(t *testing.T) {
	t.Setenv("SIGNPOST_TEST_KEY", "env-key")
	t.Setenv("SIGNPOST_TEST_SECRET", "env-secret")
	data := `
queue:
  path: /var/lib/signpost-sync/queue.db
origin:
  registry: http://127.0.0.1:5000
  token_url: http://127.0.0.1:5000/token
  allowed_repository_prefixes: ["drycc/"]
targets:
  literal:
    endpoint: http://127.0.0.1:9002
    region: us-east-1
    bucket: b
    path_style: true
    auth:
      access_key: literal-key
      secret_key: literal-secret
  envref:
    endpoint: http://127.0.0.1:9002
    region: us-east-1
    bucket: b
    path_style: true
    auth:
      access_key: ${SIGNPOST_TEST_KEY}
      secret_key: ${SIGNPOST_TEST_SECRET}
  unset:
    endpoint: http://127.0.0.1:9002
    region: us-east-1
    bucket: b
    path_style: true
    auth:
      access_key: ${SIGNPOST_UNSET_KEY}
      secret_key: literal-secret
`
	t.Setenv("SIGNPOST_UNSET_KEY", "")
	cfg, err := config.ParseSync([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"literal", "envref"} {
		if _, err := NewTarget(context.Background(), name, cfg.Targets[name]); err != nil {
			t.Errorf("target %s: %v", name, err)
		}
	}
	if _, err := NewTarget(context.Background(), "unset", cfg.Targets["unset"]); err == nil ||
		!strings.Contains(err.Error(), "SIGNPOST_UNSET_KEY") {
		t.Fatalf("unset target error = %v, want the variable name", err)
	}
}
