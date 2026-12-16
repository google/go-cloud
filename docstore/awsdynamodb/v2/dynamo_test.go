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

package awsdynamodb

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	dyn "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dyn2Types "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"gocloud.dev/docstore"
	"gocloud.dev/docstore/driver"
	"gocloud.dev/docstore/drivertest"
	"gocloud.dev/gcerrors"
	"gocloud.dev/internal/testing/setup"
)

// To create the tables and indexes needed for these tests, run create_tables.sh in
// this directory.
//
// The docstore-test-2 table is set up to work with queries on the drivertest.HighScore
// struct like so:
//   table:        "Game" partition key, "Player" sort key
//   local index:  "Game" partition key, "Score" sort key
//   global index: "Player" partition key, "Time" sort key
// The conformance test queries should exercise all of these.
//
// The docstore-test-3 table is used for running benchmarks only. To eliminate
// the effect of dynamo auto-scaling, run:
// aws dynamodb update-table --table-name docstore-test-3 \
//   --provisioned-throughput ReadCapacityUnits=1000,WriteCapacityUnits=1000
// Don't forget to change it back when done benchmarking.

const (
	region          = "us-east-2"
	collectionName1 = "docstore-test-1"
	collectionName2 = "docstore-test-2"
	collectionName3 = "docstore-test-3" // for benchmark
)

type harness struct {
	sess   aws.Config
	closer func()
}

func (h *harness) AtomicWritesKind() drivertest.AtomicWritesSupportKind {
	return drivertest.MultiplePartitions
}

func newHarness(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
	t.Helper()

	// Many POST requests for DynamoDB are JSON maps, and they come in randomized
	// key order, so strict matching doesn't work. We disable it and count on ordering
	// and header matching.
	scrubBody := true
	sess, _, done, state := setup.NewAWSv2Config(ctx, t, region, scrubBody)
	drivertest.MakeUniqueStringDeterministicForTesting(state)
	return &harness{sess: sess, closer: done}, nil
}

func (*harness) BeforeDoTypes() []any {
	return []any{
		&dyn.BatchGetItemInput{}, &dyn.TransactWriteItemsInput{},
		&dyn.PutItemInput{}, &dyn.DeleteItemInput{}, &dyn.UpdateItemInput{},
	}
}

func (*harness) BeforeQueryTypes() []any {
	return []any{&dyn.QueryInput{}, &dyn.ScanInput{}}
}

func (*harness) RevisionsEqual(rev1, rev2 any) bool {
	return rev1 == rev2
}

func (h *harness) Close() {
	h.closer()
}

func (h *harness) MakeCollection(_ context.Context, kind drivertest.CollectionKind) (driver.Collection, error) {
	switch kind {
	case drivertest.SingleKey, drivertest.NoRev:
		return newCollection(dyn.NewFromConfig(h.sess), collectionName1, drivertest.KeyField, "", &Options{
			AllowScans:     true,
			ConsistentRead: true,
		})
	case drivertest.TwoKey:
		// For query test we don't use strong consistency mode since some tests are
		// running on global secondary index and it doesn't support ConsistentRead.
		return newCollection(dyn.NewFromConfig(h.sess), collectionName2, "Game", "Player", &Options{
			AllowScans:       true,
			RunQueryFallback: InMemorySortFallback(func() any { return new(drivertest.HighScore) }),
		})
	case drivertest.AltRev:
		return newCollection(dyn.NewFromConfig(h.sess), collectionName1, drivertest.KeyField, "",
			&Options{
				AllowScans:     true,
				RevisionField:  drivertest.AlternateRevisionField,
				ConsistentRead: true,
			})
	default:
		panic("bad kind")
	}
}

type verifyAs struct{}

func (verifyAs) Name() string {
	return "verify As"
}

func (verifyAs) CollectionCheck(coll *docstore.Collection) error {
	var db *dyn.Client
	if !coll.As(&db) {
		return errors.New("Collection.As failed")
	}
	return nil
}

func (verifyAs) QueryCheck(it *docstore.DocumentIterator) error {
	var so *dyn.ScanOutput
	var qo *dyn.QueryOutput
	if !it.As(&so) && !it.As(&qo) {
		return errors.New("DocumentIterator.As failed")
	}
	return nil
}

