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

package fileblob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/blob/drivertest"
	"gocloud.dev/gcerrors"
)

func closeWithErrorCheck(t testing.TB, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("failed to close: %v", err)
	}
}

type harness struct {
	dir         string
	prefix      string
	metadataHow metadataOption
	noTempDir   bool
	server      *httptest.Server
	urlSigner   URLSigner
	closer      func()
}

func newHarness(ctx context.Context, t *testing.T, prefix string, metadataHow metadataOption, noTempDir bool) (drivertest.Harness, error) {
	t.Helper()

	if metadataHow == MetadataDontWrite {
		// Skip tests for if no metadata gets written.
		// For these it is currently undefined whether any gets read (back).
		switch name := t.Name(); {
		case strings.Contains(name, "ContentType"), strings.HasSuffix(name, "TestAttributes"), strings.Contains(name, "TestMetadata/"):
			t.SkipNow()
			return nil, nil
		}
	}

	dir := filepath.Join(os.TempDir(), "go-cloud-fileblob")
	if err := os.MkdirAll(dir, os.ModePerm); err != nil {
		return nil, err
	}
	if prefix != "" {
		if err := os.MkdirAll(filepath.Join(dir, prefix), os.ModePerm); err != nil {
			return nil, err
		}
	}
	h := &harness{dir: dir, prefix: prefix, metadataHow: metadataHow, noTempDir: noTempDir}

	localServer := httptest.NewServer(http.HandlerFunc(h.serveSignedURL))
	h.server = localServer

	u, err := url.Parse(h.server.URL)
	if err != nil {
		return nil, err
	}
	h.urlSigner = NewURLSignerHMAC(u, []byte("I'm a secret key"))

	h.closer = func() { _ = os.RemoveAll(dir); localServer.Close() }

	return h, nil
}

