// Copyright 2023 The Go Cloud Development Kit Authors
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

package blob_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"slices"
	"sort"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"
	"gocloud.dev/blob"
	"gocloud.dev/blob/memblob"
)

var fsFiles = []string{
	"a/very/deeply/nested/sub/dir/with/a/file.txt",
	"baz.txt",
	"bazfoo.txt",
	"dir/foo.txt",
	"dir/subdir/foo.txt",
	"foo.txt",
	"foobar.txt",
}

func initBucket(t *testing.T, files []string) *blob.Bucket {
	t.Helper()

	ctx := context.Background()

	b := memblob.OpenBucket(nil)
	for _, f := range files {
		if err := b.WriteAll(ctx, f, []byte("data"), nil); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

// TestIOFS runs the test/fstest test suite for fs.FS.
func TestIOFS(t *testing.T) {
	tests := []struct {
		Description string
		Files       []string
	}{
		{
			Description: "empty bucket",
		},
		{
			Description: "non-empty bucket",
			Files:       fsFiles,
		},
	}

	for _, test := range tests {
		t.Run(test.Description, func(t *testing.T) {
			b := initBucket(t, test.Files)
			if err := fstest.TestFS(b, test.Files...); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestGlob does some basic verification that fs.Glob works as expected
// when given a blob.Bucket.
func TestGlob(t *testing.T) {
	b := initBucket(t, fsFiles)
	defer func() {
		if err := b.Close(); err != nil {
			t.Errorf("failed to Close: %v", err)
		}
	}()

	tests := []struct {
		Pattern string
		Want    []string
	}{
		{
			Pattern: "*",
			Want:    []string{"a", "baz.txt", "bazfoo.txt", "dir", "foo.txt", "foobar.txt"},
		},
		{
			Pattern: "foo*",
			Want:    []string{"foo.txt", "foobar.txt"},
		},
		{
			Pattern: "*foo*",
			Want:    []string{"bazfoo.txt", "foo.txt", "foobar.txt"},
		},
	}
	for _, test := range tests {
		t.Run(test.Pattern, func(t *testing.T) {
			if got, err := fs.Glob(b, test.Pattern); err != nil {
				t.Fatalf("Failed to glob: %v", err)
			} else if diff := cmp.Diff(got, test.Want); diff != "" {
				t.Error(diff)
			}
		})
	}
}

// TestWalkDir does some basic verification that fs.WalkDir works as expected
// when given a blob.Bucket.
func TestWalkDir(t *testing.T) {
	b := initBucket(t, fsFiles)
	defer func() {
		if err := b.Close(); err != nil {
			t.Errorf("failed to Close: %v", err)
		}
	}()

	var got []string
	fn := func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			t.Errorf("WalkFunc with path %s got error: %v", path, err)
			return err
		}
		got = append(got, path)
		return nil
	}
	if err := fs.WalkDir(b, ".", fn); err != nil {
		t.Fatalf("WalkDir got an unexpected error: %v", err)
	}
	// We want all of the files, plus the directories.
	want := append(fsFiles,
		".",
		"a",
		"a/very",
		"a/very/deeply",
		"a/very/deeply/nested",
		"a/very/deeply/nested/sub",
		"a/very/deeply/nested/sub/dir",
		"a/very/deeply/nested/sub/dir/with",
		"a/very/deeply/nested/sub/dir/with/a",
		"dir",
		"dir/subdir",
	)
	sort.Strings(want)
	if diff := cmp.Diff(got, want); diff != "" {
		t.Error(diff)
	}
}

// TestSub verifies that fs.Sub works as expected when given a blob.Bucket, and
// that the blob.Bucket can still be used afterwards.
func TestSub(t *testing.T) {
	b := initBucket(t, fsFiles)

	sub, err := fs.Sub(b, "dir")
	if err != nil {
		t.Fatal(err)
	}
	if err := fstest.TestFS(sub, "foo.txt", "subdir/foo.txt"); err != nil {
		t.Errorf("subdirectory: %v", err)
	}
	if err := fstest.TestFS(b, fsFiles...); err != nil {
		t.Errorf("bucket: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Errorf("failed to Close: %v", err)
	}
}

// TestCopy verifies that the standard library can copy a blob.Bucket to a
// directory and to archives, which it only does for regular files.
func TestCopy(t *testing.T) {
	b := initBucket(t, fsFiles)
	defer func() {
		if err := b.Close(); err != nil {
			t.Errorf("failed to Close: %v", err)
		}
	}()

	// checkFiles verifies that fsys has the same files as b.
	checkFiles := func(t *testing.T, fsys fs.FS) {
		t.Helper()

		var got []string
		err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			got = append(got, path)
			data, err := fs.ReadFile(fsys, path)
			if string(data) != "data" {
				t.Errorf("%s: got content %q, want %q", path, data, "data")
			}
			return err
		})
		if err != nil {
			t.Error(err)
		}
		if diff := cmp.Diff(got, fsFiles); diff != "" {
			t.Error(diff)
		}
	}

	t.Run("Directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.CopyFS(dir, b); err != nil {
			t.Fatal(err)
		}
		checkFiles(t, os.DirFS(dir))
	})

	t.Run("Zip", func(t *testing.T) {
		var buf bytes.Buffer
		w := zip.NewWriter(&buf)
		if err := w.AddFS(b); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		r, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
		if err != nil {
			t.Fatal(err)
		}
		checkFiles(t, r)
	})

	t.Run("Tar", func(t *testing.T) {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		if err := w.AddFS(b); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		var got []string
		r := tar.NewReader(&buf)
		for {
			h, err := r.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			// The extracted files get these permissions, so they must be readable.
			want := fs.FileMode(0o444)
			if h.Typeflag == tar.TypeDir {
				want = fs.ModeDir | 0o555
			} else {
				got = append(got, h.Name)
			}
			if mode := h.FileInfo().Mode(); mode != want {
				t.Errorf("%s: got mode %v, want %v", h.Name, mode, want)
			}
		}
		if diff := cmp.Diff(got, fsFiles); diff != "" {
			t.Error(diff)
		}
	})
}

// TestInvalidPaths verifies that keys that aren't valid io/fs paths don't show
// up in directories.
func TestInvalidPaths(t *testing.T) {
	b := initBucket(t, []string{
		// Placeholders for directories, as created by some tools.
		"dir/",
		"empty/",
		// Keys with an element that is empty, "." or "..".
		"/a.txt",
		"dir//a.txt",
		"dir/./a.txt",
		"dir/../a.txt",
		// These are valid paths; ":" is not special, even on Windows.
		"c:a.txt",
		"dir/a.txt",
	})
	want := []string{".", "c:a.txt", "dir", "dir/a.txt", "empty"}

	var got []string
	fn := func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if slices.Contains(got, path) {
			// Stop here; this could go on forever.
			t.Fatalf("WalkDir visited %q twice", path)
		}
		got = append(got, path)
		if !d.IsDir() {
			_, err = fs.ReadFile(b, path)
		}
		return err
	}
	if err := fs.WalkDir(b, ".", fn); err != nil {
		t.Errorf("WalkDir got an unexpected error: %v", err)
	}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Error(diff)
	}

	if err := fstest.TestFS(b, want[1:]...); err != nil {
		t.Error(err)
	}
}
