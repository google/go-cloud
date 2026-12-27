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

package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/google/go-cmp/cmp"
	"gocloud.dev/blob/driver"
	"gocloud.dev/gcerrors"
	"gocloud.dev/internal/gcerr"
)

var (
	errFake     = errors.New("fake")
	errNotFound = errors.New("fake not found")
)

func closeWithErrorCheck(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("failed to close: %v", err)
	}
}

func TestExists(t *testing.T) {
	tests := []struct {
		Description string
		Err         error
		Want        bool
		WantErr     bool
	}{
		{
			Description: "no error -> exists",
			Err:         nil,
			Want:        true,
			WantErr:     false,
		},
		{
			Description: "notfound error -> !exists",
			Err:         errNotFound,
			Want:        false,
			WantErr:     false,
		},
		{
			Description: "other error -> error",
			Err:         errFake,
			Want:        false,
			WantErr:     true,
		},
	}

	for _, test := range tests {
		t.Run(test.Description, func(t *testing.T) {
			drv := &fakeAttributes{attributesErr: test.Err}
			b := NewBucket(drv)
			defer closeWithErrorCheck(t, b)
			got, gotErr := b.Exists(context.Background(), "key")
			if got != test.Want {
				t.Errorf("got %v want %v", got, test.Want)
			}
			if (gotErr != nil) != test.WantErr {
				t.Errorf("got err %v want %v", gotErr, test.WantErr)
			}
		})
	}
}

// fakeAttributes implements driver.Bucket. Only Attributes is implemented,
// returning a zero Attributes struct and attributesErr.
type fakeAttributes struct {
	driver.Bucket
	attributesErr error
}

func (b *fakeAttributes) Attributes(ctx context.Context, key string) (*driver.Attributes, error) {
	if b.attributesErr != nil {
		return nil, b.attributesErr
	}
	return &driver.Attributes{}, nil
}

func (b *fakeAttributes) ErrorCode(err error) gcerrors.ErrorCode {
	if err == errNotFound {
		return gcerrors.NotFound
	}
	return gcerrors.Unknown
}

func (b *fakeAttributes) Close() error { return nil }