func (h *harness) serveSignedURL(w http.ResponseWriter, r *http.Request) {
	objKey, err := h.urlSigner.KeyFromURL(r.Context(), r.URL)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	allowedMethod := r.URL.Query().Get("method")
	if allowedMethod == "" {
		allowedMethod = http.MethodGet
	}
	if allowedMethod != r.Method {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	contentType := r.URL.Query().Get("contentType")
	if r.Header.Get("Content-Type") != contentType {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	bucket, err := OpenBucket(h.dir, &Options{})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer func() { _ = bucket.Close() }()

	switch r.Method {
	case http.MethodGet:
		reader, err := bucket.NewReader(r.Context(), objKey, nil)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		defer func() { _ = reader.Close() }()
		if _, err := io.Copy(w, reader); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	case http.MethodPut:
		writer, err := bucket.NewWriter(r.Context(), objKey, &blob.WriterOptions{
			ContentType: contentType,
		})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if _, err := io.Copy(writer, r.Body); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if err := writer.Close(); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	case http.MethodDelete:
		if err := bucket.Delete(r.Context(), objKey); err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
	default:
		w.WriteHeader(http.StatusForbidden)
	}
}

func (h *harness) HTTPClient() *http.Client {
	return &http.Client{}
}

func (h *harness) MakeDriver(ctx context.Context) (driver.Bucket, error) {
	opts := &Options{
		URLSigner: h.urlSigner,
		Metadata:  h.metadataHow,
		NoTempDir: h.noTempDir,
	}
	drv, err := openBucket(h.dir, opts)
	if err != nil {
		return nil, err
	}
	if h.prefix == "" {
		return drv, nil
	}
	return driver.NewPrefixedBucket(drv, h.prefix), nil
}

func (h *harness) MakeDriverForNonexistentBucket(ctx context.Context) (driver.Bucket, error) {
	// Does not make sense for this driver, as it verifies
	// that the directory exists in OpenBucket.
	return nil, nil
}

func (*harness) SupportsCopy() bool               { return true }
func (*harness) SupportsNonSlashDelimiters() bool { return true }
func (*harness) SkipDownloadAt() bool             { return false }

func (h *harness) Close() {
	h.closer()
}

func TestConformance(t *testing.T) {
	newHarnessNoPrefix := func(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
		t.Helper()

		return newHarness(ctx, t, "", MetadataInSidecar, false)
	}
	drivertest.RunConformanceTests(t, newHarnessNoPrefix, []drivertest.AsTest{verifyAs{}})
}

func TestConformanceNoTempDir(t *testing.T) {
	newHarnessNoTmpDir := func(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
		t.Helper()

		return newHarness(ctx, t, "", MetadataInSidecar, true)
	}
	drivertest.RunConformanceTests(t, newHarnessNoTmpDir, []drivertest.AsTest{verifyAs{}})
}

func TestConformanceWithPrefix(t *testing.T) {
	const prefix = "some/prefix/dir/"
	newHarnessWithPrefix := func(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
		t.Helper()

		return newHarness(ctx, t, prefix, MetadataInSidecar, false)
	}
	drivertest.RunConformanceTests(t, newHarnessWithPrefix, []drivertest.AsTest{verifyAs{prefix: prefix}})
}

func TestConformanceSkipMetadata(t *testing.T) {
	newHarnessSkipMetadata := func(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
		t.Helper()

		return newHarness(ctx, t, "", MetadataDontWrite, false)
	}
	drivertest.RunConformanceTests(t, newHarnessSkipMetadata, []drivertest.AsTest{verifyAs{}})
}

func BenchmarkFileblob(b *testing.B) {
	dir := filepath.Join(os.TempDir(), "go-cloud-fileblob")
	if err := os.MkdirAll(dir, os.ModePerm); err != nil {
		b.Fatal(err)
	}
	bkt, err := OpenBucket(dir, nil)
	if err != nil {
		b.Fatal(err)
	}
	drivertest.RunBenchmarks(b, bkt)
}

// File-specific unit tests.
func TestNewBucket(t *testing.T) {
	t.Run("BucketDirMissing", func(t *testing.T) {
		dir := t.TempDir()

		_, gotErr := OpenBucket(filepath.Join(dir, "notfound"), nil)
		if gotErr == nil {
			t.Errorf("got nil want error")
		}
	})
	t.Run("BucketDirMissingWithCreateDir", func(t *testing.T) {
		dir := t.TempDir()

		b, gotErr := OpenBucket(filepath.Join(dir, "notfound"), &Options{CreateDir: true})
		if gotErr != nil {
			t.Errorf("got error %v", gotErr)
		}
		defer closeWithErrorCheck(t, b)

		// Make sure the subdir has gotten permissions to be used.
		gotErr = b.WriteAll(context.Background(), "key", []byte("delme"), nil)
		if gotErr != nil {
			t.Errorf("got error writing to bucket from CreateDir %v", gotErr)
		}
	})
	t.Run("BucketIsFile", func(t *testing.T) {
		dir := t.TempDir()

		f, err := os.CreateTemp(dir, "fileblob")
		if err != nil {
			t.Fatal(err)
		}
		_, gotErr := OpenBucket(f.Name(), nil)
		if gotErr == nil {
			t.Errorf("got nil want error")
		}
	})
}

func TestIfNotExistHasNoSideEffects(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	const (
		key          = "key"
		origContents = "hello world"
	)

	b, err := OpenBucket(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)
	if err := b.WriteAll(ctx, key, []byte(origContents), &blob.WriterOptions{
		Metadata: map[string]string{"md": "a"}}); err != nil {
		t.Fatalf("failed to write blob: %v", err)
	}
	if err := b.WriteAll(ctx, key, []byte("goodbye world"), &blob.WriterOptions{
		IfNotExist: true,
		Metadata:   map[string]string{"md": "b"}}); err == nil || !errors.Is(err, gcerrors.ErrFailedPrecondition) {
		t.Fatalf("expected FailedPrecondition error, got %v", err)
	}
	if got, err := b.ReadAll(ctx, key); err != nil {
		t.Errorf("failed to read blob: %v", err)
	} else if string(got) != origContents {
		t.Errorf("expected to read original contents, got %q", string(got))
	}
	if attrs, err := b.Attributes(ctx, key); err != nil {
		t.Errorf("failed to get attributes for blob: %v", err)
	} else if attrs.Metadata["md"] != "a" {
		t.Errorf("expected metadata to be unchanged, got %v", attrs.Metadata)
	}
}

func TestBeforeWriteErrorRemovesTempFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	beforeWriteErr := errors.New("before write failed")

	b, err := OpenBucket(dir, &Options{NoTempDir: true})
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)

	var tempName string
	_, gotErr := b.NewWriter(ctx, "key", &blob.WriterOptions{
		ContentType: "text/plain",
		BeforeWrite: func(as func(any) bool) error {
			var f *os.File
			if !as(&f) {
				t.Fatal("BeforeWrite.As failed")
			}
			tempName = f.Name()
			return beforeWriteErr
		},
	})
	if !errors.Is(gotErr, beforeWriteErr) {
		t.Fatalf("got error %v, want %v", gotErr, beforeWriteErr)
	}
	if tempName == "" {
		t.Fatal("BeforeWrite was not called")
	}
	if _, err := os.Stat(tempName); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp file exists after BeforeWrite error: %v", err)
	}
}

