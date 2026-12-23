// Copyright 2018 The Go Cloud Development Kit Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gcsblob

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/go-cmp/cmp"
	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/blob/drivertest"
	"gocloud.dev/gcerrors"
	"gocloud.dev/gcp"
	"gocloud.dev/internal/testing/setup"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

const (
	// These constants capture values that were used during the last -record.
	//
	// If you want to use --record mode,
	// 1. Create a bucket in your GCP project:
	//    https://console.cloud.google.com/storage/browser, then "Create Bucket".
	// 2. Update the bucketName constant to your bucket name.
	// 3. Create a service account in your GCP project and update the
	//    serviceAccountID constant to it.
	// 4. Download a private key to a .pem file as described here:
	//    https://godoc.org/cloud.google.com/go/storage#SignedURLOptions
	//    and pass a path to it via the --privatekey flag.
	//    * Download p12 key
	//    * openssl pkcs12 -in gcs-private-key.p12 -passin pass:notasecret -out gcs-private-key.pem -nodes
	//    * Edit gcs-private-key.pem and delete the first part of the .pem file, up to and include -----END CERTIFICATE-----

	bucketName = "go-cloud-blob-test-bucket"
	// This bucket should be zonal.
	bucketNameZonal  = "go-cloud-blob-test-bucket-zonal"
	serviceAccountID = "storage-updater@go-cloud-test-216917.iam.gserviceaccount.com"
)

var pathToPrivateKey = flag.String("privatekey", "", "path to .pem file containing private key (required for --record); defaults to ~/Downloads/gcs-private-key.pem")

func closeWithErrorCheck(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("failed to close: %v", err)
	}
}

type harness struct {
	client *gcp.HTTPClient
	opts   *Options
	rt     http.RoundTripper
	closer func()
}

func newHarness(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
	t.Helper()

	opts := &Options{GoogleAccessID: serviceAccountID}
	if *setup.Record {
		if *pathToPrivateKey == "" {
			usr, _ := user.Current()
			*pathToPrivateKey = filepath.Join(usr.HomeDir, "Downloads", "gcs-private-key.pem")
		}
		// Use a real private key for signing URLs during -record.
		pk, err := os.ReadFile(*pathToPrivateKey)
		if err != nil {
			t.Fatalf("Couldn't find private key at %v: %v", *pathToPrivateKey, err)
		}
		opts.PrivateKey = pk
	} else {
		// Use a dummy signer in replay mode.
		opts.SignBytes = func(b []byte) ([]byte, error) { return []byte("signed!"), nil }
	}
	client, rt, done := setup.NewGCPClient(ctx, t)
	return &harness{client: client, opts: opts, rt: rt, closer: done}, nil
}

func (h *harness) HTTPClient() *http.Client {
	return &http.Client{Transport: h.rt}
}

func (h *harness) MakeDriver(ctx context.Context) (driver.Bucket, error) {
	return openBucket(ctx, h.client, bucketName, h.opts)
}

func (h *harness) MakeDriverForNonexistentBucket(ctx context.Context) (driver.Bucket, error) {
	return openBucket(ctx, h.client, "bucket-does-not-exist", h.opts)
}

func (*harness) SupportsCopy() bool               { return true }
func (*harness) SupportsNonSlashDelimiters() bool { return true }
func (*harness) SkipDownloadAt() bool             { return false }

func (h *harness) Close() {
	h.closer()
}

func TestConformance(t *testing.T) {
	drivertest.RunConformanceTests(t, newHarness, []drivertest.AsTest{verifyContentLanguage{}})
}

