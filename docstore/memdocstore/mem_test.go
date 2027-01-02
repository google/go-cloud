// Copyright 2019 The Go Cloud Development Kit Authors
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

package memdocstore

import (
	"context"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"gocloud.dev/docstore"
	"gocloud.dev/docstore/driver"
	"gocloud.dev/docstore/drivertest"
	"gocloud.dev/gcerrors"
)

type harness struct{}

func newHarness(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
	t.Helper()

	return &harness{}, nil
}

func (h *harness) MakeCollection(_ context.Context, kind drivertest.CollectionKind) (driver.Collection, error) {
	switch kind {
	case drivertest.SingleKey, drivertest.NoRev:
		return newCollection(drivertest.KeyField, nil, nil)
	case drivertest.TwoKey:
		return newCollection("", drivertest.HighScoreKey, nil)
	case drivertest.AltRev:
		return newCollection(drivertest.KeyField, nil, &Options{RevisionField: drivertest.AlternateRevisionField})
	default:
		panic("bad kind")
	}
}

func (*harness) BeforeDoTypes() []any    { return nil }
func (*harness) BeforeQueryTypes() []any { return nil }

func (*harness) RevisionsEqual(rev1, rev2 any) bool { return rev1 == rev2 }

func (*harness) AtomicWritesKind() drivertest.AtomicWritesSupportKind {
	return drivertest.MultiplePartitions
}

func (*harness) Close() {}

func TestConformance(t *testing.T) {
	// CodecTester is nil because memdocstore has no native representation.
	drivertest.RunConformanceTests(t, newHarness, nil, nil)
}

func closeWithErrorCheck(t testing.TB, c io.Closer) {
	if err := c.Close(); err != nil {
		t.Errorf("failed to close: %v", err)
	}
}

type docmap = map[string]any

// memdocstore-specific tests.

// The following tests test memdocstore's backend implementation.