func TestNotFound(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	b, err := OpenBucket(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)
	for _, key := range []string{"file", "dir/file"} {
		if err := b.WriteAll(ctx, key, []byte("hello"), nil); err != nil {
			t.Fatal(err)
		}
	}
	emptyDir := filepath.Join(dir, "empty")
	if err := os.Mkdir(emptyDir, 0o777); err != nil {
		t.Fatal(err)
	}

	for _, key := range []string{
		"file/below", // the parent is a blob
		"dir",        // a directory with a blob in it
		"empty",      // an empty directory
	} {
		t.Run(key, func(t *testing.T) {
			if exists, err := b.Exists(ctx, key); exists || err != nil {
				t.Errorf("Exists: got %t, %v, want false, nil", exists, err)
			}
			if _, err := b.ReadAll(ctx, key); gcerrors.Code(err) != gcerrors.NotFound {
				t.Errorf("ReadAll: got %v, want NotFound", err)
			}
			if err := b.Copy(ctx, "copy", key, nil); gcerrors.Code(err) != gcerrors.NotFound {
				t.Errorf("Copy: got %v, want NotFound", err)
			}
			if err := b.Delete(ctx, key); gcerrors.Code(err) != gcerrors.NotFound {
				t.Errorf("Delete: got %v, want NotFound", err)
			}
		})
	}
	if _, err := os.Stat(emptyDir); err != nil {
		t.Errorf("Delete removed a directory: %v", err)
	}
}

func TestSignedURLReturnsUnimplementedWithNoURLSigner(t *testing.T) {
	dir := t.TempDir()

	b, err := OpenBucket(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)
	_, gotErr := b.SignedURL(context.Background(), "key", nil)
	if gcerrors.Code(gotErr) != gcerrors.Unimplemented {
		t.Errorf("want Unimplemented error, got %v", gotErr)
	}
}

type verifyAs struct {
	prefix string
}

func (verifyAs) Name() string { return "verify As types for fileblob" }

func (verifyAs) BucketCheck(b *blob.Bucket) error {
	var fi os.FileInfo
	if !b.As(&fi) {
		return errors.New("Bucket.As failed")
	}
	return nil
}

func (verifyAs) BeforeRead(as func(any) bool) error {
	var f *os.File
	if !as(&f) {
		return errors.New("BeforeRead.As failed")
	}
	return nil
}

func (verifyAs) BeforeWrite(as func(any) bool) error {
	var f *os.File
	if !as(&f) {
		return errors.New("BeforeWrite.As failed")
	}
	return nil
}

func (verifyAs) BeforeCopy(as func(any) bool) error {
	var f *os.File
	if !as(&f) {
		return errors.New("BeforeCopy.As failed")
	}
	return nil
}
func (verifyAs) BeforeDelete(as func(any) bool) error { return nil }
func (verifyAs) BeforeList(as func(any) bool) error   { return nil }
func (verifyAs) BeforeSign(as func(any) bool) error   { return nil }
func (verifyAs) AttributesCheck(attrs *blob.Attributes) error {
	var fi os.FileInfo
	if !attrs.As(&fi) {
		return errors.New("Attributes.As failed")
	}
	return nil
}

func (verifyAs) ReaderCheck(r *blob.Reader) error {
	var ior io.Reader
	if !r.As(&ior) {
		return errors.New("Reader.As failed")
	}
	return nil
}

func (verifyAs) ListObjectCheck(o *blob.ListObject) error {
	var fi os.FileInfo
	if !o.As(&fi) {
		return errors.New("ListObject.As failed")
	}
	return nil
}

func (v verifyAs) ErrorCheck(b *blob.Bucket, err error) error {
	var perr *os.PathError
	if !b.ErrorAs(err, &perr) {
		return errors.New("want ErrorAs to succeed for PathError")
	}
	if !errors.As(err, &perr) {
		return errors.New("want errors.As to succeed for PathError")
	}
	wantSuffix := filepath.Join("go-cloud-fileblob", v.prefix, "key-does-not-exist")
	if got := perr.Path; !strings.HasSuffix(got, wantSuffix) {
		return fmt.Errorf("got path %q, want suffix %q", got, wantSuffix)
	}
	return nil
}