func (v verifyAs) ErrorCheck(k *docstore.Collection, err error) error {
	var e smithy.OperationError
	if !k.ErrorAs(err, &e) {
		return errors.New("Collection.ErrorAs failed")
	}
	return nil
}

func TestConformance(t *testing.T) {
	// Note: when running -record repeatedly in a short time period, change the argument
	// in the call below to generate unique transaction tokens.
	drivertest.MakeUniqueStringDeterministicForTesting(1)
	drivertest.RunConformanceTests(t, newHarness, &codecTester{}, []drivertest.AsTest{verifyAs{}})
}

func BenchmarkConformance(b *testing.B) {
	cfg, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(region))
	if err != nil {
		b.Fatal("Error loading AWS config for benchmark: ", err)
	}
	coll, err := newCollection(dyn.NewFromConfig(cfg), collectionName3, drivertest.KeyField, "", &Options{AllowScans: true})
	if err != nil {
		b.Fatal(err)
	}
	drivertest.RunBenchmarks(b, docstore.NewCollection(coll))
}

// awsdynamodb-specific tests.

func TestQueryErrors(t *testing.T) {
	// Verify that bad queries return the right errors.
	ctx := context.Background()
	h, err := newHarness(ctx, t)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	dc, err := h.MakeCollection(ctx, drivertest.TwoKey)
	if err != nil {
		t.Fatal(err)
	}
	coll := docstore.NewCollection(dc)
	defer func() {
		if err := coll.Close(); err != nil {
			t.Errorf("failed to Close: %v", err)
		}
	}()

	// Here we are comparing a key field with the wrong type. DynamoDB cares about this
	// because even though it's a document store and hence schemaless, the key fields
	// do have a schema (that is, they have known, fixed types).
	iter := coll.Query().Where("Game", "=", 1).Get(ctx)
	defer iter.Stop()
	err = iter.Next(ctx, &h)
	if c := gcerrors.Code(err); c != gcerrors.InvalidArgument {
		t.Errorf("got %v (code %s, type %T), want InvalidArgument", err, c, err)
	}
}

func TestUpdateEncodesLikePut(t *testing.T) {
	type inner struct {
		Foo  string `docstore:"foo"`
		Skip string `docstore:"-"`
	}
	type doc struct {
		ID string `docstore:"id"`
		S  inner
		M  map[string]inner
		L  []inner
		E  string
	}
	in := doc{
		ID: "a",
		S:  inner{Foo: "x", Skip: "y"},
		M:  map[string]inner{"k": {Foo: "x"}},
		L:  []inner{{Foo: "x"}},
		E:  "",
	}
	c := &collection{table: "t", partitionKey: "id", opts: &Options{}}
	put, err := c.newPut(&driver.Action{Kind: driver.Put, Doc: drivertest.MustDocument(&in)}, &driver.RunActionsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	putItem := put.writeItem.Put.Item

	// Update each field in turn; each must be written exactly as Put writes it.
	updItem := map[string]dyn2Types.AttributeValue{"id": putItem["id"]}
	for _, f := range []string{"S", "M", "L", "E"} {
		v := reflect.ValueOf(in).FieldByName(f).Interface()
		a := &driver.Action{
			Kind: driver.Update,
			Doc:  drivertest.MustDocument(map[string]any{"id": "a"}),
			Mods: []driver.Mod{{FieldPath: []string{f}, Value: v}},
		}
		op, err := c.newUpdate(a, &driver.RunActionsOptions{})
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		vals := op.writeItem.Update.ExpressionAttributeValues
		if len(vals) != 1 {
			t.Fatalf("%s: got %d values, want 1", f, len(vals))
		}
		for _, got := range vals {
			if !reflect.DeepEqual(got, putItem[f]) {
				t.Errorf("%s: Update wrote %#v, Put writes %#v", f, got, putItem[f])
			}
			updItem[f] = got
		}
	}

	// A document written by Update must read back.
	var got doc
	if err := decodeDoc(&dyn2Types.AttributeValueMemberM{Value: updItem}, drivertest.MustDocument(&got)); err != nil {
		t.Fatalf("reading back updated document: %v", err)
	}
	want := in
	want.S.Skip = ""
	if !reflect.DeepEqual(got, want) {
		t.Errorf("read back %+v, want %+v", got, want)
	}
}