// Verify that ListIterator works even if driver.ListPaged returns empty pages.
func TestListIterator(t *testing.T) {
	ctx := context.Background()
	want := []string{"a", "b", "c"}
	db := &fakeLister{
		pages:         [][]string{{"a"}, {}, {}, {"b", "c"}, {}, {}},
		wantPageSizes: []int{0, 0, 0, 0, 0, 0},
	}
	b := NewBucket(db)
	defer closeWithErrorCheck(t, b)
	iter := b.List(nil)
	var got []string
	for {
		obj, err := iter.Next(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, obj.Key)
	}
	if !cmp.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// Verify that ListPage works even if driver.ListPaged returns empty pages.
func TestListPage(t *testing.T) {
	ctx := context.Background()
	want := [][]string{{"a", "b"}, {"c", "d"}, {"e"}}
	db := &fakeLister{
		pages:         [][]string{{}, {"a", "b"}, {}, {}, {"c"}, {}, {"d"}, {}, {}, {"e"}},
		wantPageSizes: []int{2, 2, 2, 2, 2, 1, 1, 2, 2, 2},
	}
	b := NewBucket(db)
	defer closeWithErrorCheck(t, b)

	nextToken := FirstPageToken
	got := [][]string{}
	for {
		page, token, err := b.ListPage(ctx, nextToken, 2, nil)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		gotPage := make([]string, len(page))
		for i, o := range page {
			gotPage[i] = o.Key
		}
		got = append(got, gotPage)
		nextToken = token
	}
	if !cmp.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// fakeLister implements driver.Bucket. Only ListPaged is implemented,
// returning static data from pages.
type fakeLister struct {
	driver.Bucket
	pages         [][]string
	wantPageSizes []int
}

func (b *fakeLister) ListPaged(ctx context.Context, opts *driver.ListOptions) (*driver.ListPage, error) {
	if len(b.pages) != len(b.wantPageSizes) {
		return nil, fmt.Errorf("invalid fakeLister setup")
	}
	if len(b.pages) == 0 {
		return &driver.ListPage{}, nil
	}
	page := b.pages[0]
	wantPageSize := b.wantPageSizes[0]
	b.pages = b.pages[1:]
	b.wantPageSizes = b.wantPageSizes[1:]
	if opts.PageSize != wantPageSize {
		return nil, fmt.Errorf("got page size %d, want %d", opts.PageSize, wantPageSize)
	}
	var objs []*driver.ListObject
	for _, key := range page {
		objs = append(objs, &driver.ListObject{Key: key})
	}
	return &driver.ListPage{Objects: objs, NextPageToken: []byte{1}}, nil
}

func (*fakeLister) Close() error                           { return nil }
func (*fakeLister) ErrorCode(err error) gcerrors.ErrorCode { return gcerrors.Unknown }

type stubReader struct {
	driver.Reader
	downloaded bool
}

func (r *stubReader) Download(w io.Writer) error {
	r.downloaded = true
	return nil
}

func (*stubReader) Close() error { return nil }

type stubWriter struct {
	driver.Writer
	uploaded bool
}

func (w *stubWriter) Upload(r io.Reader) error {
	w.uploaded = true
	return nil
}

func (w *stubWriter) Write(p []byte) (n int, err error) {
	return len(p), nil
}

func (*stubWriter) Close() error { return nil }

// loaderBucket implements driver.Bucket's NewTypedWriter and NewRangedReader methods,
// returning stubReader and stubWriter. It is used to verify that the special driver.Uploader
// and driver.Downloader overrides work when called.
type loaderBucket struct {
	driver.Bucket
	w stubWriter
	r stubReader
}

func (b *loaderBucket) NewTypedWriter(ctx context.Context, key, contentType string, opts *driver.WriterOptions) (driver.Writer, error) {
	return &b.w, nil
}

func (b *loaderBucket) NewRangeReader(ctx context.Context, key string, offset, length int64, opts *driver.ReaderOptions) (driver.Reader, error) {
	return &b.r, nil
}

func (*loaderBucket) Close() error { return nil }

func TestUploader(t *testing.T) {
	ctx := context.Background()
	lb := &loaderBucket{}
	b := NewBucket(lb)
	defer closeWithErrorCheck(t, b)
	err := b.Upload(ctx, "key", nil, &WriterOptions{ContentType: "text/html"})
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if !lb.w.uploaded {
		t.Error("Uploader wasn't called")
	}
}

// abortBucket hands out Writers that fail with writeErr, and records whether
// the write had been canceled by the time the Writer was closed.
type abortBucket struct {
	driver.Bucket
	writeErr         error
	closed, canceled bool
}

type abortWriter struct {
	b   *abortBucket
	ctx context.Context
}

func (w *abortWriter) Write(p []byte) (int, error) { return len(p), w.b.writeErr }

func (w *abortWriter) Close() error {
	w.b.closed = true
	w.b.canceled = w.ctx.Err() != nil
	return w.ctx.Err()
}

func (b *abortBucket) NewTypedWriter(ctx context.Context, key, contentType string, opts *driver.WriterOptions) (driver.Writer, error) {
	return &abortWriter{b: b, ctx: ctx}, nil
}

func (*abortBucket) Close() error                           { return nil }
func (*abortBucket) ErrorCode(err error) gcerrors.ErrorCode { return gcerrors.Unknown }

// TestFailedWriteIsAborted tests that Upload and WriteAll cancel the write
// before closing the driver's Writer if they weren't able to write everything.
// Otherwise, Close would replace the blob with a truncated one.
func TestFailedWriteIsAborted(t *testing.T) {
	content := bytes.Repeat([]byte{'A'}, 2*sniffLen)
	upload := func(b *Bucket, r io.Reader) error {
		return b.Upload(context.Background(), "key", r, &WriterOptions{ContentType: "text/plain"})
	}
	writeAll := func(b *Bucket) error { return b.WriteAll(context.Background(), "key", content, nil) }
	tests := []struct {
		description string
		bucket      *abortBucket
		write       func(*Bucket) error
		wantErr     error
	}{
		{
			description: "Upload",
			bucket:      &abortBucket{},
			write:       func(b *Bucket) error { return upload(b, bytes.NewReader(content)) },
		},
		{
			description: "Upload with a failing reader",
			bucket:      &abortBucket{},
			write: func(b *Bucket) error {
				return upload(b, io.MultiReader(bytes.NewReader(content), iotest.ErrReader(errFake)))
			},
			wantErr: errFake,
		},
		{
			description: "Upload with a failing Write",
			bucket:      &abortBucket{writeErr: errFake},
			write:       func(b *Bucket) error { return upload(b, bytes.NewReader(content)) },
			wantErr:     errFake,
		},
		{
			description: "WriteAll",
			bucket:      &abortBucket{},
			write:       writeAll,
		},
		{
			description: "WriteAll with a failing Write",
			bucket:      &abortBucket{writeErr: errFake},
			write:       writeAll,
			wantErr:     errFake,
		},
	}
	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			b := NewBucket(tc.bucket)
			defer closeWithErrorCheck(t, b)
			if err := tc.write(b); !errors.Is(err, tc.wantErr) {
				t.Errorf("got error %v, want %v", err, tc.wantErr)
			}
			if !tc.bucket.closed {
				t.Error("the driver's Writer wasn't closed")
			}
			if want := tc.wantErr != nil; tc.bucket.canceled != want {
				t.Errorf("write canceled before Close: got %t, want %t", tc.bucket.canceled, want)
			}
		})
	}
}

func TestDownloader(t *testing.T) {
	ctx := context.Background()
	lb := &loaderBucket{}
	b := NewBucket(lb)
	defer closeWithErrorCheck(t, b)
	err := b.Download(ctx, "key", nil, nil)
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if !lb.r.downloaded {
		t.Error("Downloader wasn't called")
	}
}

// memWriterAt is a minimal in-memory io.Writer + io.WriterAt, like *os.File,
// used to exercise the Download path that routes to driver.DownloaderAt.
type memWriterAt struct{ data []byte }