func TestOpenBucketFromURL(t *testing.T) {
	const subdir = "mysubdir"
	dir := filepath.Join(os.TempDir(), "fileblob")
	if err := os.MkdirAll(dir, os.ModePerm); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, subdir), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "myfile.txt"), []byte("hello world"), 0o666); err != nil {
		t.Fatal(err)
	}
	// To avoid making another temp dir, use the bucket directory to hold the secret key file.
	secretKeyPath := filepath.Join(dir, "secret.key")
	if err := os.WriteFile(secretKeyPath, []byte("secret key"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, subdir, "myfileinsubdir.txt"), []byte("hello world in subdir"), 0o666); err != nil {
		t.Fatal(err)
	}
	// Convert dir to a URL path, adding a leading "/" if needed on Windows.
	dirpath := filepath.ToSlash(dir)
	if os.PathSeparator != '/' && !strings.HasPrefix(dirpath, "/") {
		dirpath = "/" + dirpath
	}

	tests := []struct {
		URL         string
		Key         string
		WantErr     bool
		WantReadErr bool
		Want        string
	}{
		// Bucket doesn't exist -> error at construction time.
		{"file:///bucket-not-found", "", true, false, ""},
		// File doesn't exist -> error at read time.
		{"file://" + dirpath, "filenotfound.txt", false, true, ""},
		// Relative path using host="."; bucket is created but error at read time.
		{"file://./../..", "filenotfound.txt", false, true, ""},
		// OK.
		{"file://" + dirpath, "myfile.txt", false, false, "hello world"},
		// OK, with no_tmp_dir.
		{"file://" + dirpath + "?no_tmp_dir", "myfile.txt", false, false, "hello world"},
		// OK, host is ignored.
		{"file://localhost" + dirpath, "myfile.txt", false, false, "hello world"},
		// OK, with prefix.
		{"file://" + dirpath + "?prefix=" + subdir + "/", "myfileinsubdir.txt", false, false, "hello world in subdir"},
		// Subdir does not exist.
		{"file://" + dirpath + "subdir", "", true, false, ""},
		// Subdir does not exist, but create_dir creates it. Error is at file read time.
		{"file://" + dirpath + "subdir2?create_dir=true", "filenotfound.txt", false, true, ""},
		// Invalid dir_file_mode.
		{"file://" + dirpath + "subdir?dir_file_mode=x", "myfile.txt", true, false, ""},
		// Another invalid dir_file_mode.
		{"file://" + dirpath + "subdir?dir_file_mode=-1", "myfile.txt", true, false, ""},
		// Valid dir_file_mode.
		{"file://" + dirpath + "subdir3?dir_file_mode=0666&create_dir=true", "filenotfound.txt", false, true, ""},
		// Invalid query parameter.
		{"file://" + dirpath + "?param=value", "myfile.txt", true, false, ""},
		// Unrecognized value for parameter "metadata".
		{"file://" + dirpath + "?metadata=nosuchstrategy", "myfile.txt", true, false, ""},
		// OK, with params.
		{
			fmt.Sprintf("file://%s?base_url=/show&secret_key_path=%s", dirpath, secretKeyPath),
			"myfile.txt", false, false, "hello world",
		},
		// Bad secret key filename.
		{
			fmt.Sprintf("file://%s?base_url=/show&secret_key_path=%s", dirpath, "bad"),
			"myfile.txt", true, false, "",
		},
		// Missing base_url.
		{
			fmt.Sprintf("file://%s?secret_key_path=%s", dirpath, secretKeyPath),
			"myfile.txt", true, false, "",
		},
		// Missing secret_key_path.
		{"file://" + dirpath + "?base_url=/show", "myfile.txt", true, false, ""},
	}

	ctx := context.Background()
	for i, test := range tests {
		b, err := blob.OpenBucket(ctx, test.URL)
		if b != nil {
			defer closeWithErrorCheck(t, b)
		}
		if (err != nil) != test.WantErr {
			t.Errorf("#%d: %s: got error %v, want error %v", i, test.URL, err, test.WantErr)
		}
		if err != nil {
			continue
		}
		got, err := b.ReadAll(ctx, test.Key)
		if (err != nil) != test.WantReadErr {
			t.Errorf("%s: got read error %v, want error %v", test.URL, err, test.WantReadErr)
		}
		if err != nil {
			continue
		}
		if string(got) != test.Want {
			t.Errorf("%s: got %q want %q", test.URL, got, test.Want)
		}
	}
}

func TestDirFileModeFromURL(t *testing.T) {
	ctx := context.Background()
	o := &URLOpener{}
	tests := []struct {
		query string
		want  os.FileMode
	}{
		// Octal notation with a leading "0" is the conventional way to write a
		// file mode, and is what the documented default (0777) looks like.
		{"dir_file_mode=0777", os.FileMode(0o777)},
		{"dir_file_mode=0755", os.FileMode(0o755)},
		{"dir_file_mode=0700", os.FileMode(0o700)},
		// "0o" prefix is also octal.
		{"dir_file_mode=0o644", os.FileMode(0o644)},
		// No prefix is decimal, preserving the previous behavior.
		{"dir_file_mode=511", os.FileMode(511)}, // nolint
	}
	for _, test := range tests {
		q, err := url.ParseQuery(test.query)
		if err != nil {
			t.Fatalf("%s: %v", test.query, err)
		}
		opts, err := o.forParams(ctx, q)
		if err != nil {
			t.Errorf("%s: got error %v, want nil", test.query, err)
			continue
		}
		if opts.DirFileMode != test.want {
			t.Errorf("%s: got DirFileMode %v (%#o), want %v (%#o)", test.query, opts.DirFileMode, opts.DirFileMode, test.want, test.want)
		}
	}
}