func TestOpenBucketGRPC(t *testing.T) {
	ctx := context.Background()
	client, cleanup, err := DialGRPC(ctx, nil) // unauthenticated; no RPCs are made here
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	for _, test := range []struct {
		name       string
		client     *storage.Client
		bucketName string
		opts       *Options
		wantErr    string
	}{
		{name: "ok", client: client, bucketName: "mybucket"},
		{name: "ok, nil Options", client: client, bucketName: "mybucket", opts: nil},
		{name: "nil client", bucketName: "mybucket", wantErr: "client is required"},
		{name: "empty bucket name", client: client, wantErr: "bucketName is required"},
		{
			name:       "Options.Client also set",
			client:     client,
			bucketName: "mybucket",
			opts:       &Options{Client: client},
			wantErr:    "Options.Client must be nil",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			b, err := OpenBucketGRPC(test.client, test.bucketName, test.opts)
			if test.wantErr != "" {
				if err == nil {
					t.Fatalf("got nil error, want one containing %q", test.wantErr)
				}
				if !strings.Contains(err.Error(), test.wantErr) {
					t.Errorf("got error %q, want it to contain %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// The caller owns the client, so closing the bucket must leave it
			// usable rather than closing it.
			if err := b.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
			if _, err := OpenBucketGRPC(client, "mybucket", nil); err != nil {
				t.Errorf("client was closed by bucket.Close: %v", err)
			}
		})
	}
}

// storageGRPCEndpoint is dialed during --record, and replayed from a golden
// file otherwise.
const storageGRPCEndpoint = "storage.googleapis.com:443"

// grpcHarness runs the conformance tests over the Cloud Storage gRPC API,
// recording to and replaying from golden files the same way newHarness does.
type grpcHarness struct {
	client  *storage.Client
	zonal   bool
	cleanup func()
}

func newGRPCHarness(zonal bool) func(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
	return func(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
		t.Helper()
		conn, done := setup.NewGCPgRPCConn(ctx, t, storageGRPCEndpoint, "blob")
		opts := []option.ClientOption{option.WithGRPCConn(conn)}
		if zonal {
			opts = append(opts, storage.WithAppendableUploads(), storage.WithGRPCBidiReads())
		}
		// The connection carries credentials when recording and is a replayer
		// otherwise, so this deliberately does not go through DialGRPC.
		client, err := storage.NewGRPCClient(ctx, opts...)
		if err != nil {
			done()
			return nil, err
		}
		return &grpcHarness{
			client:  client,
			zonal:   zonal,
			cleanup: func() { _ = client.Close(); done() },
		}, nil
	}
}

func (h *grpcHarness) MakeDriver(ctx context.Context) (driver.Bucket, error) {
	name := bucketName
	if h.zonal {
		name = bucketNameZonal
	}
	return openBucket(ctx, nil, name, &Options{Client: h.client})
}

func (h *grpcHarness) MakeDriverForNonexistentBucket(ctx context.Context) (driver.Bucket, error) {
	return openBucket(ctx, nil, "bucket-does-not-exist", &Options{Client: h.client})
}

// HTTPClient returns nil: without a GoogleAccessID and a signer, SignedURL
// reports Unimplemented and drivertest skips the checks that would need this.
// SignedURL is signed client-side and is unaffected by the transport.
func (*grpcHarness) HTTPClient() *http.Client { return nil }

func (h *grpcHarness) SupportsCopy() bool               { return !h.zonal }
func (h *grpcHarness) SupportsNonSlashDelimiters() bool { return !h.zonal }
func (*grpcHarness) SkipDownloadAt() bool               { return false }

func (h *grpcHarness) Close() { h.cleanup() }

// TestConformanceGRPC runs the conformance suite over the Cloud Storage gRPC API.
func TestConformanceGRPC(t *testing.T) {
	drivertest.RunConformanceTests(t, newGRPCHarness(false), []drivertest.AsTest{verifyContentLanguage{}})
}

// TestConformanceGRPCZonal runs the conformance suite over the Cloud Storage
// gRPC API with the zonal bucket APIs enabled, which is what a Rapid Storage
func TestConformanceGRPCZonal(t *testing.T) {
	drivertest.RunConformanceTests(t, newGRPCHarness(true), []drivertest.AsTest{verifyContentLanguage{}})
}

func BenchmarkGcsblob(b *testing.B) {
	ctx := context.Background()
	creds, err := gcp.DefaultCredentials(ctx)
	if err != nil {
		b.Fatal(err)
	}
	client, err := gcp.NewHTTPClient(gcp.DefaultTransport(), gcp.CredentialsTokenSource(creds))
	if err != nil {
		b.Fatal(err)
	}
	bkt, err := OpenBucket(context.Background(), client, bucketName, nil)
	if err != nil {
		b.Fatal(err)
	}
	drivertest.RunBenchmarks(b, bkt)
}

const language = "nl"

// verifyContentLanguage uses As to access the underlying GCS types and
// read/write the ContentLanguage field.
type verifyContentLanguage struct{}

func (verifyContentLanguage) Name() string {
	return "verify ContentLanguage can be written and read through As"
}

func (verifyContentLanguage) BucketCheck(b *blob.Bucket) error {
	var client *storage.Client
	if !b.As(&client) {
		return errors.New("Bucket.As failed")
	}
	return nil
}

func (verifyContentLanguage) ErrorCheck(b *blob.Bucket, err error) error {
	// Can't really verify this one because the storage library returns
	// a sentinel error, storage.ErrObjectNotExist, for "not exists"
	// instead of the supported As type googleapi.Error.
	// Call ErrorAs anyway, and expect it to fail.
	var to *googleapi.Error
	if b.ErrorAs(err, &to) {
		return errors.New("expected ErrorAs to fail")
	}
	return nil
}

func (verifyContentLanguage) BeforeRead(as func(any) bool) error {
	var objp **storage.ObjectHandle
	if !as(&objp) {
		return errors.New("BeforeRead.As failed to get ObjectHandle")
	}
	var sr *storage.Reader
	if !as(&sr) {
		return errors.New("BeforeRead.As failed to get Reader")
	}
	return nil
}

func (verifyContentLanguage) BeforeWrite(as func(any) bool) error {
	var objp **storage.ObjectHandle
	if !as(&objp) {
		return errors.New("Writer.As failed to get ObjectHandle")
	}
	var sw *storage.Writer
	if !as(&sw) {
		return errors.New("Writer.As failed to get Writer")
	}
	sw.ContentLanguage = language
	return nil
}

func (verifyContentLanguage) BeforeCopy(as func(any) bool) error {
	var coh *CopyObjectHandles
	if !as(&coh) {
		return errors.New("BeforeCopy.As failed to get CopyObjectHandles")
	}
	var copier *storage.Copier
	if !as(&copier) {
		return errors.New("BeforeCopy.As failed")
	}
	return nil
}

func (verifyContentLanguage) BeforeDelete(as func(any) bool) error {
	var objp **storage.ObjectHandle
	if !as(&objp) {
		return errors.New("BeforeDelete.As failed to get ObjectHandle")
	}
	return nil
}

func (verifyContentLanguage) BeforeList(as func(any) bool) error {
	var q *storage.Query
	if !as(&q) {
		return errors.New("List.As failed")
	}
	// Nothing to do.
	return nil
}

func (verifyContentLanguage) BeforeSign(as func(any) bool) error {
	var opts *storage.SignedURLOptions
	if !as(&opts) {
		return errors.New("BeforeSign.As failed")
	}
	// Nothing to do.
	return nil
}

func (verifyContentLanguage) AttributesCheck(attrs *blob.Attributes) error {
	var oa storage.ObjectAttrs
	if !attrs.As(&oa) {
		return errors.New("Attributes.As returned false")
	}
	if got := oa.ContentLanguage; got != language {
		return fmt.Errorf("got %q want %q", got, language)
	}
	return nil
}

func (verifyContentLanguage) ReaderCheck(r *blob.Reader) error {
	var rr *storage.Reader
	if !r.As(&rr) {
		return errors.New("Reader.As returned false")
	}
	// GCS doesn't return Content-Language via storage.Reader.
	return nil
}

func (verifyContentLanguage) ListObjectCheck(o *blob.ListObject) error {
	var oa storage.ObjectAttrs
	if !o.As(&oa) {
		return errors.New("ListObject.As returned false")
	}
	if o.IsDir {
		return nil
	}
	if got := oa.ContentLanguage; got != language {
		return fmt.Errorf("got %q want %q", got, language)
	}
	return nil
}

// GCS-specific unit tests.
func TestBufferSize(t *testing.T) {
	tests := []struct {
		size     int
		sizeHint int
		want     int
	}{
		{
			size: 5 * 1024 * 1024,
			want: 5 * 1024 * 1024,
		},
		{
			size: 0,
			want: googleapi.DefaultUploadChunkSize,
		},
		{
			size: -1024,
			want: 0,
		},
		{
			sizeHint: 10 * 1024,
			want:     10*1024 + 1,
		},
		{
			sizeHint: googleapi.DefaultUploadChunkSize - 1,
			want:     googleapi.DefaultUploadChunkSize,
		},
		{
			sizeHint: googleapi.DefaultUploadChunkSize,
			want:     googleapi.DefaultUploadChunkSize,
		},
		{
			size:     5 * 1024 * 1024,
			sizeHint: 10 * 1024,
			want:     5 * 1024 * 1024,
		},
		{
			size:     -1024,
			sizeHint: 10 * 1024,
			want:     0,
		},
	}
	for i, test := range tests {
		got := bufferSize(test.size, test.sizeHint)
		if got != test.want {
			t.Errorf("%d) got buffer size %d, want %d", i, got, test.want)
		}
	}
}

// TestWriteAllChunkSize checks that WriteAll doesn't give the storage.Writer
// a buffer larger than the blob.
func TestWriteAllChunkSize(t *testing.T) {
	ctx := context.Background()
	b, err := OpenBucket(ctx, &gcp.HTTPClient{}, "bucket", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)

	errStop := errors.New("stop before upload")
	chunkSize := func(t *testing.T, write func(*blob.WriterOptions) error, bufferSize int) int {
		got := -1
		opts := &blob.WriterOptions{
			BufferSize:  bufferSize,
			ContentType: "application/octet-stream",
			BeforeWrite: func(as func(any) bool) error {
				var sw *storage.Writer
				if as(&sw) {
					got = sw.ChunkSize
				}
				return errStop
			},
		}
		if err := write(opts); !errors.Is(err, errStop) {
			t.Fatalf("got err %v, want %v", err, errStop)
		}
		return got
	}
	writeAll := func(n int) func(*blob.WriterOptions) error {
		return func(opts *blob.WriterOptions) error {
			return b.WriteAll(ctx, "key", make([]byte, n), opts)
		}
	}
	// Without ContentType, the driver writer is created after content type detection.
	writeAllDetect := func(n int) func(*blob.WriterOptions) error {
		return func(opts *blob.WriterOptions) error {
			opts.ContentType = ""
			return b.WriteAll(ctx, "key", make([]byte, n), opts)
		}
	}
	newWriter := func(opts *blob.WriterOptions) error {
		_, err := b.NewWriter(ctx, "key", opts)
		return err
	}

	tests := []struct {
		description string
		write       func(*blob.WriterOptions) error
		bufferSize  int
		want        int
	}{
		{"WriteAll small", writeAll(10 * 1024), 0, 10*1024 + 1},
		{"WriteAll empty", writeAll(0), 0, 2},
		{"WriteAll small without ContentType", writeAllDetect(10 * 1024), 0, 10*1024 + 1},
		{"WriteAll default size", writeAll(googleapi.DefaultUploadChunkSize), 0, googleapi.DefaultUploadChunkSize},
		{"WriteAll with BufferSize", writeAll(10 * 1024), 5 * 1024 * 1024, 5 * 1024 * 1024},
		{"NewWriter", newWriter, 0, googleapi.DefaultUploadChunkSize},
	}
	for _, test := range tests {
		t.Run(test.description, func(t *testing.T) {
			if got := chunkSize(t, test.write, test.bufferSize); got != test.want {
				t.Errorf("got ChunkSize %d, want %d", got, test.want)
			}
		})
	}
}

func TestOpenBucket(t *testing.T) {
	tests := []struct {
		description string
		bucketName  string
		nilClient   bool
		want        string
		wantErr     bool
	}{
		{
			description: "empty bucket name results in error",
			wantErr:     true,
		},
		{
			description: "nil client results in error",
			bucketName:  "foo",
			nilClient:   true,
			wantErr:     true,
		},
		{
			description: "success",
			bucketName:  "foo",
			want:        "foo",
		},
	}

	ctx := context.Background()
	for _, test := range tests {
		t.Run(test.description, func(t *testing.T) {
			var client *gcp.HTTPClient
			if !test.nilClient {
				var done func()
				client, _, done = setup.NewGCPClient(ctx, t)
				defer done()
			}

			// Create driver impl.
			drv, err := openBucket(ctx, client, test.bucketName, nil)
			if (err != nil) != test.wantErr {
				t.Errorf("got err %v want error %v", err, test.wantErr)
			}
			if err == nil && drv != nil && drv.name != test.want {
				t.Errorf("got %q want %q", drv.name, test.want)
			}

			// Create portable type.
			b, err := OpenBucket(ctx, client, test.bucketName, nil)
			if b != nil {
				defer closeWithErrorCheck(t, b)
			}
			if (err != nil) != test.wantErr {
				t.Errorf("got err %v want error %v", err, test.wantErr)
			}
		})
	}
}

// TestBeforeReadNonExistentKey tests using BeforeRead on a nonexistent key.
func TestBeforeReadNonExistentKey(t *testing.T) {
	ctx := context.Background()
	h, err := newHarness(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	drv, err := h.MakeDriver(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bucket := blob.NewBucket(drv)
	defer closeWithErrorCheck(t, bucket)

	// Try reading a nonexistent key.
	_, err = bucket.NewReader(ctx, "nonexistent-key", &blob.ReaderOptions{
		BeforeRead: func(asFunc func(any) bool) error {
			var objp **storage.ObjectHandle
			if !asFunc(&objp) {
				return errors.New("Reader.As failed to get ObjectHandle")
			}
			var rp *storage.Reader
			if asFunc(&rp) {
				return errors.New("Reader.As unexpectedly got storage.Reader")
			}
			return nil
		},
	})
	if err == nil || gcerrors.Code(err) != gcerrors.NotFound {
		t.Errorf("got error %v, wanted NotFound for Read", err)
	}
}

// closeCountingTransport counts how many response bodies are closed.
type closeCountingTransport struct {
	base   http.RoundTripper
	closed atomic.Int32
}

func (t *closeCountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err == nil {
		resp.Body = &countingBody{ReadCloser: resp.Body, closed: &t.closed}
	}
	return resp, err
}

type countingBody struct {
	io.ReadCloser
	closed *atomic.Int32
}

func (b *countingBody) Close() error {
	b.closed.Add(1)
	return b.ReadCloser.Close()
}

// TestNewRangeReaderBeforeReadError verifies that NewRangeReader closes the
// Reader made for BeforeRead when BeforeRead returns an error.
func TestNewRangeReaderBeforeReadError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello world")
	}))
	defer srv.Close()

	ctx := context.Background()
	rt := &closeCountingTransport{base: http.DefaultTransport}
	client, err := storage.NewClient(ctx, option.WithHTTPClient(&http.Client{Transport: rt}), option.WithEndpoint(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	drv := &bucket{name: "bucket", client: client, opts: &Options{}}

	errBeforeRead := errors.New("before read failed")
	_, err = drv.NewRangeReader(ctx, "key", 0, -1, &driver.ReaderOptions{
		BeforeRead: func(as func(any) bool) error {
			var r *storage.Reader
			if !as(&r) {
				return errors.New("BeforeRead.As failed to get Reader")
			}
			return errBeforeRead
		},
	})
	if !errors.Is(err, errBeforeRead) {
		t.Fatalf("got error %v, want %v", err, errBeforeRead)
	}
	if got := rt.closed.Load(); got != 1 {
		t.Errorf("closed %d response bodies, want 1", got)
	}
}

// TestPreconditions tests setting of ObjectHandle preconditions via As.
func TestPreconditions(t *testing.T) {
	const (
		key     = "precondition-key"
		key2    = "precondition-key2"
		content = "hello world"
	)

	ctx := context.Background()
	h, err := newHarness(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	drv, err := h.MakeDriver(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bucket := blob.NewBucket(drv)
	defer closeWithErrorCheck(t, bucket)

	// Try writing with a failing precondition.
	if err := bucket.WriteAll(ctx, key, []byte(content), &blob.WriterOptions{
		BeforeWrite: func(asFunc func(any) bool) error {
			var objp **storage.ObjectHandle
			if !asFunc(&objp) {
				return errors.New("Writer.As failed to get ObjectHandle")
			}
			// Replace the ObjectHandle with a new one that adds Conditions.
			*objp = (*objp).If(storage.Conditions{GenerationMatch: -999})
			return nil
		},
	}); err == nil || gcerrors.Code(err) != gcerrors.FailedPrecondition {
		t.Errorf("got error %v, wanted FailedPrecondition for Write", err)
	}

	// Repeat with a precondition that will pass.
	if err := bucket.WriteAll(ctx, key, []byte(content), &blob.WriterOptions{
		BeforeWrite: func(asFunc func(any) bool) error {
			var objp **storage.ObjectHandle
			if !asFunc(&objp) {
				return errors.New("Writer.As failed to get ObjectHandle")
			}
			// Replace the ObjectHandle with a new one that adds Conditions.
			*objp = (*objp).If(storage.Conditions{DoesNotExist: true})
			return nil
		},
	}); err != nil {
		t.Errorf("got error %v, wanted nil", err)
	}
	defer func() {
		if err := bucket.Delete(ctx, key); err != nil {
			t.Errorf("failed to Delete: %v", err)
		}
	}()

	// Try reading with a failing precondition.
	_, err = bucket.NewReader(ctx, key, &blob.ReaderOptions{
		BeforeRead: func(asFunc func(any) bool) error {
			var objp **storage.ObjectHandle
			if !asFunc(&objp) {
				return errors.New("Reader.As failed to get ObjectHandle")
			}
			// Replace the ObjectHandle with a new one.
			*objp = (*objp).Generation(999999)
			return nil
		},
	})
	if err == nil || gcerrors.Code(err) != gcerrors.NotFound {
		t.Errorf("got error %v, wanted NotFound for Read", err)
	}

	attrs, err := bucket.Attributes(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	var oa storage.ObjectAttrs
	if !attrs.As(&oa) {
		t.Fatal("Attributes.As failed")
	}
	generation := oa.Generation

	// Repeat with a precondition that will pass.
	reader, err := bucket.NewReader(ctx, key, &blob.ReaderOptions{
		BeforeRead: func(asFunc func(any) bool) error {
			var objp **storage.ObjectHandle
			if !asFunc(&objp) {
				return errors.New("Reader.As failed to get ObjectHandle")
			}
			// Replace the ObjectHandle with a new one.
			*objp = (*objp).Generation(generation)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, reader)
	gotBytes, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(gotBytes); got != content {
		t.Errorf("got %q want %q", got, content)
	}

	// Try copying with a failing precondition on Dst.
	err = bucket.Copy(ctx, key2, key, &blob.CopyOptions{
		BeforeCopy: func(asFunc func(any) bool) error {
			var coh *CopyObjectHandles
			if !asFunc(&coh) {
				return errors.New("Copy.As failed to get CopyObjectHandles")
			}
			// Replace the dst ObjectHandle with a new one.
			coh.Dst = coh.Dst.If(storage.Conditions{GenerationMatch: -999})
			return nil
		},
	})
	if err == nil || gcerrors.Code(err) != gcerrors.FailedPrecondition {
		t.Errorf("got error %v, wanted FailedPrecondition for Copy", err)
	}

	// Try copying with a failing precondition on Src.
	err = bucket.Copy(ctx, key2, key, &blob.CopyOptions{
		BeforeCopy: func(asFunc func(any) bool) error {
			var coh *CopyObjectHandles
			if !asFunc(&coh) {
				return errors.New("Copy.As failed to get CopyObjectHandles")
			}
			// Replace the src ObjectHandle with a new one.
			coh.Src = coh.Src.Generation(9999999)
			return nil
		},
	})
	if err == nil || gcerrors.Code(err) != gcerrors.NotFound {
		t.Errorf("got error %v, wanted NotFound for Copy", err)
	}

	// Repeat with preconditions on Dst and Src that will succeed.
	err = bucket.Copy(ctx, key2, key, &blob.CopyOptions{
		BeforeCopy: func(asFunc func(any) bool) error {
			var coh *CopyObjectHandles
			if !asFunc(&coh) {
				return errors.New("Reader.As failed to get CopyObjectHandles")
			}
			coh.Dst = coh.Dst.If(storage.Conditions{DoesNotExist: true})
			coh.Src = coh.Src.Generation(generation)
			return nil
		},
	})
	if err != nil {
		t.Error(err)
	}
	defer func() {
		if err := bucket.Delete(ctx, key2); err != nil {
			t.Errorf("failed to Delete: %v", err)
		}
	}()
}

func TestURLOpenerForParams(t *testing.T) {
	// Create a file for use as a dummy private key file.
	privateKey := []byte("some content")
	pkFile, err := os.CreateTemp("", "my-private-key")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(pkFile.Name()) }()
	if _, err := pkFile.Write(privateKey); err != nil {
		t.Fatal(err)
	}
	if err := pkFile.Close(); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		currOpts   Options
		query      url.Values
		wantOpts   Options
		wantParams urlParams
		wantClient bool
		wantErr    bool
	}{
		{
			name: "InvalidParam",
			query: url.Values{
				"foo": {"bar"},
			},
			wantErr: true,
		},
		{
			name: "AccessID",
			query: url.Values{
				"access_id": {"bar"},
			},
			wantOpts: Options{GoogleAccessID: "bar"},
		},
		{
			name:     "AccessID override",
			currOpts: Options{GoogleAccessID: "foo"},
			query: url.Values{
				"access_id": {"bar"},
			},
			wantOpts: Options{GoogleAccessID: "bar"},
		},
		{
			name:     "AccessID override to - makes new client",
			currOpts: Options{GoogleAccessID: "foo"},
			query: url.Values{
				"access_id": {"-"},
			},
			wantOpts:   Options{}, // cleared
			wantParams: urlParams{anonymous: true},
			wantClient: true,
		},
		{
			name:     "AccessID not overridden",
			currOpts: Options{GoogleAccessID: "bar"},
			wantOpts: Options{GoogleAccessID: "bar"},
		},
		{
			name: "Invalid value for anonymous",
			query: url.Values{
				"anonymous": {"bad"},
			},
			wantErr: true,
		},
		{
			name:     "Anonymous",
			currOpts: Options{GoogleAccessID: "foo"},
			query: url.Values{
				"anonymous": {"true"},
			},
			wantOpts:   Options{}, // cleared
			wantParams: urlParams{anonymous: true},
			wantClient: true,
		},
		{
			name: "BadPrivateKeyPath",
			query: url.Values{
				"private_key_path": {"/path/does/not/exist"},
			},
			wantErr: true,
		},
		{
			name: "PrivateKeyPath",
			query: url.Values{
				"private_key_path": {pkFile.Name()},
			},
			wantOpts: Options{PrivateKey: privateKey},
		},
		{
			name:     "PrivateKey cleared",
			currOpts: Options{PrivateKey: privateKey},
			query: url.Values{
				"private_key_path": {""},
			},
			wantOpts: Options{},
		},
		{
			name: "GRPC",
			query: url.Values{
				"grpc": {"true"},
			},
			wantOpts:   Options{},
			wantParams: urlParams{useGRPC: true},
		},
		{
			name: "Invalid value for grpc",
			query: url.Values{
				"grpc": {"bad"},
			},
			wantErr: true,
		},
		{
			name: "Zonal",
			query: url.Values{
				"zonal": {"true"},
			},
			wantOpts: Options{},
			// zonal=true implies grpc=true.
			wantParams: urlParams{useGRPC: true, useZonal: true},
		},
		{
			name: "Zonal with explicit grpc",
			query: url.Values{
				"grpc":  {"true"},
				"zonal": {"true"},
			},
			wantOpts:   Options{},
			wantParams: urlParams{useGRPC: true, useZonal: true},
		},
		{
			name: "Zonal false",
			query: url.Values{
				"zonal": {"false"},
			},
			wantOpts: Options{},
		},
		{
			name: "Zonal conflicts with grpc=false",
			query: url.Values{
				"grpc":  {"false"},
				"zonal": {"true"},
			},
			wantErr: true,
		},
		{
			name: "Invalid value for zonal",
			query: url.Values{
				"zonal": {"bad"},
			},
			wantErr: true,
		},
		{
			name: "AccessID change clears PrivateKey and MakeSignBytes",
			currOpts: Options{
				GoogleAccessID: "foo",
				PrivateKey:     privateKey,
				MakeSignBytes: func(context.Context) SignBytesFunc {
					return func([]byte) ([]byte, error) {
						return nil, context.DeadlineExceeded
					}
				},
			},
			query: url.Values{
				"access_id": {"bar"},
			},
			wantOpts: Options{GoogleAccessID: "bar"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			o := &URLOpener{Options: test.currOpts}
			got, gotClient, gotParams, err := o.forParams(test.query)
			if (err != nil) != test.wantErr {
				t.Errorf("got err %v want error %v", err, test.wantErr)
			}
			if err != nil {
				return
			}
			if diff := cmp.Diff(got, &test.wantOpts); diff != "" {
				t.Errorf("opener.forParams(...) diff (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(gotParams, test.wantParams, cmp.AllowUnexported(urlParams{})); diff != "" {
				t.Errorf("opener.forParams(...) params diff (-want +got):\n%s", diff)
			}
			if test.wantClient != (gotClient != nil) {
				t.Errorf("opener.forParams client return value was unexpected, got %v want %v", gotClient != nil, test.wantClient)
			}
		})
	}
}

func TestOpenBucketFromURL(t *testing.T) {
	cleanup := setup.FakeGCPDefaultCredentials(t)
	defer cleanup()

	pkFile, err := os.CreateTemp("", "my-private-key")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(pkFile.Name()) }()
	if err := os.WriteFile(pkFile.Name(), []byte("key"), 0o666); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		URL     string
		WantErr bool
	}{
		// OK.
		{"gs://mybucket", false},
		// OK, setting access_id.
		{"gs://mybucket?access_id=foo", false},
		// OK, setting private_key_path.
		{"gs://mybucket?private_key_path=" + pkFile.Name(), false},
		// OK, clearing any pre-existing private key.
		{"gs://mybucket?private_key_path=", false},
		// OK, setting universe_domain.
		{"gs://mybucket?universe_domain=example.com", false},
		// OK, universe_domain with empty value.
		{"gs://mybucket?universe_domain=", false},
		// OK, using the gRPC API.
		{"gs://mybucket?grpc=true", false},
		// Invalid value for grpc.
		{"gs://mybucket?grpc=bad", true},
		// OK, using the zonal APIs (required for Rapid Storage buckets).
		{"gs://mybucket?zonal=true", false},
		// Invalid value for zonal.
		{"gs://mybucket?zonal=bad", true},
		// zonal=true cannot be combined with grpc=false.
		{"gs://mybucket?zonal=true&grpc=false", true},
		// OK, gRPC without credentials.
		{"gs://mybucket?grpc=true&anonymous=true", false},
		{"gs://mybucket?zonal=true&anonymous=true", false},
		// Invalid private_key_path.
		{"gs://mybucket?private_key_path=invalid-path", true},
		// Invalid parameter.
		{"gs://mybucket?param=value", true},
	}

	ctx := context.Background()
	for _, test := range tests {
		b, err := blob.OpenBucket(ctx, test.URL)
		if b != nil {
			defer closeWithErrorCheck(t, b)
		}
		if (err != nil) != test.WantErr {
			t.Errorf("%s: got error %v, want error %v", test.URL, err, test.WantErr)
		}
	}
}

func TestReadDefaultCredentials(t *testing.T) {
	tests := []struct {
		givenJSON      string
		WantAccessID   string
		WantPrivateKey []byte
	}{
		// Variant A: service account file
		{
			`{
			"type": "service_account",
			"project_id": "project-id",
			"private_key_id": "key-id",
			"private_key": "-----BEGIN PRIVATE KEY-----\nprivate-key\n-----END PRIVATE KEY-----\n",
			"client_email": "service-account-email",
			"client_id": "client-id",
			"auth_uri": "https://accounts.google.com/o/oauth2/auth",
			"token_uri": "https://accounts.google.com/o/oauth2/token",
			"auth_provider_x509_cert_url": "https://www.googleapis.com/oauth2/v1/certs",
			"client_x509_cert_url": "https://www.googleapis.com/robot/v1/metadata/x509/service-account-email"
		  }`,
			"service-account-email",
			[]byte("-----BEGIN PRIVATE KEY-----\nprivate-key\n-----END PRIVATE KEY-----\n"),
		},
		// Variant A: credentials file absent a private key (stripped)
		{
			`{
			"google": {},
			"client_email": "service-account-email",
			"client_id": "client-id"
		  }`,
			"service-account-email",
			[]byte(""),
		},
		// Variant B: obtained through the REST API
		{
			`{
			"name": "projects/project-id/serviceAccounts/service-account-email/keys/key-id",
			"privateKeyType": "TYPE_GOOGLE_CREDENTIALS_FILE",
			"privateKeyData": "private-key",
			"validAfterTime": "date",
			"validBeforeTime": "date",
			"keyAlgorithm": "KEY_ALG_RSA_2048"
		  }`,
			"service-account-email",
			[]byte("private-key"),
		},
		// An empty input shall not throw an exception
		{"", "", nil},
	}

	for i, test := range tests {
		inJSON := []byte(test.givenJSON)
		if len(test.givenJSON) == 0 {
			inJSON = nil
		}

		gotAccessID, gotPrivateKey := readDefaultCredentials(inJSON)
		if gotAccessID != test.WantAccessID || string(gotPrivateKey) != string(test.WantPrivateKey) {
			t.Errorf("Mismatched field values in case %d:\n -- got:  %v, %v\n -- want: %v, %v", i,
				gotAccessID, gotPrivateKey,
				test.WantAccessID, test.WantPrivateKey,
			)
		}
	}
}

func TestRemainingSignedURLSchemes(t *testing.T) {
	tests := []struct {
		name          string
		currOpts      Options
		wantSignedURL string // Not the actual URL, which is subject to change, but a mimickry.
		wantErr       bool
	}{
		{
			name:    "no scheme available, error",
			wantErr: true,
		},
		{
			name: "too many schemes configured",
			currOpts: Options{
				GoogleAccessID: "foo",
				PrivateKey:     []byte("private-key"),
				SignBytes: func([]byte) ([]byte, error) {
					return []byte("signed"), nil
				},
			},
			wantErr: true,
		},
		{
			name: "SignBytes",
			currOpts: Options{
				GoogleAccessID: "foo",
				SignBytes: func([]byte) ([]byte, error) {
					return []byte("signed"), nil
				},
			},
			wantSignedURL: "https://host/go-cloud-blob-test-bucket/some-key?GoogleAccessId=foo&Signature=c2lnbmVk",
		},
		{
			name: "MakeSignBytes is being used",
			currOpts: Options{
				GoogleAccessID: "foo",
				MakeSignBytes: func(context.Context) SignBytesFunc {
					return func([]byte) ([]byte, error) {
						return []byte("signed"), nil
					}
				},
			},
			wantSignedURL: "https://host/go-cloud-blob-test-bucket/some-key?GoogleAccessId=foo&Signature=c2lnbmVk",
		},
	}

	ctx := context.Background()
	signOpts := &driver.SignedURLOptions{
		Expiry: 30 * time.Second,
		Method: http.MethodGet,
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bucket := bucket{name: bucketName, opts: &test.currOpts}

			// SignedURL doesn't check whether a key exists.
			gotURL, gotErr := bucket.SignedURL(ctx, "some-key", signOpts)
			if (gotErr != nil) != test.wantErr {
				t.Errorf("Got unexpected error %v", gotErr)
			}
			if test.wantSignedURL == "" {
				return
			}

			got, _ := url.Parse(gotURL)
			want, _ := url.Parse(test.wantSignedURL)
			gotParams, wantParams := got.Query(), want.Query()
			for _, param := range []string{"GoogleAccessId", "Signature"} {
				if gotParams.Get(param) != wantParams.Get(param) {
					// Print the full URL because the parameter might've not been set at all.
					t.Errorf("Query parameter in SignedURL differs: %v\n -- got URL:  %v\n -- want URL: %v",
						param, got, want)
				}
			}
		})
	}
}

func TestConfigureHTTPTransport(t *testing.T) {
	// The emulator setting skips loading real credentials.
	t.Setenv("STORAGE_EMULATOR_HOST", "localhost:1")

	var configured atomic.Int32
	var gotScheme string
	opener := new(lazyCredsOpener)
	mux := new(blob.URLMux)
	mux.RegisterBucket(Scheme, opener)
	mux.SetOptions(&blob.URLOpenerOptions{
		ConfigureHTTPTransport: func(scheme string, tr *http.Transport) {
			configured.Add(1)
			gotScheme = scheme
			tr.MaxIdleConnsPerHost = 64
		},
	})

	ctx := context.Background()
	for _, s := range []string{"gs://bucket1", "gs://bucket2"} {
		b, err := mux.OpenBucket(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		defer closeWithErrorCheck(t, b)
	}
	if got := configured.Load(); got != 1 {
		t.Errorf("ConfigureHTTPTransport called %d times, want 1", got)
	}
	if gotScheme != Scheme {
		t.Errorf("ConfigureHTTPTransport got scheme %q, want %q", gotScheme, Scheme)
	}

	urlOpener := opener.openers[""].opener
	checkBase := func(name string, rt http.RoundTripper) {
		t.Helper()
		tr, ok := rt.(*http.Transport)
		if !ok {
			t.Fatalf("%s: base transport is %T, want *http.Transport", name, rt)
		}
		if tr.MaxIdleConnsPerHost != 64 {
			t.Errorf("%s: MaxIdleConnsPerHost = %d, want 64", name, tr.MaxIdleConnsPerHost)
		}
		if tr == http.DefaultTransport {
			t.Errorf("%s: http.DefaultTransport was modified instead of a clone", name)
		}
	}
	ot, ok := urlOpener.Client.Transport.(*oauth2.Transport)
	if !ok {
		t.Fatalf("authenticated client: Transport is %T, want *oauth2.Transport", urlOpener.Client.Transport)
	}
	checkBase("authenticated client", ot.Base)
	// The anonymous client uses the transport directly, with no OAuth wrapper.
	checkBase("anonymous client", urlOpener.anonymousClient().Transport)

	if got := http.DefaultTransport.(*http.Transport).MaxIdleConnsPerHost; got == 64 {
		t.Error("http.DefaultTransport was modified")
	}
}

// wrappedTransport is an http.RoundTripper that is not an *http.Transport.
type wrappedTransport struct{ http.RoundTripper }

func TestConfigureHTTPTransportNotHTTPTransport(t *testing.T) {
	t.Setenv("STORAGE_EMULATOR_HOST", "localhost:1")
	orig := http.DefaultTransport
	wrapped := wrappedTransport{orig}
	http.DefaultTransport = wrapped
	t.Cleanup(func() { http.DefaultTransport = orig })

	opener := new(lazyCredsOpener)
	mux := new(blob.URLMux)
	mux.RegisterBucket(Scheme, opener)
	mux.SetOptions(&blob.URLOpenerOptions{
		ConfigureHTTPTransport: func(string, *http.Transport) {
			t.Error("ConfigureHTTPTransport called, want it skipped")
		},
	})
	b, err := mux.OpenBucket(context.Background(), "gs://bucket")
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)
	ot := opener.openers[""].opener.Client.Transport.(*oauth2.Transport)
	if ot.Base != wrapped {
		t.Errorf("base transport = %v, want the wrapped http.DefaultTransport", ot.Base)
	}
}

func TestNoConfigureHTTPTransport(t *testing.T) {
	t.Setenv("STORAGE_EMULATOR_HOST", "localhost:1")
	opener := new(lazyCredsOpener)
	mux := new(blob.URLMux)
	mux.RegisterBucket(Scheme, opener)
	b, err := mux.OpenBucket(context.Background(), "gs://bucket")
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)
	ot := opener.openers[""].opener.Client.Transport.(*oauth2.Transport)
	if ot.Base != http.DefaultTransport {
		t.Errorf("base transport = %v, want http.DefaultTransport", ot.Base)
	}
}

// TestDownloadAtErrorCode checks that errors from parallel downloads map to the same codes as normal reads.
func TestDownloadAtErrorCode(t *testing.T) {
	tests := []struct {
		status int
		want   gcerrors.ErrorCode
	}{
		{http.StatusForbidden, gcerrors.NotFound},
		{http.StatusPreconditionFailed, gcerrors.FailedPrecondition},
		{http.StatusTooManyRequests, gcerrors.ResourceExhausted},
	}
	for _, tc := range tests {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()

			ctx := context.Background()
			client, err := storage.NewClient(ctx, option.WithHTTPClient(srv.Client()), option.WithEndpoint(srv.URL))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			client.SetRetry(storage.WithPolicy(storage.RetryNever))
			b := blob.NewBucket(&bucket{name: "bucket", client: client, opts: &Options{}})
			defer func() { _ = b.Close() }()

			err = b.Download(ctx, "key", &discardWriterAt{}, &blob.ReaderOptions{AllowParallelDownload: true})
			if got := gcerrors.Code(err); got != tc.want {
				t.Errorf("got code %v, want %v (err: %v)", got, tc.want, err)
			}
			var gerr *googleapi.Error
			if !b.ErrorAs(err, &gerr) {
				t.Errorf("ErrorAs failed for %v", err)
			} else if gerr.Code != tc.status {
				t.Errorf("got HTTP status %d, want %d", gerr.Code, tc.status)
			}
		})
	}
}

type discardWriterAt struct{}

func (discardWriterAt) Write(p []byte) (int, error)            { return len(p), nil }
func (discardWriterAt) WriteAt(p []byte, _ int64) (int, error) { return len(p), nil }