func (m *memWriterAt) Write(p []byte) (int, error) {
	m.data = append(m.data, p...)
	return len(p), nil
}

func (m *memWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if end := int(off) + len(p); end > len(m.data) {
		m.data = append(m.data, make([]byte, end-len(m.data))...)
	}
	copy(m.data[off:], p)
	return len(p), nil
}

// downloaderAtBucket implements NewRangeReader (returning a stubReader) and the
// optional driver.DownloaderAt, each recording whether it was called.
type downloaderAtBucket struct {
	driver.Bucket
	r            stubReader
	w            stubWriter
	downloadedAt bool
	gotKey       string
	gotReadOpts  *driver.ReaderOptions
	gotWriteOpts *driver.WriterOptions
}

func (b *downloaderAtBucket) NewRangeReader(ctx context.Context, key string, offset, length int64, opts *driver.ReaderOptions) (driver.Reader, error) {
	return &b.r, nil
}

func (b *downloaderAtBucket) DownloadAt(ctx context.Context, key string, w io.WriterAt, opts *driver.ReaderOptions) error {
	b.downloadedAt = true
	b.gotKey = key
	b.gotReadOpts = opts
	return nil
}

func (b *downloaderAtBucket) NewTypedWriter(ctx context.Context, key, contentType string, opts *driver.WriterOptions) (driver.Writer, error) {
	b.gotWriteOpts = opts
	return &b.w, nil
}

func (*downloaderAtBucket) Close() error { return nil }

func TestDownloaderAt(t *testing.T) {
	ctx := context.Background()
	parallel := &ReaderOptions{AllowParallelDownload: true}

	// AllowParallelDownload + io.WriterAt destination + driver implements
	// DownloaderAt: DownloadAt is used.
	b1 := &downloaderAtBucket{}
	bucket1 := NewBucket(b1)
	defer closeWithErrorCheck(t, bucket1)
	if err := bucket1.Download(ctx, "key", &memWriterAt{}, parallel); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if !b1.downloadedAt {
		t.Error("DownloadAt wasn't called with AllowParallelDownload and an io.WriterAt destination")
	}
	if b1.r.downloaded {
		t.Error("reader Download was called; expected DownloadAt")
	}

	// Without AllowParallelDownload: falls back to the reader even though the
	// destination is an io.WriterAt and the driver implements DownloaderAt.
	b2 := &downloaderAtBucket{}
	bucket2 := NewBucket(b2)
	defer closeWithErrorCheck(t, bucket2)
	if err := bucket2.Download(ctx, "key", &memWriterAt{}, nil); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if b2.downloadedAt {
		t.Error("DownloadAt was called without AllowParallelDownload")
	}
	if !b2.r.downloaded {
		t.Error("reader Download wasn't called without AllowParallelDownload")
	}

	// AllowParallelDownload but a non-io.WriterAt destination: falls back to the
	// reader.
	b3 := &downloaderAtBucket{}
	bucket3 := NewBucket(b3)
	defer closeWithErrorCheck(t, bucket3)
	if err := bucket3.Download(ctx, "key", &bytes.Buffer{}, parallel); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if b3.downloadedAt {
		t.Error("DownloadAt was called for a non-io.WriterAt destination")
	}
	if !b3.r.downloaded {
		t.Error("reader Download wasn't called for a non-io.WriterAt destination")
	}

	// AllowParallelDownload + io.WriterAt but the driver does not implement
	// DownloaderAt: falls back to the reader.
	b4 := &loaderBucket{}
	bucket4 := NewBucket(b4)
	defer closeWithErrorCheck(t, bucket4)
	if err := bucket4.Download(ctx, "key", &memWriterAt{}, parallel); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if !b4.r.downloaded {
		t.Error("reader Download wasn't called when the driver lacks DownloaderAt")
	}
}

func TestDownloaderAtThroughPrefixedAndSingleKeyBuckets(t *testing.T) {
	ctx := context.Background()
	parallel := &ReaderOptions{AllowParallelDownload: true}

	b1 := &downloaderAtBucket{}
	bucket1 := PrefixedBucket(NewBucket(b1), "dir/")
	defer closeWithErrorCheck(t, bucket1)
	if err := bucket1.Download(ctx, "key", &memWriterAt{}, parallel); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if !b1.downloadedAt || b1.gotKey != "dir/key" {
		t.Errorf("PrefixedBucket: DownloadAt called %v with key %q, want true with %q", b1.downloadedAt, b1.gotKey, "dir/key")
	}

	b2 := &downloaderAtBucket{}
	bucket2 := SingleKeyBucket(NewBucket(b2), "only")
	defer closeWithErrorCheck(t, bucket2)
	if err := bucket2.Download(ctx, "ignored", &memWriterAt{}, parallel); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if !b2.downloadedAt || b2.gotKey != "only" {
		t.Errorf("SingleKeyBucket: DownloadAt called %v with key %q, want true with %q", b2.downloadedAt, b2.gotKey, "only")
	}

	b4 := &downloaderAtBucket{}
	bucket4 := PrefixedBucket(PrefixedBucket(NewBucket(b4), "a/"), "b/")
	defer closeWithErrorCheck(t, bucket4)
	if err := bucket4.Download(ctx, "key", &memWriterAt{}, parallel); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if !b4.downloadedAt || b4.gotKey != "a/b/key" {
		t.Errorf("nested PrefixedBucket: DownloadAt called %v with key %q, want true with %q", b4.downloadedAt, b4.gotKey, "a/b/key")
	}

	// A wrapper must not claim DownloaderAt when its base doesn't have it.
	b3 := &loaderBucket{}
	bucket3 := PrefixedBucket(NewBucket(b3), "dir/")
	defer closeWithErrorCheck(t, bucket3)
	if err := bucket3.Download(ctx, "key", &memWriterAt{}, parallel); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if !b3.r.downloaded {
		t.Error("reader Download wasn't called when the base lacks DownloaderAt")
	}
}