func TestEscapeBucketRootWithListPrefix(t *testing.T) {
	ctx := context.Background()
	tdir := t.TempDir()
	dir := filepath.Join(tdir, "go-cloud-fileblob")
	if err := os.MkdirAll(dir, os.ModePerm); err != nil {
		t.Fatal(err)
	}
	b, err := OpenBucket(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)

	it := b.List(&blob.ListOptions{
		Prefix: "../",
	})
	_, err = it.Next(ctx)
	if err == nil || err == io.EOF || !strings.Contains(err.Error(), "escapes bucket root") {
		t.Fatalf("Got no error or unexpected error when trying to escape bucket root via List (got %v)", err)
	}
}

func TestEscapeBucketRootAtRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("/ as root is a unix concept")
	}

	ctx := context.Background()
	b, err := OpenBucket("/", nil)
	if err != nil {
		t.Fatalf("Got error creating bucket; %#v", err)
	}
	defer closeWithErrorCheck(t, b)

	dir := t.TempDir()

	testFileKey := filepath.Join(dir, "file.txt")
	err = b.WriteAll(ctx, testFileKey, []byte("hello world"), &blob.WriterOptions{
		ContentType: "text/plain",
	})
	if err != nil {
		t.Fatal(err)
	}

	it := b.List(&blob.ListOptions{
		Prefix: dir[1:],
	})
	obj, err := it.Next(ctx)
	if err != nil {
		t.Fatalf("Got error reading next item from list: %#v", err)
	}
	if obj.Key != filepath.Join(dir, "file.txt")[1:] {
		t.Fatalf("Got unexpected filename in list: %q", obj.Key)
	}
	_, err = it.Next(ctx)
	if err != io.EOF {
		t.Fatalf("Expecting an EOF on next item in list, got: %#v", err)
	}
}

func TestEscapeFile(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(os.TempDir(), "go-cloud-fileblob-escapefile")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	victim := dir + ".attrs" // OUTSIDE the bucket
	const victimData = "IMPORTANT DATA"
	if err := os.WriteFile(victim, []byte(victimData), 0o644); err != nil {
		t.Fatal(err)
	}

	b, err := OpenBucket(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)

	// .. is explicitly out-of-bucket.
	// a/.. resolves to the bucket itself.
	for _, key := range []string{"..", "a/.."} {
		// Try both a Delete and a Write.
		if err = b.WriteAll(ctx, key, []byte("OUT-OF-BUCKET-WRITE"), nil); err == nil {
			t.Errorf("wanted error from WriteAll to %q, got nil", key)
		}
		if err = b.Delete(ctx, key); err == nil {
			t.Errorf("wanted error from Delete of %q, got nil", key)
		}
		// Make sure the bucket and victim weren't deleted or overwitten.
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("bucket was deleted by Delete of %q", key)
		}
		if _, err := os.Stat(victim); err != nil {
			t.Errorf("out-of-bucket victim was deleted by Delete of %q", key)
		}
		if got, err := os.ReadFile(victim); err != nil {
			t.Errorf("couldn't read out-of-bucket victim after WriteAll to %q: %v", key, err)
		} else if string(got) != victimData {
			t.Errorf("out-of-bucket victim was overwritten by write to %q, new content is %q", key, string(got))
		}
	}
}

func TestMd5SpoofInList(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(os.TempDir(), "go-cloud-fileblob-spoofmd5")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const victimKey = "victim"

	cwd, err := os.MkdirTemp("", "gocdk-cwd")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}

	// Plant a spoofed attrs file at a CWD-relative path matching the key.
	if err := os.WriteFile(filepath.Join(cwd, victimKey+".attrs"), []byte(`{"user.content_type":"text/spoofed","md5":"3q2+7w=="}`), 0o644); err != nil {
		t.Fatal(err)
	}

	b, err := OpenBucket(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)

	if err := b.WriteAll(ctx, victimKey, []byte("real content"), nil); err != nil {
		t.Fatalf("failed during write: %v", err)
	}

	var md5FromList []byte
	it := b.List(&blob.ListOptions{})
	for {
		o, err := it.Next(ctx)
		if err != nil {
			break
		}
		md5FromList = o.MD5
	}
	a, err := b.Attributes(ctx, victimKey)
	if err != nil {
		t.Errorf("failed to get Attributes: %v", err)
	}
	md5FromAttributes := a.MD5
	if !bytes.Equal(md5FromList, md5FromAttributes) {
		t.Error("md5 from List and from Attributes didn't match")
	}
}

