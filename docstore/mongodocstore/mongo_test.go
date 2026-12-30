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

package mongodocstore

// To run these tests against a real MongoDB server, first run ./localmongo.sh.
// Then wait a few seconds for the server to be ready.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"gocloud.dev/docstore"
	"gocloud.dev/docstore/driver"
	"gocloud.dev/docstore/drivertest"
	"gocloud.dev/gcerrors"
	"gocloud.dev/internal/gcerr"
	"gocloud.dev/internal/testing/setup"
)

const (
	serverURIV3     = "mongodb://localhost:27020"
	serverURIV4     = "mongodb://localhost:27017/?directConnection=true"
	dbName          = "docstore-test"
	collectionName1 = "docstore-test-1"
	collectionName2 = "docstore-test-2"
	collectionName3 = "docstore-test-3"
)

type harness struct {
	db               *mongo.Database
	atomicWritesKind drivertest.AtomicWritesSupportKind
}

func (h *harness) MakeCollection(ctx context.Context, kind drivertest.CollectionKind) (driver.Collection, error) {
	var coll *collection
	var err error
	switch kind {
	case drivertest.SingleKey:
		coll, err = newCollection(h.db.Collection(collectionName1), drivertest.KeyField, nil, nil)
	case drivertest.TwoKey:
		coll, err = newCollection(h.db.Collection(collectionName2), "", drivertest.HighScoreKey, nil)
	case drivertest.AltRev:
		coll, err = newCollection(h.db.Collection(collectionName1), drivertest.KeyField, nil,
			&Options{RevisionField: drivertest.AlternateRevisionField})
	case drivertest.NoRev:
		coll, err = newCollection(h.db.Collection(collectionName1), drivertest.KeyField, nil,
			&Options{NoWriteQueryUpdateRevisions: true})
	default:
		panic("bad kind")
	}
	if err != nil {
		return nil, err
	}
	// It seems that the client doesn't actually connect until the first RPC. So
	// time out quickly if there's a problem.
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := coll.coll.Drop(tctx); err != nil {
		return nil, err
	}
	return coll, nil
}

func (h *harness) AtomicWritesKind() drivertest.AtomicWritesSupportKind {
	return h.atomicWritesKind
}

func (*harness) BeforeDoTypes() []interface{} {
	return []interface{}{
		[]mongo.WriteModel{},
		&options.FindOptions{},
	}
}

func (*harness) BeforeQueryTypes() []interface{} {
	return []interface{}{&options.FindOptions{}, bson.D{}}
}

func (*harness) RevisionsEqual(rev1, rev2 interface{}) bool {
	return rev1 == rev2
}

func (*harness) Close() {}

type codecTester struct{}

func (codecTester) UnsupportedTypes() []drivertest.UnsupportedType {
	return []drivertest.UnsupportedType{drivertest.NanosecondTimes}
}

func (codecTester) DocstoreEncode(x interface{}) (interface{}, error) {
	m, err := encodeDoc(drivertest.MustDocument(x), true)
	if err != nil {
		return nil, err
	}
	return bson.Marshal(m)
}

func (codecTester) DocstoreDecode(value, dest interface{}) error {
	var m map[string]interface{}
	if err := bson.Unmarshal(value.([]byte), &m); err != nil {
		return err
	}
	return decodeDoc(m, drivertest.MustDocument(dest), mongoIDField, true)
}

func (codecTester) NativeEncode(x interface{}) (interface{}, error) {
	return bson.Marshal(x)
}

func (codecTester) NativeDecode(value, dest interface{}) error {
	return bson.Unmarshal(value.([]byte), dest)
}

type verifyAs struct{}

func (verifyAs) Name() string {
	return "verify As"
}

func (verifyAs) CollectionCheck(coll *docstore.Collection) error {
	var mc *mongo.Collection
	if !coll.As(&mc) {
		return errors.New("Collection.As failed")
	}
	return nil
}

func (verifyAs) QueryCheck(it *docstore.DocumentIterator) error {
	var c *mongo.Cursor
	if !it.As(&c) {
		return errors.New("DocumentIterator.As failed")
	}
	return nil
}