func TestDownloaderAtOptions(t *testing.T) {
	ctx := context.Background()
	b := &downloaderAtBucket{}
	bucket := NewBucket(b)
	defer closeWithErrorCheck(t, bucket)

	if err := bucket.Download(ctx, "key", &memWriterAt{}, &ReaderOptions{
		AllowParallelDownload: true,
		BufferSize:            16 << 20,
		MaxConcurrency:        8,
	}); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if b.gotReadOpts == nil {
		t.Fatal("DownloadAt wasn't called")
	}
	if got, want := b.gotReadOpts.BufferSize, 16<<20; got != want {
		t.Errorf("BufferSize = %d, want %d", got, want)
	}
	if got, want := b.gotReadOpts.MaxConcurrency, 8; got != want {
		t.Errorf("MaxConcurrency = %d, want %d", got, want)
	}
}

func TestSetDefaultReaderOptions(t *testing.T) {
	ctx := context.Background()

	// BeforeRead is not allowlisted.
	if err := NewBucket(&downloaderAtBucket{}).SetDefaultReaderOptions(ReaderOptions{
		BeforeRead: func(func(any) bool) error { return nil },
	}); err == nil {
		t.Error("SetDefaultReaderOptions with BeforeRead should return an error")
	}

	// A default of AllowParallelDownload=true makes a nil-opts Download use the
	// parallel path, and the part size/concurrency defaults flow to the driver.
	b := &downloaderAtBucket{}
	bucket := NewBucket(b)
	defer closeWithErrorCheck(t, bucket)
	if err := bucket.SetDefaultReaderOptions(ReaderOptions{
		AllowParallelDownload: true,
		BufferSize:            16 << 20,
		MaxConcurrency:        8,
	}); err != nil {
		t.Fatalf("SetDefaultReaderOptions failed: %v", err)
	}
	if err := bucket.Download(ctx, "key", &memWriterAt{}, nil); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if !b.downloadedAt {
		t.Error("DownloadAt wasn't called with a nil opts and a default of AllowParallelDownload=true")
	}
	if b.gotReadOpts == nil {
		t.Fatal("DownloadAt wasn't called")
	}
	if got, want := b.gotReadOpts.BufferSize, 16<<20; got != want {
		t.Errorf("BufferSize = %d, want %d", got, want)
	}
	if got, want := b.gotReadOpts.MaxConcurrency, 8; got != want {
		t.Errorf("MaxConcurrency = %d, want %d", got, want)
	}

	// Without a default, a nil-opts Download falls back to the reader.
	b2 := &downloaderAtBucket{}
	bucket2 := NewBucket(b2)
	defer closeWithErrorCheck(t, bucket2)
	if err := bucket2.Download(ctx, "key", &memWriterAt{}, nil); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if b2.downloadedAt {
		t.Error("DownloadAt was called without a default or per-call opt-in")
	}
	if !b2.r.downloaded {
		t.Error("reader Download wasn't called")
	}

	// An explicit non-nil opts is used as-is; the default is not applied.
	b3 := &downloaderAtBucket{}
	bucket3 := NewBucket(b3)
	defer closeWithErrorCheck(t, bucket3)
	if err := bucket3.SetDefaultReaderOptions(ReaderOptions{AllowParallelDownload: true}); err != nil {
		t.Fatalf("SetDefaultReaderOptions failed: %v", err)
	}
	if err := bucket3.Download(ctx, "key", &memWriterAt{}, &ReaderOptions{}); err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if b3.downloadedAt {
		t.Error("DownloadAt was called; an explicit opts should not inherit the default")
	}
}