func TestSkipMetadata(t *testing.T) {
	dir := t.TempDir()

	dirpath := filepath.ToSlash(dir)
	if os.PathSeparator != '/' && !strings.HasPrefix(dirpath, "/") {
		dirpath = "/" + dirpath
	}

	tests := []struct {
		URL         string
		wantSidecar bool
	}{
		{"file://" + dirpath + "?metadata=skip", false},
		{"file://" + dirpath, true},                // Implicitly sets the default strategy…
		{"file://" + dirpath + "?metadata=", true}, // … and explicitly.
	}

	ctx := t.Context()
	for _, test := range tests {
		b, err := blob.OpenBucket(ctx, test.URL)
		if b != nil {
			defer closeWithErrorCheck(t, b)
		}
		if err != nil {
			t.Fatal(err)
		}

		err = b.WriteAll(ctx, "key", []byte("hello world"), &blob.WriterOptions{
			ContentType: "text/plain",
		})
		if err != nil {
			t.Fatal(err)
		}

		_, err = os.Stat(filepath.Join(dir, "key"+attrsExt))
		if gotSidecar := !errors.Is(err, os.ErrNotExist); test.wantSidecar != gotSidecar {
			t.Errorf("Metadata sidecar file (extension %s) exists: %v, did we want it: %v",
				attrsExt, gotSidecar, test.wantSidecar)
		}
		if err := b.Delete(ctx, "key"); err != nil {
			t.Errorf("failed to delete: %v", err)
		}
	}
}

// TestListPagedSortsBeforeDirectory checks that paging doesn't skip keys when a
// file sorts before the "directory" key generated for its sibling directory.
// For example, "dir-file" sorts before "dir/" because '-' < '/', but the walk
// visits "dir/" first, so the file can show up after the page is already full.
func TestListPagedSortsBeforeDirectory(t *testing.T) {
	tests := []struct {
		name string
		keys []string
	}{
		{"one sibling", []string{"dir/a", "dir/b", "dir-file", "f"}},
		{"several siblings", []string{"a/b", "a-c", "a-d"}},
		{"nested", []string{"x/y/z", "x-w", "x-v"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			b, err := OpenBucket(t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer closeWithErrorCheck(t, b)
			for _, key := range test.keys {
				if err := b.WriteAll(ctx, key, []byte("hello"), nil); err != nil {
					t.Fatal(err)
				}
			}
			opts := &blob.ListOptions{Delimiter: "/"}

			// An unpaged list gives the keys in the order they should appear.
			var want []string
			iter := b.List(opts)
			for {
				obj, err := iter.Next(ctx)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				want = append(want, obj.Key)
			}

			// Paging must not change the set of keys, or their order.
			for pageSize := 1; pageSize <= len(test.keys); pageSize++ {
				var got []string
				for token := blob.FirstPageToken; token != nil; {
					objs, next, err := b.ListPage(ctx, token, pageSize, opts)
					if err != nil {
						t.Fatal(err)
					}
					for _, obj := range objs {
						got = append(got, obj.Key)
					}
					token = next
				}
				if !slices.Equal(got, want) {
					t.Errorf("pageSize %d: got %v, want %v", pageSize, got, want)
				}
			}
		})
	}
}

// TestListNoDelimiterKeyOrder checks that listing without a delimiter returns
// keys in lexicographic order, paged or not. "a-b" sorts before "a/x" because
// '-' < '/', even though the walk visits directory "a" before file "a-b".
func TestListNoDelimiterKeyOrder(t *testing.T) {
	tests := []struct {
		name string
		keys []string
	}{
		{"sibling after directory", []string{"a/x", "a/y", "a/z", "a-b"}},
		{"nested", []string{"x/y/z", "x/y-w", "x-v", "x/a"}},
		{"several siblings", []string{"logs/1", "logs/2", "logs-archive", "logs.txt"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			b, err := OpenBucket(t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer closeWithErrorCheck(t, b)
			for _, key := range test.keys {
				if err := b.WriteAll(ctx, key, []byte("hello"), nil); err != nil {
					t.Fatal(err)
				}
			}
			want := slices.Sorted(slices.Values(test.keys))

			var got []string
			iter := b.List(nil)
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
			if !slices.Equal(got, want) {
				t.Errorf("List: got %v, want %v", got, want)
			}

			for pageSize := 1; pageSize <= len(test.keys); pageSize++ {
				var got []string
				for token := blob.FirstPageToken; token != nil; {
					objs, next, err := b.ListPage(ctx, token, pageSize, nil)
					if err != nil {
						t.Fatal(err)
					}
					for _, obj := range objs {
						got = append(got, obj.Key)
					}
					token = next
				}
				if !slices.Equal(got, want) {
					t.Errorf("pageSize %d: got %v, want %v", pageSize, got, want)
				}
			}
		})
	}
}

// TestFailedUploadKeepsBlob checks that an Upload whose reader fails halfway
// doesn't replace the existing blob with a truncated one.
func TestFailedUploadKeepsBlob(t *testing.T) {
	for _, metadata := range []metadataOption{MetadataInSidecar, MetadataDontWrite} {
		t.Run(fmt.Sprintf("metadata=%q", metadata), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			b, err := OpenBucket(dir, &Options{Metadata: metadata, NoTempDir: true})
			if err != nil {
				t.Fatal(err)
			}
			defer closeWithErrorCheck(t, b)
			const content = "hello world"
			opts := &blob.WriterOptions{ContentType: "text/plain"}
			if err := b.WriteAll(ctx, "key", []byte(content), opts); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}

			errRead := errors.New("connection lost")
			r := io.MultiReader(strings.NewReader("goodbye"), iotest.ErrReader(errRead))
			if err := b.Upload(ctx, "key", r, opts); !errors.Is(err, errRead) {
				t.Errorf("got Upload error %v, want %v", err, errRead)
			}

			if got, err := b.ReadAll(ctx, "key"); err != nil || string(got) != content {
				t.Errorf("after the failed Upload, got %q, %v; want %q", got, err, content)
			}
			// The temporary file should be gone, too.
			after, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(after) != len(before) {
				t.Errorf("got files %v after the failed Upload, want %v", after, before)
			}
		})
	}
}