func (verifyAs) ErrorCheck(c *docstore.Collection, err error) error {
	var cmderr mongo.CommandError
	var bwerr mongo.BulkWriteError
	var bwexc mongo.BulkWriteException
	if !c.ErrorAs(err, &cmderr) && !c.ErrorAs(err, &bwerr) && !c.ErrorAs(err, &bwexc) {
		if e, ok := err.(*gcerr.Error); ok {
			err = e.Unwrap()[0]
		}
		return fmt.Errorf("Collection.ErrorAs failed, got %T", err)
	}
	return nil
}

func TestConformance(t *testing.T) {
	// mongo 3 doesn't support atomic writes
	t.Run("V3", func(t *testing.T) { testConformance(t, serverURIV3, drivertest.NoSupport) })
	t.Run("V4", func(t *testing.T) { testConformance(t, serverURIV4, drivertest.MultiplePartitions) })
}

func testConformance(t *testing.T, serverURI string, atomicWritesKind drivertest.AtomicWritesSupportKind) {
	client := newTestClient(t, serverURI)
	defer client.Disconnect(context.Background())

	newHarness := func(context.Context, *testing.T) (drivertest.Harness, error) {
		return &harness{client.Database(dbName), atomicWritesKind}, nil
	}
	drivertest.RunConformanceTests(t, newHarness, codecTester{}, []drivertest.AsTest{verifyAs{}})
}