func TestSetDefaultWriterOptions(t *testing.T) {
	ctx := context.Background()

	// ContentMD5 is not allowlisted.
	if err := NewBucket(&downloaderAtBucket{}).SetDefaultWriterOptions(WriterOptions{
		ContentMD5: []byte("foo"),
	}); err == nil {
		t.Error("SetDefaultWriterOptions with ContentMD5 should return an error")
	}

	// BeforeWrite is not allowlisted.
	if err := NewBucket(&downloaderAtBucket{}).SetDefaultWriterOptions(WriterOptions{
		BeforeWrite: func(func(any) bool) error { return nil },
	}); err == nil {
		t.Error("SetDefaultWriterOptions with BeforeWrite should return an error")
	}

	// WriterOptions defaults flow to the driver.
	b := &downloaderAtBucket{}
	bucket := NewBucket(b)
	defer closeWithErrorCheck(t, bucket)
	if err := bucket.SetDefaultWriterOptions(WriterOptions{
		BufferSize:     16 << 20,
		MaxConcurrency: 8,
	}); err != nil {
		t.Fatalf("SetDefaultWriterOptions failed: %v", err)
	}
	if err := bucket.WriteAll(ctx, "key", []byte("contents"), nil); err != nil {
		t.Fatalf("WriteAll failed: %v", err)
	}
	if b.gotWriteOpts == nil {
		t.Fatal("NewTypedWriter wasn't called")
	}
	if got, want := b.gotWriteOpts.BufferSize, 16<<20; got != want {
		t.Errorf("BufferSize = %d, want %d", got, want)
	}
	if got, want := b.gotWriteOpts.MaxConcurrency, 8; got != want {
		t.Errorf("MaxConcurrency = %d, want %d", got, want)
	}

	// An explicit non-nil opts is used as-is; the default is not applied.
	b.gotWriteOpts = nil
	if err := bucket.WriteAll(ctx, "key", []byte("contents"), &WriterOptions{}); err != nil {
		t.Fatalf("WriteAll failed: %v", err)
	}
	if b.gotWriteOpts == nil {
		t.Error("NewTypedWriter wasn't called")
	}
	if got, want := b.gotWriteOpts.BufferSize, 0; got != want {
		t.Errorf("BufferSize = %d, want %d", got, want)
	}
	if got, want := b.gotWriteOpts.MaxConcurrency, 0; got != want {
		t.Errorf("MaxConcurrency = %d, want %d", got, want)
	}
}

func TestWrappedBucketsKeepSettings(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name string
		wrap func(*Bucket) (*Bucket, error)
	}{
		{"PrefixedBucket", func(b *Bucket) (*Bucket, error) { return PrefixedBucket(b, "dir/"), nil }},
		{"SingleKeyBucket", func(b *Bucket) (*Bucket, error) { return SingleKeyBucket(b, "only"), nil }},
		{"Sub", func(b *Bucket) (*Bucket, error) {
			sub, err := b.Sub("dir")
			if err != nil {
				return nil, err
			}
			return sub.(*Bucket), nil
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			b := &downloaderAtBucket{}
			bucket := NewBucket(b)
			if err := bucket.SetDefaultReaderOptions(ReaderOptions{
				AllowParallelDownload: true,
				BufferSize:            16 << 20,
				MaxConcurrency:        8,
			}); err != nil {
				t.Fatalf("SetDefaultReaderOptions failed: %v", err)
			}
			if err := bucket.SetDefaultWriterOptions(WriterOptions{
				BufferSize:     32 << 20,
				MaxConcurrency: 4,
			}); err != nil {
				t.Fatalf("SetDefaultWriterOptions failed: %v", err)
			}
			calledBack := false
			bucket.SetIOFSCallback(func() (context.Context, *ReaderOptions) {
				calledBack = true
				return ctx, nil
			})

			wrapped, err := test.wrap(bucket)
			if err != nil {
				t.Fatalf("failed to wrap the bucket: %v", err)
			}
			defer closeWithErrorCheck(t, wrapped)

			if err := wrapped.Download(ctx, "key", &memWriterAt{}, nil); err != nil {
				t.Fatalf("Download failed: %v", err)
			}
			wantRead := &driver.ReaderOptions{BufferSize: 16 << 20, MaxConcurrency: 8}
			if diff := cmp.Diff(b.gotReadOpts, wantRead); diff != "" {
				t.Errorf("DownloadAt got wrong options (-got +want):\n%s", diff)
			}
			if err := wrapped.WriteAll(ctx, "key", []byte("contents"), nil); err != nil {
				t.Fatalf("WriteAll failed: %v", err)
			}
			if got, want := b.gotWriteOpts.BufferSize, 32<<20; got != want {
				t.Errorf("NewTypedWriter got BufferSize = %d, want %d", got, want)
			}
			if got, want := b.gotWriteOpts.MaxConcurrency, 4; got != want {
				t.Errorf("NewTypedWriter got MaxConcurrency = %d, want %d", got, want)
			}
			if wrapped.ioFSCallback(); !calledBack {
				t.Error("the io/fs callback was lost")
			}
		})
	}
}