// TestFailedRenameKeepsAttributes checks that a write that fails to rename its
// temp file leaves the attributes file as it was.
func TestFailedRenameKeepsAttributes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	b, err := OpenBucket(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, b)
	const content = "hello world"
	for _, key := range []string{"key", "sub/key"} {
		if err := b.WriteAll(ctx, key, []byte(content), &blob.WriterOptions{
			ContentType: "text/html",
			Metadata:    map[string]string{"md": "a"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Make the rename fail. On Windows, a file can't be replaced while it is
	// open. On other systems, the temp file can be removed while it is open.
	r, err := b.NewReader(ctx, "key", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, r)
	err = b.WriteAll(ctx, "key", []byte("goodbye world"), &blob.WriterOptions{
		ContentType: "text/plain",
		BeforeWrite: func(as func(any) bool) error {
			var f *os.File
			if !as(&f) {
				t.Fatal("BeforeWrite.As failed")
			}
			_ = os.Remove(f.Name())
			return nil
		},
	})
	var linkErr *os.LinkError
	if !errors.As(err, &linkErr) {
		t.Fatalf("got error %v, want the rename to fail", err)
	}
	if got, err := b.ReadAll(ctx, "key"); err != nil || string(got) != content {
		t.Errorf("after the failed write, got %q, %v; want %q", got, err, content)
	}
	attrs, err := b.Attributes(ctx, "key")
	if err != nil {
		t.Fatal(err)
	}
	if attrs.ContentType != "text/html" || attrs.Metadata["md"] != "a" {
		t.Errorf("after the failed write, got content type %q and metadata %v, want them unchanged", attrs.ContentType, attrs.Metadata)
	}

	// A blob can't replace a directory. The failed write of a new blob
	// shouldn't leave an attributes file behind.
	if err := b.WriteAll(ctx, "sub", []byte(content), nil); err == nil {
		t.Error("got nil, want an error from writing to a directory")
	}
	if _, err := os.Stat(filepath.Join(dir, "sub"+attrsExt)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("got %v from Stat of the attributes file, want ErrNotExist", err)
	}
}

// TestListPrefixOfEscapedKeys checks that List finds keys whose file name
// differs from the key because of escaping, for every possible Prefix.
func TestListPrefixOfEscapedKeys(t *testing.T) {
	tests := []struct {
		name string
		keys []string
	}{
		{"double slash", []string{"https://example.com/a", "https://example.com/b/c", "https://example.org/a"}},
		{"colon", []string{"2026-01-02T03:04:05/a", "2026-01-02T03:04:05/b/c", "2026-01-02T03:04:06/a"}},
		{"control character", []string{"a\n/b", "a\n/c\t/d", "a/b"}},
		{"dots", []string{"a../b", "a../c/d", "a..b/c"}},
		{"trailing slash", []string{"dir/", "dir/a", "dir/sub/", "dir/sub/b", "dir-c", "dir//"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			b, err := OpenBucket(t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer closeWithErrorCheck(t, b)
			prefixes := map[string]bool{}
			for _, key := range test.keys {
				if err := b.WriteAll(ctx, key, []byte("hello"), nil); err != nil {
					t.Fatal(err)
				}
				for i := range len(key) + 1 {
					prefixes[key[:i]] = true
				}
			}
			for prefix := range prefixes {
				var want []string
				for _, key := range test.keys {
					if strings.HasPrefix(key, prefix) {
						want = append(want, key)
					}
				}
				slices.Sort(want)
				for pageSize := 1; pageSize <= len(test.keys); pageSize++ {
					var got []string
					for token := blob.FirstPageToken; token != nil; {
						objs, next, err := b.ListPage(ctx, token, pageSize, &blob.ListOptions{Prefix: prefix})
						if err != nil {
							t.Fatal(err)
						}
						for _, obj := range objs {
							got = append(got, obj.Key)
						}
						token = next
					}
					if !slices.Equal(got, want) {
						t.Errorf("Prefix %q, pageSize %d: got %q, want %q", prefix, pageSize, got, want)
					}
				}
			}
		})
	}
}

func TestSymlinkEscapingBucketRoot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	bucketDir := filepath.Join(dir, "bucket")
	outside := filepath.Join(dir, "outside")
	if err := os.MkdirAll(bucketDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(bucketDir, "linkdir")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(bucketDir, "linkfile")); err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(bucketDir, "realdir")
	if err := os.MkdirAll(realDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "ok.txt"), []byte("ok"), 0o666); err != nil {
		t.Fatal(err)
	}
	// A relative symlink that resolves inside the bucket keeps working.
	if err := os.Symlink("realdir", filepath.Join(bucketDir, "insidelink")); err != nil {
		t.Fatal(err)
	}
	// An absolute symlink is rejected by os.Root even when it points back
	// inside the bucket; the package doc says so.
	if err := os.Symlink(realDir, filepath.Join(bucketDir, "absinsidelink")); err != nil {
		t.Fatal(err)
	}
	b, err := OpenBucket(bucketDir, &Options{NoTempDir: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	for _, key := range []string{"linkdir/secret.txt", "linkfile"} {
		if _, err := b.ReadAll(ctx, key); err == nil {
			t.Errorf("ReadAll(%q) succeeded, want error", key)
		}
		if _, err := b.Attributes(ctx, key); err == nil {
			t.Errorf("Attributes(%q) succeeded, want error", key)
		}
	}
	if err := b.WriteAll(ctx, "linkdir/new.txt", []byte("x"), nil); err == nil {
		t.Error("WriteAll through linkdir succeeded")
	}
	if _, err := os.Stat(filepath.Join(outside, "new.txt")); !os.IsNotExist(err) {
		t.Error("outside file was created")
	}
	if err := b.Delete(ctx, "linkdir/secret.txt"); err == nil {
		t.Error("Delete through linkdir succeeded")
	}
	if _, err := os.Stat(filepath.Join(outside, "secret.txt")); err != nil {
		t.Error("outside file was deleted")
	}
	got, err := b.ReadAll(ctx, "insidelink/ok.txt")
	if err != nil || string(got) != "ok" {
		t.Errorf("inside symlink read = %q, %v", got, err)
	}
	if _, err := b.ReadAll(ctx, "absinsidelink/ok.txt"); err == nil {
		t.Error("ReadAll through absolute inside symlink succeeded, want error")
	}
	// Listing must not expose the outside file through the link.
	iter := b.List(&blob.ListOptions{Prefix: "linkdir/"})
	for {
		obj, err := iter.Next(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		t.Errorf("List exposed %q through escaping symlink", obj.Key)
	}
	if err := b.WriteAll(ctx, "a/b/c.txt", []byte("hi"), nil); err != nil {
		t.Errorf("nested write: %v", err)
	}
}

// TestListSkipsInProgressTempFiles verifies that List does not return a
// writer's temporary file while the write is in progress, since the temp
// file now lives next to the final file inside the bucket.
func TestListSkipsInProgressTempFiles(t *testing.T) {
	ctx := context.Background()
	// NoTempDir puts the in-progress temp file next to the final file,
	// where List must skip it.
	b, err := OpenBucket(t.TempDir(), &Options{NoTempDir: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if err := b.WriteAll(ctx, "keep.tmp", []byte("x"), nil); err != nil {
		t.Fatal(err)
	}
	// A name that merely ends in a short hex stamp is a real blob, not a
	// writer temp file (whose stamp is always 16 hex digits).
	if err := b.WriteAll(ctx, "backup.20260101.tmp", []byte("x"), nil); err != nil {
		t.Fatal(err)
	}
	w, err := b.NewWriter(ctx, "real/b.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	listKeys := func() []string {
		var keys []string
		iter := b.List(nil)
		for {
			obj, err := iter.Next(ctx)
			if err == io.EOF {
				return keys
			}
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			keys = append(keys, obj.Key)
		}
	}
	if got := listKeys(); !slices.Equal(got, []string{"backup.20260101.tmp", "keep.tmp"}) {
		t.Errorf("List during write = %v, want [backup.20260101.tmp keep.tmp]", got)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := listKeys(); !slices.Equal(got, []string{"backup.20260101.tmp", "keep.tmp", "real/b.txt"}) {
		t.Errorf("List after write = %v, want [backup.20260101.tmp keep.tmp real/b.txt]", got)
	}
}