func newTestClient(t *testing.T, serverURI string) *mongo.Client {
	if !setup.HasDockerTestEnvironment() {
		t.Skip("Skipping Mongo tests since the Mongo server is not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client, err := Dial(ctx, serverURI)
	if err != nil {
		t.Fatalf("dialing to %s: %v", serverURI, err)
	}
	if err := client.Ping(ctx, nil); err != nil {
		t.Fatalf("connecting to %s: %v", serverURI, err)
	}
	return client
}

func BenchmarkConformance(b *testing.B) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Only run benchmark once (against MongoDB v4).
	client, err := Dial(ctx, serverURIV4)
	if err != nil {
		b.Fatalf("dialing to %s: %v", serverURIV4, err)
	}
	if err := client.Ping(ctx, nil); err != nil {
		b.Fatalf("connecting to %s: %v", serverURIV4, err)
	}
	defer func() { client.Disconnect(context.Background()) }()

	db := client.Database(dbName)
	coll, err := newCollection(db.Collection(collectionName3), drivertest.KeyField, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	drivertest.RunBenchmarks(b, docstore.NewCollection(coll))
}

// Mongo-specific tests.

// Testing the driver lower all fields in lowercaseFields mode to match the
// behavior of the official Go MongoDB client library.
func TestLowercaseFields(t *testing.T) {
	// Verify that the LowercaseFields option works in all cases.
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	ctx := context.Background()
	client := newTestClient(t, serverURIV4)
	defer func() { client.Disconnect(ctx) }()
	db := client.Database(dbName)
	dc, err := newCollection(db.Collection("lowercase-fields"), "id", nil, &Options{LowercaseFields: true})
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer coll.Close()
	defer drivertest.ClearCollection(t, coll)

	type S struct {
		ID, F, G         int
		DocstoreRevision interface{}
	}

	// driver.Document.GetField is case-insensitive on structs.
	doc := drivertest.MustDocument(&S{ID: 1, DocstoreRevision: 1})
	for _, f := range []string{"ID", "Id", "id", "DocstoreRevision", "docstorerevision"} {
		got, err := doc.GetField(f)
		if err != nil {
			t.Errorf("%s: %v", f, err)
		}
		if got != 1 {
			t.Errorf("got %q, want 1", got)
		}
	}

	check := func(got, want interface{}) {
		t.Helper()
		if !cmp.Equal(got, want) {
			t.Errorf("\ngot  %+v\nwant %+v", got, want)
		}
	}

	sdoc := &S{ID: 1, F: 2, G: 3}
	must(coll.Put(ctx, sdoc))
	if sdoc.DocstoreRevision == nil {
		t.Fatal("revision is nil")
	}

	// Get with a struct.
	got := S{ID: 1}
	must(coll.Get(ctx, &got))
	check(got, S{ID: 1, F: 2, G: 3, DocstoreRevision: sdoc.DocstoreRevision})

	// Get with map.
	got2 := map[string]interface{}{"id": 1}
	must(coll.Get(ctx, got2))
	check(got2, map[string]interface{}{
		"id": int64(1), "f": int64(2), "g": int64(3),
		"docstorerevision": sdoc.DocstoreRevision,
	})

	// Field paths in Get.
	got3 := S{ID: 1}
	must(coll.Get(ctx, &got3, "G"))
	check(got3, S{ID: 1, F: 0, G: 3, DocstoreRevision: sdoc.DocstoreRevision})

	// Field paths in Update.
	got4 := map[string]interface{}{"id": 1}
	udoc := &S{ID: 1}
	must(coll.Actions().Update(udoc, docstore.Mods{"F": 4}).Get(got4).Do(ctx))
	check(got4, map[string]interface{}{
		"id": int64(1), "f": int64(4), "g": int64(3),
		"docstorerevision": udoc.DocstoreRevision,
	})

	// Query filters.
	var got5 S
	must(coll.Query().Where("ID", "=", 1).Where("G", ">", 2).Get(ctx).Next(ctx, &got5))
	check(got5, S{ID: 1, F: 4, G: 3, DocstoreRevision: udoc.DocstoreRevision})

	// Query orders.
	sdoc2 := &S{ID: 2, F: 5, G: 6}
	must(coll.Put(ctx, sdoc2))
	var got6 S
	must(coll.Query().OrderBy("G", docstore.Descending).Get(ctx).Next(ctx, &got6))
	check(got6, *sdoc2)

	// List queries
	// select F from coll WHERE G IN (50, 51) ORDER BY G DESC
	// test that F is 99
	sdoc3 := &S{ID: 3, F: 99, G: 50}
	sdoc4 := &S{ID: 4, F: 99, G: 51}
	must(coll.Put(ctx, sdoc3))
	must(coll.Put(ctx, sdoc4))
	var got7, got8 S
	iter := coll.Query().Where("G", "in", []int{50, 51}).OrderBy("G", docstore.Descending).Get(ctx)
	must(iter.Next(ctx, &got7))
	must(iter.Next(ctx, &got8))
	check(got7, *sdoc4)
	check(got8, *sdoc3)

	// same query with not-in, expect to get sdoc2 back even though G is higher for sdoc3 and sdoc4
	var got9 S
	must(coll.Query().Where("G", "not-in", []int{50, 51}).OrderBy("G", docstore.Descending).Get(ctx).Next(ctx, &got9))
	check(got9, *sdoc2)
}

func TestOrderByIDField(t *testing.T) {
	// The ID field is stored as "_id", so sorting by it must use that name.
	// BeforeQuery stops each query before it is sent, so no server is needed.
	ctx := context.Background()
	client, err := Dial(ctx, "mongodb://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Disconnect(ctx) }()
	mcoll := client.Database(dbName).Collection("order-by-id")

	for _, test := range []struct {
		name    string
		idField string
		opts    *Options
		orderBy string
		want    string
	}{
		{"ID field", "ID", nil, "ID", mongoIDField},
		{"lower-cased ID field", "ID", &Options{LowercaseFields: true}, "ID", mongoIDField},
		{"default ID field", "", nil, mongoIDField, mongoIDField},
		{"other field", "ID", nil, "Val", "Val"},
	} {
		t.Run(test.name, func(t *testing.T) {
			coll, err := OpenCollection(mcoll, test.idField, test.opts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = coll.Close() }()

			var got interface{}
			iter := coll.Query().OrderBy(test.orderBy, docstore.Descending).BeforeQuery(func(as func(interface{}) bool) error {
				var o *options.FindOptions
				if as(&o) {
					got = o.Sort
				}
				return errors.New("don't send the query")
			}).Get(ctx)
			defer iter.Stop()
			if diff := cmp.Diff(got, bson.D{{Key: test.want, Value: -1}}); diff != "" {
				t.Errorf("Sort (-got, +want):\n%s", diff)
			}
		})
	}
}

func TestComparableKey(t *testing.T) {
	type myBytes []byte
	for _, test := range []struct {
		in      interface{}
		want    interface{}
		wantErr bool
	}{
		{in: nil, want: nil},
		{in: "k1", want: "k1"},
		{in: int64(1), want: int64(1)},
		{in: []byte("k1"), want: bytesKey("k1")},
		{in: myBytes("k1"), want: bytesKey("k1")},
		{in: []byte{}, want: nil},
		{in: map[string]interface{}{}, want: nil},
		{in: net.IPv4(1, 2, 3, 4), want: "1.2.3.4"}, // TextMarshaler, encoded as a string
		{in: binID{1, 2, 3, 4}, want: binID{1, 2, 3, 4}},
		{in: map[string]interface{}{"a": 1}, wantErr: true},
		{in: []int{1}, wantErr: true},
	} {
		got, err := comparableKey(test.in)
		if (err != nil) != test.wantErr {
			t.Errorf("%v: got error %v, want error %t", test.in, err, test.wantErr)
			continue
		}
		if err != nil {
			if gcerrors.Code(err) != gcerrors.InvalidArgument {
				t.Errorf("%v: got code %v, want InvalidArgument", test.in, gcerrors.Code(err))
			}
			continue
		}
		if got != test.want {
			t.Errorf("%v: got %#v, want %#v", test.in, got, test.want)
		}
	}
	if bytesKey("k1") == interface{}("k1") {
		t.Error("bytesKey equals a string key")
	}
	enc, err := encodeKey(bytesKey("k1"))
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := enc.([]byte); !ok || string(b) != "k1" {
		t.Errorf("encodeKey(bytesKey) = %#v, want []byte(\"k1\")", enc)
	}
}

// binID is an ID type that is stored as binary through MarshalBinary.
type binID [4]byte

func (b binID) MarshalBinary() ([]byte, error) { return b[:], nil }

func (b *binID) UnmarshalBinary(data []byte) error {
	if len(data) != len(b) {
		return fmt.Errorf("binID: got %d bytes, want %d", len(data), len(b))
	}
	copy(b[:], data)
	return nil
}

func TestBytesID(t *testing.T) {
	// A []byte ID is stored as BSON binary, which MongoDB allows as an _id.
	ctx := context.Background()
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(ctx) }()
	mcoll := client.Database(dbName).Collection("bytes-id")

	type S struct {
		ID               []byte
		Val              int
		DocstoreRevision interface{}
	}
	idFunc := func(doc docstore.Document) interface{} {
		if m, ok := doc.(map[string]interface{}); ok {
			return m["ID"]
		}
		return doc.(*S).ID
	}
	for _, mode := range []string{"idField", "idFunc"} {
		t.Run(mode, func(t *testing.T) {
			var dc *collection
			var err error
			if mode == "idField" {
				dc, err = newCollection(mcoll, "ID", nil, nil)
			} else {
				dc, err = newCollection(mcoll, "", idFunc, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			coll := docstore.NewCollection(dc)
			defer func() { _ = coll.Close() }()
			drivertest.ClearCollection(t, coll)
			defer drivertest.ClearCollection(t, coll)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}

			must(coll.Put(ctx, &S{ID: []byte("k1"), Val: 1}))
			must(coll.Put(ctx, &S{ID: []byte("k2"), Val: 2}))
			must(coll.Create(ctx, &S{ID: []byte("k3"), Val: 3}))
			if err := coll.Create(ctx, &S{ID: []byte("k3")}); gcerrors.Code(err) != gcerrors.AlreadyExists {
				t.Errorf("second Create: got %v, want AlreadyExists", err)
			}

			// Stored as binary, not as a string.
			if err := mcoll.FindOne(ctx, bson.M{mongoIDField: primitive.Binary{Data: []byte("k1")}}).Err(); err != nil {
				t.Errorf("binary _id not found: %v", err)
			}
			if err := mcoll.FindOne(ctx, bson.M{mongoIDField: "k1"}).Err(); err == nil {
				t.Error("_id was stored as a string")
			}

			// Several Gets in one call are matched to the right documents.
			g1, g2 := &S{ID: []byte("k1")}, &S{ID: []byte("k2")}
			must(coll.Actions().Get(g1).Get(g2).Do(ctx))
			if g1.Val != 1 || g2.Val != 2 {
				t.Errorf("got Val %d, %d, want 1, 2", g1.Val, g2.Val)
			}

			// A string ID with the same bytes is a different document.
			must(coll.Put(ctx, map[string]interface{}{"ID": "k1", "Val": 10}))
			gs, gb := map[string]interface{}{"ID": "k1"}, map[string]interface{}{"ID": []byte("k1")}
			must(coll.Actions().Get(gs).Get(gb).Do(ctx))
			if gs["Val"] != int64(10) || gb["Val"] != int64(1) {
				t.Errorf("string ID got Val %v, binary ID got Val %v, want 10, 1", gs["Val"], gb["Val"])
			}
			must(coll.Delete(ctx, map[string]interface{}{"ID": "k1"}))

			must(coll.Update(ctx, &S{ID: []byte("k1")}, docstore.Mods{"Val": 5}))
			got := &S{ID: []byte("k1")}
			must(coll.Get(ctx, got))
			if got.Val != 5 {
				t.Errorf("after Update got Val %d, want 5", got.Val)
			}

			// A document read by a query can be written back.
			var q S
			must(coll.Query().Where("Val", "=", 2).Get(ctx).Next(ctx, &q))
			if string(q.ID) != "k2" {
				t.Fatalf("query got ID %q, want k2", q.ID)
			}
			must(coll.Delete(ctx, &q))
			if err := coll.Get(ctx, &S{ID: []byte("k2")}); gcerrors.Code(err) != gcerrors.NotFound {
				t.Errorf("Get after Delete: got %v, want NotFound", err)
			}
		})
	}

	t.Run("marshalers", func(t *testing.T) {
		// IDs whose types have their own encoding keep it.
		type B struct {
			ID  binID
			Val int
		}
		type T struct {
			ID  net.IP
			Val int
		}
		dc, err := newCollection(mcoll, "ID", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coll := docstore.NewCollection(dc)
		defer func() { _ = coll.Close() }()
		drivertest.ClearCollection(t, coll)
		defer drivertest.ClearCollection(t, coll)

		if err := coll.Put(ctx, &B{ID: binID{1, 2, 3, 4}, Val: 1}); err != nil {
			t.Fatal(err)
		}
		gotB := &B{ID: binID{1, 2, 3, 4}}
		if err := coll.Get(ctx, gotB); err != nil || gotB.Val != 1 {
			t.Errorf("binID Get: got Val %d, err %v, want 1, nil", gotB.Val, err)
		}

		ip := net.IPv4(1, 2, 3, 4)
		if err := coll.Put(ctx, &T{ID: ip, Val: 2}); err != nil {
			t.Fatal(err)
		}
		if err := mcoll.FindOne(ctx, bson.M{mongoIDField: "1.2.3.4"}).Err(); err != nil {
			t.Errorf("net.IP _id not stored as text: %v", err)
		}
		var q T
		if err := coll.Query().Where("Val", "=", 2).Get(ctx).Next(ctx, &q); err != nil || !q.ID.Equal(ip) {
			t.Errorf("net.IP query: got %v, err %v", q.ID, err)
		}
		gotT := &T{ID: ip}
		if err := coll.Get(ctx, gotT); err != nil || gotT.Val != 2 {
			t.Errorf("net.IP Get: got Val %d, err %v, want 2, nil", gotT.Val, err)
		}
	})
}