func TestSeekAfterReadFailure(t *testing.T) {
	const filename = "f.txt"

	ctx := context.Background()

	bucket := NewBucket(&oneTimeReadBucket{first: true})
	defer closeWithErrorCheck(t, bucket)

	reader, err := bucket.NewRangeReader(ctx, filename, 0, 100, nil)
	if err != nil {
		t.Fatalf("failed NewRangeReader: %v", err)
	}
	defer closeWithErrorCheck(t, reader)

	b := make([]byte, 10)

	_, err = reader.Read(b)
	if err != nil {
		t.Fatalf("failed Read#1: %v", err)
	}

	_, err = reader.Seek(0, io.SeekStart)
	if err != nil {
		t.Fatalf("failed Seek#1: %v", err)
	}

	// This Read will force a recreation of the reader via NewRangeReader,
	// which will fail.
	_, err = reader.Read(b)
	if err == nil {
		t.Fatalf("unexpectedly succeeded Read#2: %v", err)
	}

	_, err = reader.Seek(0, io.SeekStart)
	if err != nil {
		t.Fatalf("failed Seek#2: %v", err)
	}
}

// oneTimeReadBucket implements driver.Bucket for TestSeekAfterReadFailure.
// It returns a fake reader that succeeds once, then fails.
type oneTimeReadBucket struct {
	driver.Bucket
	first bool
}

type workingReader struct {
	driver.Reader
}

func (r *workingReader) Read(p []byte) (int, error) {
	return len(p), nil
}

func (r *workingReader) Attributes() *driver.ReaderAttributes { return &driver.ReaderAttributes{} }
func (r *workingReader) Close() error                         { return nil }

func (b *oneTimeReadBucket) NewRangeReader(ctx context.Context, key string, offset, length int64, opts *driver.ReaderOptions) (driver.Reader, error) {
	if b.first {
		b.first = false
		return &workingReader{}, nil
	}
	return nil, errFake
}

func (b *oneTimeReadBucket) ErrorCode(err error) gcerrors.ErrorCode { return gcerrors.Unknown }
func (b *oneTimeReadBucket) Close() error                           { return nil }

// erroringBucket implements driver.Bucket. All interface methods that return
// errors are implemented, and return errFake, except Close which depends on
// closeErr.
// In addition, when passed the key "work", NewRangeReader and NewTypedWriter
// will return a Reader/Writer respectively, that always return errFake
// from Read/Write and Close.
type erroringBucket struct {
	driver.Bucket
	closeErr error
}

type erroringReader struct {
	driver.Reader
}

func (r *erroringReader) Read(p []byte) (int, error) {
	return 0, errFake
}

func (r *erroringReader) Close() error {
	return errFake
}

type erroringWriter struct {
	driver.Writer
}

func (r *erroringWriter) Write(p []byte) (int, error) {
	return 0, errFake
}

func (r *erroringWriter) Close() error {
	return errFake
}

func (b *erroringBucket) Attributes(ctx context.Context, key string) (*driver.Attributes, error) {
	return nil, errFake
}

func (b *erroringBucket) ListPaged(ctx context.Context, opts *driver.ListOptions) (*driver.ListPage, error) {
	return nil, errFake
}

func (b *erroringBucket) NewRangeReader(ctx context.Context, key string, offset, length int64, opts *driver.ReaderOptions) (driver.Reader, error) {
	if key == "work" {
		return &erroringReader{}, nil
	}
	return nil, errFake
}

func (b *erroringBucket) NewTypedWriter(ctx context.Context, key, contentType string, opts *driver.WriterOptions) (driver.Writer, error) {
	if key == "work" {
		return &erroringWriter{}, nil
	}
	return nil, errFake
}

func (b *erroringBucket) Copy(ctx context.Context, dstKey, srcKey string, opts *driver.CopyOptions) error {
	return errFake
}

func (b *erroringBucket) Delete(ctx context.Context, key string, opts *driver.DeleteOptions) error {
	return errFake
}

func (b *erroringBucket) SignedURL(ctx context.Context, key string, opts *driver.SignedURLOptions) (string, error) {
	return "", errFake
}

func (b *erroringBucket) Close() error {
	return b.closeErr
}

func (b *erroringBucket) ErrorCode(err error) gcerrors.ErrorCode {
	return gcerrors.Unknown
}