func TestUpdateEncodesValues(t *testing.T) {
	// Check that update encodes the values in mods.
	ctx := context.Background()
	dc, err := newCollection(drivertest.KeyField, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer closeWithErrorCheck(t, coll)
	doc := docmap{drivertest.KeyField: "testUpdateEncodes", "a": 1, dc.RevisionField(): nil}
	if err := coll.Put(ctx, doc); err != nil {
		t.Fatal(err)
	}
	if err := coll.Update(ctx, doc, docstore.Mods{"a": 2}); err != nil {
		t.Fatal(err)
	}
	got := docmap{drivertest.KeyField: doc[drivertest.KeyField]}
	// This Get will fail if the int value 2 in the above mod was not encoded to an int64.
	if err := coll.Get(ctx, got); err != nil {
		t.Fatal(err)
	}
	want := docmap{
		drivertest.KeyField: doc[drivertest.KeyField],
		"a":                 int64(2),
		dc.RevisionField():  got[dc.RevisionField()],
	}
	if !cmp.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestUpdateAtomic(t *testing.T) {
	// Check that update is atomic.
	ctx := context.Background()
	dc, err := newCollection(drivertest.KeyField, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer closeWithErrorCheck(t, coll)
	doc := docmap{drivertest.KeyField: "testUpdateAtomic", "a": "A", "b": "B", dc.RevisionField(): nil}

	mods := docstore.Mods{"a": "Y", "b.c": "Z"} // "b" is not a map, so "b.c" is an error
	if err := coll.Put(ctx, doc); err != nil {
		t.Fatal(err)
	}
	if errs := coll.Actions().Update(doc, mods).Do(ctx); errs == nil {
		t.Fatal("got nil, want errors")
	}
	got := docmap{drivertest.KeyField: doc[drivertest.KeyField]}
	if err := coll.Get(ctx, got); err != nil {
		t.Fatal(err)
	}
	want := docmap{
		drivertest.KeyField: doc[drivertest.KeyField],
		dc.RevisionField():  got[dc.RevisionField()],
		"a":                 "A",
		"b":                 "B",
	}
	if !cmp.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestAtomicWritesFailureLeavesNoWrites(t *testing.T) {
	// A failing action in an atomic write must undo the actions that ran
	// before it.
	ctx := context.Background()
	dc, err := newCollection(drivertest.KeyField, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer closeWithErrorCheck(t, coll)
	for _, doc := range []docmap{
		{drivertest.KeyField: "b", "n": 1},
		{drivertest.KeyField: "c", "s": "S"},
		{drivertest.KeyField: "d", "y": 2},
	} {
		if err := coll.Put(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	errs := coll.Actions().AtomicWrites().
		Put(docmap{drivertest.KeyField: "a", "x": 1}).
		Update(docmap{drivertest.KeyField: "b"}, docstore.Mods{"n": docstore.Increment(1), "m.k": "K"}).
		Delete(docmap{drivertest.KeyField: "d"}).
		Update(docmap{drivertest.KeyField: "c"}, docstore.Mods{"s": docstore.Increment(1)}).
		Do(ctx)
	if errs == nil {
		t.Fatal("got nil, want errors")
	}
	if err := coll.Get(ctx, docmap{drivertest.KeyField: "a"}); gcerrors.Code(err) != gcerrors.NotFound {
		t.Errorf("Get(a): got %v, want NotFound", err)
	}
	got := docmap{drivertest.KeyField: "b"}
	if err := coll.Get(ctx, got); err != nil {
		t.Fatal(err)
	}
	want := docmap{drivertest.KeyField: "b", "n": int64(1)}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("got=-, want=+: %s", diff)
	}
	got = docmap{drivertest.KeyField: "d"}
	if err := coll.Get(ctx, got); err != nil {
		t.Fatalf("Get(d): %v", err)
	}
	want = docmap{drivertest.KeyField: "d", "y": int64(2)}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("got=-, want=+: %s", diff)
	}
}

func TestAtomicWritesFailureKeepsRevisions(t *testing.T) {
	// A failed atomic write must not change the revisions of the documents
	// passed to it, or the next write of those documents fails.
	ctx := context.Background()
	dc, err := newCollection(drivertest.KeyField, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer closeWithErrorCheck(t, coll)

	const rev = docstore.DefaultRevisionField
	put := docmap{drivertest.KeyField: "a", rev: nil}
	update := docmap{drivertest.KeyField: "b", rev: nil}
	for _, doc := range []docmap{put, update, {drivertest.KeyField: "c"}} {
		if err := coll.Put(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	putRev, updateRev := put[rev], update[rev]

	err = coll.Actions().AtomicWrites().
		Put(put).
		Update(update, docstore.Mods{"n": 1}).
		Create(docmap{drivertest.KeyField: "c"}).
		Do(ctx)
	if err == nil {
		t.Fatal("got nil, want error")
	}
	if got := put[rev]; got != putRev {
		t.Errorf("Put: got revision %v, want %v", got, putRev)
	}
	if got := update[rev]; got != updateRev {
		t.Errorf("Update: got revision %v, want %v", got, updateRev)
	}
	if err := coll.Put(ctx, put); err != nil {
		t.Errorf("Put after the failed write: %v", err)
	}
	if err := coll.Update(ctx, update, docstore.Mods{"n": 1}); err != nil {
		t.Errorf("Update after the failed write: %v", err)
	}
}

func TestAtomicWritesKeylessCreate(t *testing.T) {
	// A Create without a key belongs to its atomic group like any other
	// write: it is rolled back when the group fails, and committed with the
	// group when it succeeds.
	ctx := context.Background()
	dc, err := newCollection(drivertest.KeyField, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer closeWithErrorCheck(t, coll)
	if err := coll.Put(ctx, docmap{drivertest.KeyField: "a", "s": "S"}); err != nil {
		t.Fatal(err)
	}

	count := func() int {
		t.Helper()
		iter := coll.Query().Get(ctx)
		defer iter.Stop()
		n := 0
		for {
			err := iter.Next(ctx, docmap{})
			if err == io.EOF {
				return n
			}
			if err != nil {
				t.Fatal(err)
			}
			n++
		}
	}

	// Incrementing a string fails, so the whole group must fail.
	errs := coll.Actions().AtomicWrites().
		Create(docmap{"x": 1}).
		Update(docmap{drivertest.KeyField: "a"}, docstore.Mods{"s": docstore.Increment(1)}).
		Do(ctx)
	if errs == nil {
		t.Fatal("got nil, want errors")
	}
	if got := count(); got != 1 {
		t.Errorf("after failed atomic write: got %d docs, want 1 (keyless Create was not rolled back)", got)
	}

	created := docmap{"x": 2}
	errs = coll.Actions().AtomicWrites().
		Create(created).
		Update(docmap{drivertest.KeyField: "a"}, docstore.Mods{"s": "T"}).
		Do(ctx)
	if errs != nil {
		t.Fatal(errs)
	}
	if got := count(); got != 2 {
		t.Errorf("after successful atomic write: got %d docs, want 2", got)
	}
	got := docmap{drivertest.KeyField: created[drivertest.KeyField]}
	if err := coll.Get(ctx, got); err != nil {
		t.Fatalf("Get(created): %v", err)
	}
	if got["x"] != int64(2) {
		t.Errorf("created doc: got x=%v, want 2", got["x"])
	}
}

func TestStoredDocCopy(t *testing.T) {
	d := storedDoc{
		"m": map[string]any{"k": "v"},
		"l": []any{map[string]any{"k": "v"}, []any{1}},
		"b": []byte("b"),
	}
	cp := d.copy()
	cp["m"].(map[string]any)["k"] = "changed"
	cp["l"].([]any)[0].(map[string]any)["k"] = "changed"
	cp["l"].([]any)[1].([]any)[0] = 2
	cp["b"].([]byte)[0] = 'x'
	want := storedDoc{
		"m": map[string]any{"k": "v"},
		"l": []any{map[string]any{"k": "v"}, []any{1}},
		"b": []byte("b"),
	}
	if diff := cmp.Diff(d, want); diff != "" {
		t.Errorf("changing the copy changed the original (got=-, want=+): %s", diff)
	}
}

func TestUpdateCreatesMissingMaps(t *testing.T) {
	// Check that an update of a nested field creates the maps along the
	// field path that don't exist yet.
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		mods   docstore.Mods
		atomic bool
		want   docmap
	}{
		{
			name: "set",
			mods: docstore.Mods{"a.b": 2},
			want: docmap{"a": map[string]any{"b": int64(2)}},
		},
		{
			name: "increment",
			mods: docstore.Mods{"a.b": docstore.Increment(5)},
			want: docmap{"a": map[string]any{"b": int64(5)}},
		},
		{
			name: "deep",
			mods: docstore.Mods{"a.b.c": "C", "a.d": "D", "e": "E"},
			want: docmap{"a": map[string]any{"b": map[string]any{"c": "C"}, "d": "D"}, "e": "E"},
		},
		{
			name: "delete",
			mods: docstore.Mods{"a.b": nil, "e": "E"},
			want: docmap{"e": "E"},
		},
		{
			name:   "atomic writes",
			mods:   docstore.Mods{"a.b": 2},
			atomic: true,
			want:   docmap{"a": map[string]any{"b": int64(2)}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dc, err := newCollection(drivertest.KeyField, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			coll := docstore.NewCollection(dc)
			defer closeWithErrorCheck(t, coll)
			doc := docmap{drivertest.KeyField: "testUpdateCreatesMissingMaps", dc.RevisionField(): nil}
			if err := coll.Put(ctx, doc); err != nil {
				t.Fatal(err)
			}
			actions := coll.Actions()
			if tc.atomic {
				actions = actions.AtomicWrites()
			}
			if err := actions.Update(doc, tc.mods).Do(ctx); err != nil {
				t.Fatal(err)
			}
			got := docmap{drivertest.KeyField: doc[drivertest.KeyField]}
			if err := coll.Get(ctx, got); err != nil {
				t.Fatal(err)
			}
			tc.want[drivertest.KeyField] = doc[drivertest.KeyField]
			tc.want[dc.RevisionField()] = got[dc.RevisionField()]
			if diff := cmp.Diff(got, tc.want); diff != "" {
				t.Errorf("got=-, want=+: %s", diff)
			}
		})
	}

	t.Run("atomic on error", func(t *testing.T) {
		// A failing mod must not leave behind maps created for another mod.
		dc, err := newCollection(drivertest.KeyField, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coll := docstore.NewCollection(dc)
		defer closeWithErrorCheck(t, coll)
		doc := docmap{drivertest.KeyField: "testUpdateCreatesMissingMapsAtomic", "z": "Z", dc.RevisionField(): nil}
		if err := coll.Put(ctx, doc); err != nil {
			t.Fatal(err)
		}
		mods := docstore.Mods{"a.b": 2, "z.c": "C"} // "z" is not a map, so "z.c" is an error
		if err := coll.Update(ctx, doc, mods); err == nil {
			t.Fatal("got nil, want error")
		}
		got := docmap{drivertest.KeyField: doc[drivertest.KeyField]}
		if err := coll.Get(ctx, got); err != nil {
			t.Fatal(err)
		}
		want := docmap{
			drivertest.KeyField: doc[drivertest.KeyField],
			dc.RevisionField():  got[dc.RevisionField()],
			"z":                 "Z",
		}
		if diff := cmp.Diff(got, want); diff != "" {
			t.Errorf("got=-, want=+: %s", diff)
		}
	})
}

func TestQueryNested(t *testing.T) {
	ctx := context.Background()

	dc, err := newCollection(drivertest.KeyField, nil, &Options{AllowNestedSliceQueries: true})
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer closeWithErrorCheck(t, coll)

	// Set up test documents
	testDocs := []docmap{{
		drivertest.KeyField: "TestQueryNested",
		"list":              []any{docmap{"a": "A"}},
		"map":               docmap{"b": "B"},
		"listOfMaps":        []any{docmap{"id": "1"}, docmap{"id": "2"}, docmap{"id": "3"}},
		"mapOfLists":        docmap{"ids": []any{"1", "2", "3"}},
		"deep":              []any{docmap{"nesting": []any{docmap{"of": docmap{"elements": "yes"}}}}},
		"listOfLists":       []any{docmap{"items": []any{docmap{"price": 10}, docmap{"price": 20}}}},
		"batches":           [][]int{{1, 3}},
		dc.RevisionField():  nil,
	}, {
		drivertest.KeyField: "CheapItems",
		"items":             []any{docmap{"price": 10}, docmap{"price": 1}},
		dc.RevisionField():  nil,
	}, {
		drivertest.KeyField: "ExpensiveItems",
		"items":             []any{docmap{"price": 50}, docmap{"price": 100}},
		dc.RevisionField():  nil,
	}}

	for _, testDoc := range testDocs {
		err = coll.Put(ctx, testDoc)
		if err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name     string
		where    []any
		wantKeys []string
	}{
		{
			name:     "list field match",
			where:    []any{"list.a", "=", "A"},
			wantKeys: []string{"TestQueryNested"},
		}, {
			name:  "list field no match",
			where: []any{"list.a", "=", "missing"},
		}, {
			name:     "map field match",
			where:    []any{"map.b", "=", "B"},
			wantKeys: []string{"TestQueryNested"},
		}, {
			name:     "list of maps field match",
			where:    []any{"listOfMaps.id", "=", "2"},
			wantKeys: []string{"TestQueryNested"},
		}, {
			name:     "map of lists field match",
			where:    []any{"mapOfLists.ids", "=", "1"},
			wantKeys: []string{"TestQueryNested"},
		}, {
			name:     "deep nested field match",
			where:    []any{"deep.nesting.of.elements", "=", "yes"},
			wantKeys: []string{"TestQueryNested"},
		}, {
			name:     "list of lists exact price 10",
			where:    []any{"listOfLists.items.price", "=", 10},
			wantKeys: []string{"TestQueryNested"},
		}, {
			name:     "list of lists exact price 20",
			where:    []any{"listOfLists.items.price", "=", 20},
			wantKeys: []string{"TestQueryNested"},
		}, {
			name:     "list of lists price less than or equal to 20",
			where:    []any{"listOfLists.items.price", "<=", 20},
			wantKeys: []string{"TestQueryNested"},
		}, {
			name:     "items price equals 1",
			where:    []any{"items.price", "=", 1},
			wantKeys: []string{"CheapItems"},
		}, {
			name:  "items price equals 5 (no match)",
			where: []any{"items.price", "=", 5},
		}, {
			name:     "items price less than 10 with an equal price first",
			where:    []any{"items.price", "<", 10},
			wantKeys: []string{"CheapItems"},
		}, {
			name:     "items price greater than 50 with an equal price first",
			where:    []any{"items.price", ">", 50},
			wantKeys: []string{"ExpensiveItems"},
		}, {
			name:     "list of lists price less than 20 with an equal price last",
			where:    []any{"listOfLists.items.price", "<", 20},
			wantKeys: []string{"TestQueryNested"},
		}, {
			name:     "match a later element of a nested slice",
			where:    []any{"batches", ">", 2},
			wantKeys: []string{"TestQueryNested"},
		}, {
			name:     "items price not-in excludes a match in any position",
			where:    []any{"items.price", "not-in", []int{5, 1}},
			wantKeys: []string{"ExpensiveItems"},
		}, {
			name:     "items price greater than or equal to 1",
			where:    []any{"items.price", ">=", 1},
			wantKeys: []string{"CheapItems", "ExpensiveItems"},
		}, {
			name:     "items price greater than or equal to 5",
			where:    []any{"items.price", ">=", 5},
			wantKeys: []string{"CheapItems", "ExpensiveItems"},
		}, {
			name:     "items price greater than or equal to 10",
			where:    []any{"items.price", ">=", 10},
			wantKeys: []string{"CheapItems", "ExpensiveItems"},
		}, {
			name:     "items price less than or equal to 50",
			where:    []any{"items.price", "<=", 50},
			wantKeys: []string{"CheapItems", "ExpensiveItems"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			iter := coll.Query().Where(docstore.FieldPath(tc.where[0].(string)), tc.where[1].(string), tc.where[2]).Get(ctx)
			var got []docmap
			for {
				doc := docmap{}
				err := iter.Next(ctx, doc)
				if err != nil {
					if err == io.EOF {
						break
					}
					t.Fatal(err)
				}
				got = append(got, doc)
			}

			// Extract keys from results
			var gotKeys []string
			for _, d := range got {
				if key, ok := d[drivertest.KeyField].(string); ok {
					gotKeys = append(gotKeys, key)
				}
			}
			slices.Sort(gotKeys)

			diff := cmp.Diff(gotKeys, tc.wantKeys)
			if diff != "" {
				t.Errorf("query results mismatch (-got +want):\n%s", diff)
			}
		})
	}
}

func TestSortDocs(t *testing.T) {
	newDocs := func() []storedDoc {
		return []storedDoc{
			{"a": int64(1), "b": "1", "c": 3.0},
			{"a": int64(2), "b": "2", "c": 4.0},
			{"a": int64(3), "b": "3"}, // missing "c"
		}
	}
	inorder := newDocs()
	reversed := newDocs()
	for i := 0; i < len(reversed)/2; i++ {
		j := len(reversed) - i - 1
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}

	for _, test := range []struct {
		field     string
		ascending bool
		want      []storedDoc
	}{
		{"a", true, inorder},
		{"a", false, reversed},
		{"b", true, inorder},
		{"b", false, reversed},
		{"c", true, inorder},
		{"c", false, []storedDoc{inorder[1], inorder[0], inorder[2]}},
	} {
		got := newDocs()
		sortDocs(got, test.field, test.ascending)
		if diff := cmp.Diff(got, test.want); diff != "" {
			t.Errorf("%q, asc=%t:\n%s", test.field, test.ascending, diff)
		}
	}
}

func TestSortDocsMixedValues(t *testing.T) {
	// Documents that can't be compared with the others must not change the order
	// of the rest, whatever order the documents start in.
	now := time.Now()
	docs := []storedDoc{
		{"x": int64(1)},
		{"x": 2.5},
		{"x": int64(3)},
		{"x": "a"},
		{"x": "b"},
		{"x": now},
		{"x": now.Add(time.Second)},
		{"x": nil},
		{"x": math.NaN()},
		{"x": true},
		{"y": int64(1)}, // missing "x"
	}
	const nSorted = 7 // the rest are in no particular order
	want := map[bool][]any{
		true:  {int64(1), 2.5, int64(3), "a", "b", now, now.Add(time.Second)},
		false: {int64(3), 2.5, int64(1), "b", "a", now.Add(time.Second), now},
	}
	rnd := rand.New(rand.NewSource(1))
	for range 100 {
		rnd.Shuffle(len(docs), func(i, j int) { docs[i], docs[j] = docs[j], docs[i] })
		for asc, want := range want {
			got := slices.Clone(docs)
			sortDocs(got, "x", asc)
			var gotValues []any
			for _, doc := range got[:nSorted] {
				gotValues = append(gotValues, doc["x"])
			}
			if diff := cmp.Diff(gotValues, want); diff != "" {
				t.Fatalf("asc=%t:\n%s", asc, diff)
			}
		}
	}
}

func TestSaveAndLoad(t *testing.T) {
	dir := t.TempDir()

	// Load from nonexistent file should return empty data.
	f := filepath.Join(dir, "saveAndLoad")
	got, err := loadDocs(f)
	if err != nil {
		t.Fatalf("loading from nonexistent file, got %v, want nil", err)
	}
	if len(got) != 0 {
		t.Fatalf("loading from nonexistent file, got %v, want empty map", got)
	}

	// Save some data into the file.
	docs := map[any]storedDoc{
		"k1": {"key": "k1", "a": 1},
		"k2": {"key": "k2", "b": 2},
	}
	if err := saveDocs(f, docs); err != nil {
		t.Fatal(err)
	}
	// File should exist now.
	if _, err := os.Lstat(f); err != nil {
		t.Fatal(err)
	}

	// Reload the data.
	got, err = loadDocs(f)
	if err != nil {
		t.Fatal(err)
	}
	if !cmp.Equal(got, docs) {
		t.Errorf("\ngot  %v\nwant %v", got, docs)
	}
}

func TestFailedSaveKeepsFile(t *testing.T) {
	// gob can't encode a key of a type that isn't registered.
	type unregistered struct{ A, B string }

	ctx := context.Background()
	opts := &Options{Filename: filepath.Join(t.TempDir(), "failedSave")}
	keyFunc := func(doc docstore.Document) any {
		m := doc.(docmap)
		if m["b"] == nil {
			return m["a"]
		}
		return unregistered{m["a"].(string), m["b"].(string)}
	}
	open := func() *docstore.Collection {
		t.Helper()
		coll, err := OpenCollectionWithKeyFunc(keyFunc, opts)
		if err != nil {
			t.Fatal(err)
		}
		return coll
	}

	coll := open()
	if err := coll.Put(ctx, docmap{"a": "saved"}); err != nil {
		t.Fatal(err)
	}
	if err := coll.Close(); err != nil {
		t.Fatal(err)
	}

	coll = open()
	if err := coll.Put(ctx, docmap{"a": "x", "b": "y"}); err != nil {
		t.Fatal(err)
	}
	if err := coll.Close(); err == nil {
		t.Fatal("got nil, want an error from Close")
	}

	// The document from the first save must still be there.
	coll = open()
	defer closeWithErrorCheck(t, coll)
	if err := coll.Get(ctx, docmap{"a": "saved"}); err != nil {
		t.Error(err)
	}
}

func TestSaveAndLoadAllTypes(t *testing.T) {
	// Every value that a document can hold must survive a save and load.
	ctx := context.Background()
	opts := &Options{Filename: filepath.Join(t.TempDir(), "allTypes")}
	coll, err := OpenCollection(drivertest.KeyField, opts)
	if err != nil {
		t.Fatal(err)
	}
	want := docmap{
		drivertest.KeyField: "k",
		"nil":               nil,
		"bool":              true,
		"int":               int64(1),
		"float":             1.5,
		"string":            "s",
		"bytes":             []byte("b"),
		"time":              time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC),
		"list":              []any{int64(1), nil, []any{"x"}},
		"map":               map[string]any{"a": map[string]any{"b": int64(2)}},
	}
	if err := coll.Put(ctx, want); err != nil {
		t.Fatal(err)
	}
	if err := coll.Close(); err != nil {
		t.Fatal(err)
	}

	coll, err = OpenCollection(drivertest.KeyField, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, coll)
	got := docmap{drivertest.KeyField: "k"}
	if err := coll.Get(ctx, got); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(got, want); diff != "" {
		t.Errorf("got, want: %s", diff)
	}
}

func TestRevisionsAfterLoad(t *testing.T) {
	// Revisions must not repeat after a collection is loaded from a file, or
	// conflicting writes go undetected.
	ctx := context.Background()
	opts := &Options{Filename: filepath.Join(t.TempDir(), "revisions")}
	coll, err := OpenCollection(drivertest.KeyField, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := coll.Put(ctx, docmap{drivertest.KeyField: "k", docstore.DefaultRevisionField: nil}); err != nil {
		t.Fatal(err)
	}
	if err := coll.Close(); err != nil {
		t.Fatal(err)
	}

	coll, err = OpenCollection(drivertest.KeyField, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, coll)
	doc1 := docmap{drivertest.KeyField: "k"}
	doc2 := docmap{drivertest.KeyField: "k"}
	for _, doc := range []docmap{doc1, doc2} {
		if err := coll.Get(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	doc1["a"] = 1
	if err := coll.Put(ctx, doc1); err != nil {
		t.Fatal(err)
	}
	doc2["a"] = 2
	if err := coll.Put(ctx, doc2); gcerrors.Code(err) != gcerrors.FailedPrecondition {
		t.Errorf("Put with an old revision: got %v, want FailedPrecondition", err)
	}
}

type (
	stringKey string
	textKey   int
)

func (k textKey) MarshalText() ([]byte, error) { return fmt.Appendf(nil, "text%d", int(k)), nil }

func TestKeyTypes(t *testing.T) {
	// A document must be found by any key that is encoded to the same value,
	// including the one that a query returns, also after a save and load.
	ctx := context.Background()
	for _, test := range []struct {
		name     string
		key      any
		same     any // another key for the same document
		inMap    any // the key when the document is read into a map
		otherKey any // a key for a different document
	}{
		{"int", 7, uint8(7), int64(7), 8},
		{"float32", float32(1.5), 1.5, 1.5, 2.5},
		{"string", "k", stringKey("k"), "k", []byte("k")},
		{"named string", stringKey("k"), "k", "k", "k2"},
		{"text marshaler", textKey(1), "text1", "text1", textKey(2)},
		{"bytes", []byte("k"), []byte("k"), []byte("k"), "k"},
	} {
		t.Run(test.name, func(t *testing.T) {
			opts := &Options{Filename: filepath.Join(t.TempDir(), "keys")}
			coll, err := OpenCollection(drivertest.KeyField, opts)
			if err != nil {
				t.Fatal(err)
			}
			if err := coll.Create(ctx, docmap{drivertest.KeyField: test.key, "x": 1}); err != nil {
				t.Fatal(err)
			}
			for _, when := range []string{"before", "after"} {
				got := docmap{}
				if err := coll.Query().Get(ctx).Next(ctx, got); err != nil {
					t.Fatalf("%s loading: %v", when, err)
				}
				if diff := cmp.Diff(got[drivertest.KeyField], test.inMap); diff != "" {
					t.Errorf("%s loading: got, want: %s", when, diff)
				}
				for _, key := range []any{test.key, test.same, test.inMap} {
					if err := coll.Get(ctx, docmap{drivertest.KeyField: key}); err != nil {
						t.Errorf("%s loading: Get with key %v of type %[2]T: %v", when, key, err)
					}
				}
				err := coll.Get(ctx, docmap{drivertest.KeyField: test.otherKey})
				if c := gcerrors.Code(err); c != gcerrors.NotFound {
					t.Errorf("%s loading: Get with a different key: got %v, want NotFound", when, err)
				}
				if err := coll.Close(); err != nil {
					t.Fatal(err)
				}
				if coll, err = OpenCollection(drivertest.KeyField, opts); err != nil {
					t.Fatal(err)
				}
			}
			closeWithErrorCheck(t, coll)
		})
	}
}

func TestLoadKeysOfOlderVersions(t *testing.T) {
	// Older versions saved the keys as the caller passed them.
	ctx := context.Background()
	opts := &Options{Filename: filepath.Join(t.TempDir(), "oldKeys")}
	rev := docstore.DefaultRevisionField
	if err := saveDocs(opts.Filename, mapOfDocs{
		1:        {drivertest.KeyField: int64(1), "x": "only", rev: int64(1)},
		2:        {drivertest.KeyField: int64(2), "x": "old", rev: int64(2)},
		int64(2): {drivertest.KeyField: int64(2), "x": "new", rev: int64(3)},
	}); err != nil {
		t.Fatal(err)
	}
	coll, err := OpenCollection(drivertest.KeyField, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, coll)
	for key, want := range map[int]string{1: "only", 2: "new"} {
		got := docmap{drivertest.KeyField: key}
		if err := coll.Get(ctx, got); err != nil {
			t.Fatal(err)
		}
		if got["x"] != want {
			t.Errorf("key %d: got %v, want %q", key, got["x"], want)
		}
	}
}

func TestInvalidKeys(t *testing.T) {
	ctx := context.Background()
	coll, err := OpenCollection(drivertest.KeyField, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, coll)
	s := "k"
	for _, key := range []any{[]string{"k"}, map[string]any{"k": 1}, &s} {
		err := coll.Put(ctx, docmap{drivertest.KeyField: key})
		if c := gcerrors.Code(err); c != gcerrors.InvalidArgument {
			t.Errorf("key %v of type %[1]T: got %v, want InvalidArgument", key, err)
		}
	}
}

func TestStoredDocsDoNotAliasUserValues(t *testing.T) {
	// The collection keeps its own copy of each document: changing a value
	// after Put, or changing a value returned by Get, must not change what
	// is stored.
	ctx := context.Background()
	dc, err := newCollection(drivertest.KeyField, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer closeWithErrorCheck(t, coll)

	b := []byte("abc")
	if err := coll.Put(ctx, docmap{drivertest.KeyField: "k", "b": b, "m": map[string]any{"x": "y"}}); err != nil {
		t.Fatal(err)
	}
	b[0] = 'X' // change the caller's slice after Put

	got := docmap{drivertest.KeyField: "k"}
	if err := coll.Get(ctx, got); err != nil {
		t.Fatal(err)
	}
	// Change what Get returned.
	got["b"].([]byte)[1] = 'Y'
	got["m"].(map[string]any)["x"] = "changed"

	got2 := docmap{drivertest.KeyField: "k"}
	if err := coll.Get(ctx, got2); err != nil {
		t.Fatal(err)
	}
	want := docmap{drivertest.KeyField: "k", "b": []byte("abc"), "m": map[string]any{"x": "y"}}
	if diff := cmp.Diff(got2, want); diff != "" {
		t.Errorf("stored document changed without a write (got=-, want=+): %s", diff)
	}
}

func TestQueryConcurrentWithUpdate(t *testing.T) {
	// Query results are decoded after RunGetQuery returns, without the
	// collection's lock. They must not read the stored documents that a
	// concurrent Update changes in place. Run with -race.
	ctx := context.Background()
	dc, err := newCollection(drivertest.KeyField, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer closeWithErrorCheck(t, coll)
	if err := coll.Put(ctx, docmap{drivertest.KeyField: "k", "n": 0, "m": map[string]any{"a": 0}}); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 200 {
			mods := docstore.Mods{"n": docstore.Increment(1), "m.a": i, docstore.FieldPath(fmt.Sprintf("m.f%d", i%10)): i}
			if err := coll.Update(ctx, docmap{drivertest.KeyField: "k"}, mods); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	defer func() { <-done }()
	for range 200 {
		iter := coll.Query().Get(ctx)
		for {
			got := docmap{}
			if err := iter.Next(ctx, got); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
		}
		iter.Stop()
	}
}

func TestProjectedNullFields(t *testing.T) {
	ctx := context.Background()
	coll, err := OpenCollection(drivertest.KeyField, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, coll)

	stored := docmap{
		drivertest.KeyField: "k",
		"status":            nil,
		"details":           docmap{"note": nil, "label": "active", "hidden": true},
		"archived":          nil,
	}
	if err := coll.Put(ctx, stored); err != nil {
		t.Fatal(err)
	}
	paths := []docstore.FieldPath{"status", "details.note", "details.label", "details.missing", "archived.reason"}
	want := docmap{
		drivertest.KeyField: "k",
		"status":            nil,
		"details":           docmap{"note": nil, "label": "active"},
	}

	t.Run("FullGet", func(t *testing.T) {
		got := docmap{drivertest.KeyField: "k"}
		if err := coll.Get(ctx, got); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(stored, got); diff != "" {
			t.Errorf("Get() without projection mismatch (-want +got):\n%s", diff)
		}
	})
	t.Run("Get", func(t *testing.T) {
		got := docmap{drivertest.KeyField: "k"}
		if err := coll.Get(ctx, got, paths...); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("Get() mismatch (-want +got):\n%s", diff)
		}
	})
	t.Run("Query", func(t *testing.T) {
		iter := coll.Query().Get(ctx, paths...)
		defer iter.Stop()
		got := docmap{}
		if err := iter.Next(ctx, got); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("Query().Get() mismatch (-want +got):\n%s", diff)
		}
		if err := iter.Next(ctx, docmap{}); err != io.EOF {
			t.Errorf("Next() = %v, want EOF", err)
		}
	})
	t.Run("NotInFilter", func(t *testing.T) {
		iter := coll.Query().Where("status", "not-in", []string{"closed"}).Get(ctx)
		defer iter.Stop()
		if err := iter.Next(ctx, docmap{}); err != io.EOF {
			t.Errorf("Next() with not-in filter on null field = %v, want EOF", err)
		}
	})
}

func TestNullIntoNonNullableField(t *testing.T) {
	// A null can't be stored in a time.Time or a struct. Decoding it must
	// return an error, not panic.
	type inner struct{ Name string }
	type timeDoc struct {
		ID    string
		Value time.Time
	}
	type structDoc struct {
		ID    string
		Value inner
	}

	ctx := context.Background()
	coll, err := OpenCollection("ID", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWithErrorCheck(t, coll)

	if err := coll.Put(ctx, docmap{"ID": "k", "Value": nil}); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name   string
		newDoc func() docstore.Document
	}{
		{"Time", func() docstore.Document { return &timeDoc{ID: "k"} }},
		{"Struct", func() docstore.Document { return &structDoc{ID: "k"} }},
	} {
		for _, read := range []struct {
			name  string
			paths []docstore.FieldPath
		}{
			{"Full", nil},
			{"Projected", []docstore.FieldPath{"Value"}},
		} {
			t.Run(test.name+"/"+read.name+"/Get", func(t *testing.T) {
				err := coll.Get(ctx, test.newDoc(), read.paths...)
				if c := gcerrors.Code(err); c != gcerrors.InvalidArgument {
					t.Errorf("Get() = %v, want InvalidArgument", err)
				}
			})
			t.Run(test.name+"/"+read.name+"/Query", func(t *testing.T) {
				iter := coll.Query().Get(ctx, read.paths...)
				defer iter.Stop()
				err := iter.Next(ctx, test.newDoc())
				if c := gcerrors.Code(err); c != gcerrors.InvalidArgument {
					t.Errorf("Next() = %v, want InvalidArgument", err)
				}
			})
		}
	}
}

func TestGetResultConcurrentWithUpdate(t *testing.T) {
	// A nested map returned by Get must not be the stored map that a
	// concurrent Update changes in place. Run with -race.
	ctx := context.Background()
	dc, err := newCollection(drivertest.KeyField, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer closeWithErrorCheck(t, coll)
	if err := coll.Put(ctx, docmap{drivertest.KeyField: "k", "m": map[string]any{"a": 0}}); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 200 {
			if err := coll.Update(ctx, docmap{drivertest.KeyField: "k"}, docstore.Mods{"m.a": i}); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	defer func() { <-done }()
	for range 200 {
		got := docmap{drivertest.KeyField: "k"}
		if err := coll.Get(ctx, got); err != nil {
			t.Fatal(err)
		}
		for range got["m"].(map[string]any) {
		}
	}
}

func TestQueryResultMatchesFilter(t *testing.T) {
	// A query's results are the documents that matched its filter, as they
	// were when they matched. An Update before the caller reads them must not
	// turn a result into a document that fails the filter.
	ctx := context.Background()
	dc, err := newCollection(drivertest.KeyField, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer closeWithErrorCheck(t, coll)
	if err := coll.Put(ctx, docmap{drivertest.KeyField: "k", "n": 1}); err != nil {
		t.Fatal(err)
	}
	iter := coll.Query().Where("n", "=", 1).Get(ctx)
	defer iter.Stop()
	if err := coll.Update(ctx, docmap{drivertest.KeyField: "k"}, docstore.Mods{"n": 2}); err != nil {
		t.Fatal(err)
	}
	got := docmap{}
	if err := iter.Next(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got["n"] != int64(1) {
		t.Errorf("query for n = 1 returned n = %v", got["n"])
	}
}

func TestQueryNaN(t *testing.T) {
	// NaN is not less than, equal to or greater than any number, so a
	// document whose field is NaN matches no comparison on that field.
	ctx := context.Background()
	dc, err := newCollection(drivertest.KeyField, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer closeWithErrorCheck(t, coll)
	for _, doc := range []docmap{
		{drivertest.KeyField: "nan", "x": math.NaN()},
		{drivertest.KeyField: "three", "x": 3.0},
	} {
		if err := coll.Put(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []*docstore.Query{
		coll.Query().Where("x", ">", 1),
		coll.Query().Where("x", "<", 5.0),
	} {
		iter := q.Get(ctx)
		var got []string
		for {
			doc := docmap{}
			err := iter.Next(ctx, doc)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, doc[drivertest.KeyField].(string))
		}
		iter.Stop()
		if want := []string{"three"}; !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	// Sorting on a field that holds NaN returns every document.
	iter := coll.Query().OrderBy("x", docstore.Ascending).Get(ctx)
	n := 0
	for {
		err := iter.Next(ctx, docmap{})
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	iter.Stop()
	if n != 2 {
		t.Errorf("OrderBy x: got %d documents, want 2", n)
	}
	// A NaN filter value matches nothing.
	iter = coll.Query().Where("x", "<", math.NaN()).Get(ctx)
	defer iter.Stop()
	if err := iter.Next(ctx, docmap{}); err != io.EOF {
		t.Errorf("x < NaN: got %v, want io.EOF", err)
	}
}