// TestErrorsAreWrapped tests that all errors returned from the driver are
// wrapped exactly once by the portable type.
func TestErrorsAreWrapped(t *testing.T) {
	ctx := context.Background()
	buf := bytes.Repeat([]byte{'A'}, sniffLen)
	b := NewBucket(&erroringBucket{closeErr: errFake})

	// verifyWrap ensures that err is wrapped exactly once.
	verifyWrap := func(description string, err error) {
		if err == nil {
			t.Errorf("%s: got nil error, wanted non-nil", description)
			return
		}
		if _, ok := err.(*gcerr.Error); !ok {
			t.Errorf("%s: not wrapped: %v", description, err)
		}
		if !errors.Is(err, errFake) {
			t.Errorf("error.Is failed for errFake on %v", err)
		}
		if s := err.Error(); !strings.HasPrefix(s, "blob ") {
			t.Logf("short form of error: %v", err)
			t.Logf("with details: %+v", err)
			t.Errorf("%s: Error() for wrapped error doesn't start with blob: prefix: %s", description, s)
		}
	}

	_, err := b.Attributes(ctx, "")
	verifyWrap("Attributes", err)

	iter := b.List(nil)
	_, err = iter.Next(ctx)
	verifyWrap("ListIterator.Next", err)

	_, err = b.NewRangeReader(ctx, "", 0, 1, nil)
	verifyWrap("NewRangeReader", err)
	_, err = b.ReadAll(ctx, "")
	verifyWrap("ReadAll", err)

	// Providing ContentType means driver.NewTypedWriter is called right away.
	_, err = b.NewWriter(ctx, "", &WriterOptions{ContentType: "foo"})
	verifyWrap("NewWriter", err)
	err = b.WriteAll(ctx, "", buf, &WriterOptions{ContentType: "foo"})
	verifyWrap("WriteAll", err)

	// Not providing ContentType means driver.NewTypedWriter is only called
	// after writing sniffLen bytes.
	w, _ := b.NewWriter(ctx, "", nil)
	_, err = w.Write(buf)
	verifyWrap("NewWriter (no ContentType)", err)
	_ = w.Close()
	err = b.WriteAll(ctx, "", buf, nil)
	verifyWrap("WriteAll (no ContentType)", err)

	r, _ := b.NewRangeReader(ctx, "work", 0, 1, nil)
	_, err = r.Read(buf)
	verifyWrap("Reader.Read", err)

	err = r.Close()
	verifyWrap("Reader.Close", err)

	w, _ = b.NewWriter(ctx, "work", &WriterOptions{ContentType: "foo"})
	_, err = w.Write(buf)
	verifyWrap("Writer.Write", err)

	err = w.Close()
	verifyWrap("Writer.Close", err)

	err = b.Copy(ctx, "", "", nil)
	verifyWrap("Copy", err)

	err = b.Delete(ctx, "")
	verifyWrap("Delete", err)
	err = b.DeleteWithOptions(ctx, "", nil)
	verifyWrap("DeleteWithOptions", err)

	_, err = b.SignedURL(ctx, "", nil)
	verifyWrap("SignedURL", err)

	err = b.Close()
	verifyWrap("Close", err)
}

// TestBucketIsClosed verifies that all Bucket functions return an error
// if the Bucket is closed.
func TestBucketIsClosed(t *testing.T) {
	ctx := context.Background()
	buf := bytes.Repeat([]byte{'A'}, sniffLen)

	bucket := NewBucket(&erroringBucket{})
	closeWithErrorCheck(t, bucket)

	if _, err := bucket.Attributes(ctx, ""); err != errClosed {
		t.Error(err)
	}
	iter := bucket.List(nil)
	if _, err := iter.Next(ctx); err != errClosed {
		t.Error(err)
	}

	if _, err := bucket.NewRangeReader(ctx, "", 0, 1, nil); err != errClosed {
		t.Error(err)
	}
	if _, err := bucket.ReadAll(ctx, ""); err != errClosed {
		t.Error(err)
	}
	if _, err := bucket.NewWriter(ctx, "", nil); err != errClosed {
		t.Error(err)
	}
	if err := bucket.WriteAll(ctx, "", buf, nil); err != errClosed {
		t.Error(err)
	}
	if _, err := bucket.NewRangeReader(ctx, "work", 0, 1, nil); err != errClosed {
		t.Error(err)
	}
	if err := bucket.Copy(ctx, "", "", nil); err != errClosed {
		t.Error(err)
	}
	if err := bucket.Delete(ctx, ""); err != errClosed {
		t.Error(err)
	}
	if err := bucket.DeleteWithOptions(ctx, "", nil); err != errClosed {
		t.Error(err)
	}
	if _, err := bucket.SignedURL(ctx, "", nil); err != errClosed {
		t.Error(err)
	}
	if err := bucket.Close(); err != errClosed {
		t.Error(err)
	}
}

func TestURLMux(t *testing.T) {
	ctx := context.Background()

	mux := new(URLMux)
	fake := &fakeOpener{}
	mux.RegisterBucket("foo", fake)
	mux.RegisterBucket("err", fake)

	if diff := cmp.Diff(mux.BucketSchemes(), []string{"err", "foo"}); diff != "" {
		t.Errorf("Schemes: %s", diff)
	}
	if !mux.ValidBucketScheme("foo") || !mux.ValidBucketScheme("err") {
		t.Errorf("ValidBucketScheme didn't return true for valid scheme")
	}
	if mux.ValidBucketScheme("foo2") || mux.ValidBucketScheme("http") {
		t.Errorf("ValidBucketScheme didn't return false for invalid scheme")
	}

	for _, tc := range []struct {
		name    string
		url     string
		wantErr bool
	}{
		{
			name:    "empty URL",
			wantErr: true,
		},
		{
			name:    "invalid URL",
			url:     ":foo",
			wantErr: true,
		},
		{
			name:    "invalid URL no scheme",
			url:     "foo",
			wantErr: true,
		},
		{
			name:    "unregistered scheme",
			url:     "bar://mybucket",
			wantErr: true,
		},
		{
			name:    "func returns error",
			url:     "err://mybucket",
			wantErr: true,
		},
		{
			name: "no query options",
			url:  "foo://mybucket",
		},
		{
			name: "empty query options",
			url:  "foo://mybucket?",
		},
		{
			name: "query options",
			url:  "foo://mybucket?aAa=bBb&cCc=dDd",
		},
		{
			name: "multiple query options",
			url:  "foo://mybucket?x=a&x=b&x=c",
		},
		{
			name: "fancy bucket name",
			url:  "foo:///foo/bar/baz",
		},
		{
			name: "using api scheme prefix",
			url:  "blob+foo:///foo/bar/baz",
		},
		{
			name: "using api+type scheme prefix",
			url:  "blob+bucket+foo:///foo/bar/baz",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, gotErr := mux.OpenBucket(ctx, tc.url)
			if (gotErr != nil) != tc.wantErr {
				t.Fatalf("got err %v, want error %v", gotErr, tc.wantErr)
			}
			if gotErr != nil {
				return
			}
			if got := fake.u.String(); got != tc.url {
				t.Errorf("got %q want %q", got, tc.url)
			}
			// Repeat with OpenBucketURL.
			parsed, err := url.Parse(tc.url)
			if err != nil {
				t.Fatal(err)
			}
			_, gotErr = mux.OpenBucketURL(ctx, parsed)
			if gotErr != nil {
				t.Fatalf("got err %v want nil", gotErr)
			}
			if got := fake.u.String(); got != tc.url {
				t.Errorf("got %q want %q", got, tc.url)
			}
		})
	}
}

type fakeOpener struct {
	u    *url.URL          // last url passed to OpenBucketURL
	opts *URLOpenerOptions // options seen by the last OpenBucketURL
}

func (o *fakeOpener) OpenBucketURL(ctx context.Context, u *url.URL) (*Bucket, error) {
	if u.Scheme == "err" {
		return nil, errors.New("fail")
	}
	o.u = u
	o.opts = GetURLOpenerOptions(ctx)
	return nil, nil
}

func TestURLMuxSetOptions(t *testing.T) {
	ctx := context.Background()
	var gotScheme string
	opts := &URLOpenerOptions{
		ConfigureHTTPTransport: func(scheme string, t *http.Transport) { gotScheme = scheme },
	}
	// isOpts reports whether got is a copy of opts.
	isOpts := func(got *URLOpenerOptions) bool {
		if got == nil || got.ConfigureHTTPTransport == nil {
			return false
		}
		gotScheme = ""
		got.ConfigureHTTPTransport("s", nil)
		return gotScheme == "s"
	}

	for _, open := range []struct {
		name string
		f    func(*URLMux) error
	}{
		{"OpenBucket", func(mux *URLMux) error {
			_, err := mux.OpenBucket(ctx, "foo://bar")
			return err
		}},
		{"OpenBucketURL", func(mux *URLMux) error {
			_, err := mux.OpenBucketURL(ctx, &url.URL{Scheme: "foo", Host: "bar"})
			return err
		}},
	} {
		t.Run(open.name, func(t *testing.T) {
			mux := new(URLMux)
			fake := &fakeOpener{}
			mux.RegisterBucket("foo", fake)

			// Without SetOptions, the opener gets the zero value.
			if err := open.f(mux); err != nil {
				t.Fatal(err)
			}
			if fake.opts == nil || fake.opts.ConfigureHTTPTransport != nil {
				t.Errorf("without SetOptions: got %+v, want the zero value", fake.opts)
			}

			mux.SetOptions(opts)
			if err := open.f(mux); err != nil {
				t.Fatal(err)
			}
			if !isOpts(fake.opts) {
				t.Error("opener did not get the options")
			}

			// Options can be changed after a bucket was opened.
			mux.SetOptions(nil)
			if err := open.f(mux); err != nil {
				t.Fatal(err)
			}
			if fake.opts == nil || fake.opts.ConfigureHTTPTransport != nil {
				t.Errorf("after SetOptions(nil): got %+v, want the zero value", fake.opts)
			}
		})
	}

	t.Run("copied", func(t *testing.T) {
		mux := new(URLMux)
		fake := &fakeOpener{}
		mux.RegisterBucket("foo", fake)
		o := *opts
		mux.SetOptions(&o)
		o.ConfigureHTTPTransport = nil // must not affect mux
		if _, err := mux.OpenBucket(ctx, "foo://bar"); err != nil {
			t.Fatal(err)
		}
		if !isOpts(fake.opts) {
			t.Error("changing the options after SetOptions changed what the opener got")
		}
	})

	t.Run("other mux", func(t *testing.T) {
		mux := new(URLMux)
		mux.SetOptions(opts)
		other := new(URLMux)
		fake := &fakeOpener{}
		other.RegisterBucket("foo", fake)
		if _, err := other.OpenBucket(ctx, "foo://bar"); err != nil {
			t.Fatal(err)
		}
		if fake.opts.ConfigureHTTPTransport != nil {
			t.Error("opener got the options of another mux")
		}
	})
}

func TestGetURLOpenerOptionsWithoutMux(t *testing.T) {
	got := GetURLOpenerOptions(context.Background())
	if got == nil || got.ConfigureHTTPTransport != nil {
		t.Errorf("got %+v, want the zero value", got)
	}
}
