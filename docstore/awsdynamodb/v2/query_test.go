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
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	dyn "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dyn2Types "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"gocloud.dev/docstore/driver"
	"gocloud.dev/docstore/drivertest"
)

func TestPlanQuery(t *testing.T) {
	c := &collection{
		table:        "T",
		partitionKey: "tableP",
		description:  &dyn2Types.TableDescription{},
		opts:         &Options{AllowScans: true, RevisionField: "rev"},
	}

	// Build an ExpressionAttributeNames map with the given names.
	eans := func(names ...string) map[string]string {
		m := map[string]string{}
		for i, n := range names {
			m[fmt.Sprintf("#%d", i)] = n
		}
		return m
	}

	// Build an ExpressionAttributeValues map. Filter values are always the number 1
	// and the keys are always :0, :1, ..., so we only need to know how many entries.
	eavs := func(n int) map[string]dyn2Types.AttributeValue {
		if n == 0 {
			return nil
		}
		one := &dyn2Types.AttributeValueMemberN{Value: "1"}
		m := map[string]dyn2Types.AttributeValue{}
		for i := range n {
			m[fmt.Sprintf(":%d", i)] = one
		}
		return m
	}

	// Ignores the ConsistentRead field from both QueryInput and ScanInput.
	opts := []cmp.Option{
		cmpopts.IgnoreFields(dyn.ScanInput{}, "ConsistentRead"),
		cmpopts.IgnoreFields(dyn.QueryInput{}, "ConsistentRead"),
		cmpopts.IgnoreUnexported(dyn.ScanInput{}),
		cmpopts.IgnoreUnexported(dyn.QueryInput{}),
		compareIgnoreAttributeUnexported,
	}

	for _, test := range []struct {
		desc string
		// In all cases, the table has a partition key called "tableP".
		tableSortKey            string   // if non-empty, the table sort key
		localIndexSortKey       string   // if non-empty, there is a local index with this sort key
		localIndexFields        []string // the fields projected into the local index
		globalIndexPartitionKey string   // if non-empty, there is a global index with this partition key
		globalIndexSortKey      string   // if non-empty, the global index  has this sort key
		globalIndexFields       []string // the fields projected into the global index
		query                   *driver.Query
		want                    any // either a ScanInput or a QueryInput
		wantPlan                string
	}{
		{
			desc: "empty query",
			// A query with no filters requires a scan.
			query:    &driver.Query{},
			want:     &dyn.ScanInput{TableName: &c.table},
			wantPlan: "Scan",
		},
		{
			desc: "equality filter on table partition field",
			// A filter that compares the table's partition key for equality is the minimum
			// requirement for querying the table.
			query: &driver.Query{Filters: []driver.Filter{driver.NewFilter([]string{"tableP"}, "=", 1)}},
			want: &dyn.QueryInput{
				KeyConditionExpression:    aws.String("#0 = :0"),
				ExpressionAttributeNames:  eans("tableP"),
				ExpressionAttributeValues: eavs(1),
			},
			wantPlan: "Table",
		},
		{
			desc: "equality filter on table partition field (sort key)",
			// Same as above, but the table has a sort key; shouldn't make a difference.
			tableSortKey: "tableS",
			query:        &driver.Query{Filters: []driver.Filter{driver.NewFilter([]string{"tableP"}, "=", 1)}},
			want: &dyn.QueryInput{
				KeyConditionExpression:    aws.String("#0 = :0"),
				ExpressionAttributeNames:  eans("tableP"),
				ExpressionAttributeValues: eavs(1),
			},
			wantPlan: "Table",
		},
		{
			desc: "equality filter on other field",
			// This query has an equality filter, but not on the table's partition key.
			// Since there are no matching indexes, we must scan.
			query: &driver.Query{Filters: []driver.Filter{driver.NewFilter([]string{"other"}, "=", 1)}},
			want: &dyn.ScanInput{
				FilterExpression:          aws.String("#0 = :0"),
				ExpressionAttributeNames:  eans("other"),
				ExpressionAttributeValues: eavs(1),
			},
			wantPlan: "Scan",
		},
		{
			desc: "non-equality filter on table partition field",
			// If the query doesn't have an equality filter on the partition key, and there
			// are no indexes, we must scan. The filter becomes a FilterExpression, evaluated
			// on the backend.
			query: &driver.Query{Filters: []driver.Filter{driver.NewFilter([]string{"tableP"}, ">", 1)}},
			want: &dyn.ScanInput{
				FilterExpression:          aws.String("#0 > :0"),
				ExpressionAttributeNames:  eans("tableP"),
				ExpressionAttributeValues: eavs(1),
			},
			wantPlan: "Scan",
		},
		{
			desc: "equality filter on partition, filter on other",
			// The equality filter on the table's partition key lets us query the table.
			// The other filter is used in the filter expression.
			query: &driver.Query{Filters: []driver.Filter{
				driver.NewFilter([]string{"tableP"}, "=", 1),
				driver.NewFilter([]string{"other"}, "<=", 1),
			}},
			want: &dyn.QueryInput{
				KeyConditionExpression:    aws.String("#1 = :1"),
				FilterExpression:          aws.String("#0 <= :0"),
				ExpressionAttributeNames:  eans("other", "tableP"),
				ExpressionAttributeValues: eavs(2),
			},
			wantPlan: "Table",
		},
		{
			desc: "equality filter on partition, filter on sort",
			// If the table has a sort key and the query has a filter on it as well
			// as an equality filter on the table's partition key, we can query the
			// table.
			tableSortKey: "tableS",
			query: &driver.Query{Filters: []driver.Filter{
				driver.NewFilter([]string{"tableP"}, "=", 1),
				driver.NewFilter([]string{"tableS"}, "<=", 1),
			}},
			want: &dyn.QueryInput{
				KeyConditionExpression:    aws.String("(#0 = :0) AND (#1 <= :1)"),
				ExpressionAttributeNames:  eans("tableP", "tableS"),
				ExpressionAttributeValues: eavs(2),
			},
			wantPlan: "Table",
		},
		{
			desc: "equality filter on table partition, filter on local index sort",
			// The equality filter on the table's partition key allows us to query
			// the table, but there is a better choice: a local index with a sort key
			// that is mentioned in the query.
			localIndexSortKey: "localS",
			query: &driver.Query{Filters: []driver.Filter{
				driver.NewFilter([]string{"tableP"}, "=", 1),
				driver.NewFilter([]string{"localS"}, "<=", 1),
			}},
			want: &dyn.QueryInput{
				IndexName:                aws.String("local"),
				KeyConditionExpression:   aws.String("(#0 = :0) AND (#1 <= :1)"),
				ExpressionAttributeNames: eans("tableP", "localS"),
			},
			wantPlan: `Index: "local"`,
		},
		{
			desc: "equality filter on table partition, filter on local index sort, bad projection",
			// The equality filter on the table's partition key allows us to query
			// the table. There seems to be a better choice: a local index with a sort key
			// that is mentioned in the query. But the query wants the entire document,
			// and the local index only has some fields.
			localIndexSortKey: "localS",
			localIndexFields:  []string{}, // keys only
			query: &driver.Query{Filters: []driver.Filter{
				driver.NewFilter([]string{"tableP"}, "=", 1),
				driver.NewFilter([]string{"localS"}, "<=", 1),
			}},
			want: &dyn.QueryInput{
				KeyConditionExpression:   aws.String("#1 = :1"),
				FilterExpression:         aws.String("#0 <= :0"),
				ExpressionAttributeNames: eans("localS", "tableP"),
			},
			wantPlan: "Table",
		},
		{
			desc: "equality filter on table partition, filter on local index sort, good projection",
			// Same as above, but now the query no longer asks for all fields, so
			// we will only read the requested fields from the table.
			localIndexSortKey: "localS",
			localIndexFields:  []string{}, // keys only
			query: &driver.Query{
				FieldPaths: [][]string{{"tableP"}, {"localS"}},
				Filters: []driver.Filter{
					driver.NewFilter([]string{"tableP"}, "=", 1),
					driver.NewFilter([]string{"localS"}, "<=", 1),
				},
			},
			want: &dyn.QueryInput{
				IndexName:                 aws.String("local"),
				KeyConditionExpression:    aws.String("(#0 = :0) AND (#1 <= :1)"),
				ExpressionAttributeNames:  eans("tableP", "localS"),
				ExpressionAttributeValues: eavs(2),
				ProjectionExpression:      aws.String("#0, #1"),
			},
			wantPlan: `Index: "local"`,
		},
		{
			desc: "equality filter on table partition, filters on local index and table sort",
			// Given the choice of querying the table or a local index, prefer the table.
			tableSortKey:      "tableS",
			localIndexSortKey: "localS",
			query: &driver.Query{Filters: []driver.Filter{
				driver.NewFilter([]string{"tableP"}, "=", 1),
				driver.NewFilter([]string{"localS"}, "<=", 1),
				driver.NewFilter([]string{"tableS"}, ">", 1),
			}},
			want: &dyn.QueryInput{
				IndexName:                nil,
				KeyConditionExpression:   aws.String("(#1 = :1) AND (#2 > :2)"),
				FilterExpression:         aws.String("#0 <= :0"),
				ExpressionAttributeNames: eans("localS", "tableP", "tableS"),
			},
			wantPlan: "Table",
		},
		{
			desc: "equality filter on other field with index",
			// The query is the same as in "equality filter on other field," but now there
			// is a global index with that field as partition key, so we can query it.
			globalIndexPartitionKey: "other",
			query:                   &driver.Query{Filters: []driver.Filter{driver.NewFilter([]string{"other"}, "=", 1)}},
			want: &dyn.QueryInput{
				IndexName:                aws.String("global"),
				KeyConditionExpression:   aws.String("#0 = :0"),
				ExpressionAttributeNames: eans("other"),
			},
			wantPlan: `Index: "global"`,
		},
		{
			desc: "equality filter on table partition, filter on global index sort",
			// The equality filter on the table's partition key allows us to query
			// the table, but there is a better choice: a global index with the same
			// partition key and a sort key that is mentioned in the query.
			// (In these tests, the global index has all the fields of the table by default.)
			globalIndexPartitionKey: "tableP",
			globalIndexSortKey:      "globalS",
			query: &driver.Query{Filters: []driver.Filter{
				driver.NewFilter([]string{"tableP"}, "=", 1),
				driver.NewFilter([]string{"globalS"}, "<=", 1),
			}},
			want: &dyn.QueryInput{
				IndexName:                aws.String("global"),
				KeyConditionExpression:   aws.String("(#0 = :0) AND (#1 <= :1)"),
				ExpressionAttributeNames: eans("tableP", "globalS"),
			},
			wantPlan: `Index: "global"`,
		},
		{
			desc: "equality filter on table partition, filter on global index sort, bad projection",
			// Although there is a global index that matches the filters best, it doesn't
			// have the necessary fields. So we query against the table.
			// The query does not specify FilterPaths, so it retrieves the entire document.
			// globalIndexFields explicitly lists the fields that the global index has.
			// Since the global index does not have all the document fields, it can't be used.
			globalIndexPartitionKey: "tableP",
			globalIndexSortKey:      "globalS",
			globalIndexFields:       []string{"other"},
			query: &driver.Query{Filters: []driver.Filter{
				driver.NewFilter([]string{"tableP"}, "=", 1),
				driver.NewFilter([]string{"globalS"}, "<=", 1),
			}},
			want: &dyn.QueryInput{
				IndexName:                nil,
				KeyConditionExpression:   aws.String("#1 = :1"),
				FilterExpression:         aws.String("#0 <= :0"),
				ExpressionAttributeNames: eans("globalS", "tableP"),
			},
			wantPlan: "Table",
		},
		{
			desc: "equality filter on table partition, filter on global index sort, good projection",
			// The global index matches the filters best and has the necessary
			// fields. So we query against it.
			globalIndexPartitionKey: "tableP",
			globalIndexSortKey:      "globalS",
			globalIndexFields:       []string{"other", "rev"},
			query: &driver.Query{
				FieldPaths: [][]string{{"other"}},
				Filters: []driver.Filter{
					driver.NewFilter([]string{"tableP"}, "=", 1),
					driver.NewFilter([]string{"globalS"}, "<=", 1),
				},
			},
			want: &dyn.QueryInput{
				IndexName:                 aws.String("global"),
				KeyConditionExpression:    aws.String("(#0 = :0) AND (#1 <= :1)"),
				ProjectionExpression:      aws.String("#2, #0"),
				ExpressionAttributeNames:  eans("tableP", "globalS", "other"),
				ExpressionAttributeValues: eavs(2),
			},
			wantPlan: `Index: "global"`,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			c.sortKey = test.tableSortKey
			if test.localIndexSortKey == "" {
				c.description.LocalSecondaryIndexes = nil
			} else {
				c.description.LocalSecondaryIndexes = []dyn2Types.LocalSecondaryIndexDescription{
					{
						IndexName:  aws.String("local"),
						KeySchema:  keySchema("tableP", test.localIndexSortKey),
						Projection: indexProjection(test.localIndexFields),
					},
				}
			}
			if test.globalIndexPartitionKey == "" {
				c.description.GlobalSecondaryIndexes = nil
			} else {
				c.description.GlobalSecondaryIndexes = []dyn2Types.GlobalSecondaryIndexDescription{
					{
						IndexName:  aws.String("global"),
						KeySchema:  keySchema(test.globalIndexPartitionKey, test.globalIndexSortKey),
						Projection: indexProjection(test.globalIndexFields),
					},
				}
			}
			gotRunner, err := c.planQuery(test.query)
			if err != nil {
				t.Fatal(err)
			}
			var got any
			switch tw := test.want.(type) {
			case *dyn.ScanInput:
				got = gotRunner.scanIn
				tw.TableName = &c.table
				if tw.ExpressionAttributeValues == nil {
					tw.ExpressionAttributeValues = eavs(len(tw.ExpressionAttributeNames))
				}
			case *dyn.QueryInput:
				got = gotRunner.queryIn
				tw.TableName = &c.table
				if tw.ExpressionAttributeValues == nil {
					tw.ExpressionAttributeValues = eavs(len(tw.ExpressionAttributeNames))
				}
			default:
				t.Fatalf("bad type for test.want: %T", test.want)
			}
			if diff := cmp.Diff(got, test.want, opts...); diff != "" {
				t.Error("input:\n", diff)
			}
			gotPlan := gotRunner.queryPlan()
			if diff := cmp.Diff(gotPlan, test.wantPlan); diff != "" {
				t.Error("plan:\n", diff)
			}
		})
	}
}

func TestQueryNoScans(t *testing.T) {
	c := &collection{
		table:        "T",
		partitionKey: "tableP",
		description:  &dyn2Types.TableDescription{},
		opts:         &Options{AllowScans: false},
	}

	for _, test := range []struct {
		q       *driver.Query
		wantErr bool
	}{
		{&driver.Query{}, false},
		{&driver.Query{Filters: []driver.Filter{driver.NewFilter([]string{"other"}, "=", 1)}}, true},
	} {
		qr, err := c.planQuery(test.q)
		if err != nil {
			t.Fatalf("%v: %v", test.q, err)
		}
		err = c.checkPlan(qr)
		if test.wantErr {
			if err == nil || !strings.Contains(err.Error(), "AllowScans") {
				t.Errorf("%v: got %v, want an error that mentions the AllowScans option", test.q, err)
			}
		} else if err != nil {
			t.Errorf("%v: got %v, want nil", test.q, err)
		}
	}
}

// planQuery must not panic on an empty "in"/"not-in" filter value.
// docstore's own Where() validator (validFilterSlice) accepts an empty
// slice as valid, so toInCondition must handle a zero-length slice rather
// than indexing into it unconditionally.
func TestEmptyInFilterDoesNotPanic(t *testing.T) {
	c := &collection{
		table:        "T",
		partitionKey: "tableP",
		description:  &dyn2Types.TableDescription{},
		opts:         &Options{},
	}
	for _, op := range []string{"in", "not-in"} {
		q := &driver.Query{
			Filters: []driver.Filter{
				{FieldPath: []string{"category"}, Op: op, Value: []string{}},
			},
		}
		if _, err := c.planQuery(q); err != nil {
			t.Errorf("op %q: planQuery returned error: %v", op, err)
		}
	}
}

// Make a key schema from the names of the partition and sort keys.
func keySchema(pkey, skey string) []dyn2Types.KeySchemaElement {
	return []dyn2Types.KeySchemaElement{
		{AttributeName: &pkey, KeyType: dyn2Types.KeyTypeHash},
		{AttributeName: &skey, KeyType: dyn2Types.KeyTypeRange},
	}
}

func indexProjection(fields []string) *dyn2Types.Projection {
	var ptype dyn2Types.ProjectionType
	switch {
	case fields == nil:
		ptype = dyn2Types.ProjectionTypeAll
	case len(fields) == 0:
		ptype = dyn2Types.ProjectionTypeKeysOnly
	default:
		ptype = dyn2Types.ProjectionTypeInclude
	}
	proj := &dyn2Types.Projection{ProjectionType: ptype}
	for _, f := range fields {
		proj.NonKeyAttributes = append(proj.NonKeyAttributes, f)
	}
	return proj
}

func TestGlobalFieldsIncluded(t *testing.T) {
	c := &collection{partitionKey: "tableP", sortKey: "tableS"}
	gi := dyn2Types.GlobalSecondaryIndexDescription{
		KeySchema: keySchema("globalP", "globalS"),
	}
	for _, test := range []struct {
		desc         string
		queryFields  []string
		wantKeysOnly bool // when the projection includes only table and index keys
		wantInclude  bool // when the projection includes fields "f" and "g".
	}{
		{
			desc:         "all",
			queryFields:  nil,
			wantKeysOnly: false,
			wantInclude:  false,
		},
		{
			desc:         "key fields",
			queryFields:  []string{"tableS", "globalP"},
			wantKeysOnly: true,
			wantInclude:  true,
		},
		{
			desc:         "included fields",
			queryFields:  []string{"f", "g"},
			wantKeysOnly: false,
			wantInclude:  true,
		},
		{
			desc:         "included and key fields",
			queryFields:  []string{"f", "g", "tableP", "globalS"},
			wantKeysOnly: false,
			wantInclude:  true,
		},
		{
			desc:         "not included field",
			queryFields:  []string{"f", "g", "h"},
			wantKeysOnly: false,
			wantInclude:  false,
		},
	} {
		t.Run(test.desc, func(t *testing.T) {
			var fps [][]string
			for _, qf := range test.queryFields {
				fps = append(fps, strings.Split(qf, "."))
			}
			q := &driver.Query{FieldPaths: fps}
			for _, p := range []struct {
				name string
				proj *dyn2Types.Projection
				want bool
			}{
				{"ALL", indexProjection(nil), true},
				{"KEYS_ONLY", indexProjection([]string{}), test.wantKeysOnly},
				{"INCLUDE", indexProjection([]string{"f", "g"}), test.wantInclude},
			} {
				t.Run(p.name, func(t *testing.T) {
					gi.Projection = p.proj
					got := c.globalFieldsIncluded(q, gi)
					if got != p.want {
						t.Errorf("got %t, want %t", got, p.want)
					}
				})
			}
		})
	}
}

func TestCompare(t *testing.T) {
	tm := time.Now()
	for _, test := range []struct {
		a, b any
		want int
	}{
		{1, 1, 0},
		{1, 2, -1},
		{2, 1, 1},
		{1.5, 2, -1},
		{2.5, 2.1, 1},
		{3.8, 3.8, 0},
		{"x", "x", 0},
		{"x", "xx", -1},
		{"x", "a", 1},
		{tm, tm, 0},
		{tm, tm.Add(1), -1},
		{tm, tm.Add(-1), 1},
		{[]byte("x"), []byte("x"), 0},
		{[]byte("x"), []byte("xx"), -1},
		{[]byte("x"), []byte("a"), 1},
	} {
		got := compare(test.a, test.b)
		if got != test.want {
			t.Errorf("compare(%v, %v) = %d, want %d", test.a, test.b, got, test.want)
		}
	}
}

func TestCopyTopLevel(t *testing.T) {
	type E struct{ C int }
	type S struct {
		A int
		B int
		E
	}

	s := &S{A: 1, B: 2, E: E{C: 3}}
	m := map[string]any{"A": 1, "B": 2, "C": 3}
	for _, test := range []struct {
		dest, src any
		want      any
	}{
		{
			dest: map[string]any{},
			src:  m,
			want: m,
		},
		{
			dest: &S{},
			src:  s,
			want: s,
		},
		{
			dest: map[string]any{},
			src:  s,
			want: m,
		},
		{
			dest: &S{},
			src:  m,
			want: s,
		},
	} {
		dest := drivertest.MustDocument(test.dest)
		src := drivertest.MustDocument(test.src)
		if err := copyTopLevel(dest, src, ""); err != nil {
			t.Fatalf("src=%+v: %v", test.src, err)
		}
		if !cmp.Equal(test.dest, test.want) {
			t.Errorf("src=%+v: got %v, want %v", test.src, test.dest, test.want)
		}
	}
}

func Test_documentIterator_Next(t *testing.T) {
	type fields struct {
		qr     *queryRunner
		items  []map[string]dyn2Types.AttributeValue
		curr   int
		offset int
		limit  int
		count  int
		last   map[string]dyn2Types.AttributeValue
		asFunc func(i any) bool
	}
	type args struct {
		ctx context.Context
		doc driver.Document
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}{
		{
			name: "nextWithNoDecodeError",
			fields: fields{
				qr: &queryRunner{},
				items: []map[string]dyn2Types.AttributeValue{
					{"key": &dyn2Types.AttributeValueMemberM{Value: map[string]dyn2Types.AttributeValue{"key": &dyn2Types.AttributeValueMemberS{Value: "value"}}}},
				},
				curr:   0,
				offset: 0,
				limit:  0,
				count:  0,
				last:   map[string]dyn2Types.AttributeValue{},
			},
			args: args{
				ctx: context.Background(),
				doc: drivertest.MustDocument(map[string]any{}),
			},
			wantErr: false,
		},
		{
			name: "nextWithDecodeError",
			fields: fields{
				qr: &queryRunner{},
				items: []map[string]dyn2Types.AttributeValue{
					{"key": nil}, // set M to nil to trigger decode error
				},
				curr:   0,
				offset: 0,
				limit:  0,
				count:  0,
				last:   map[string]dyn2Types.AttributeValue{},
			},
			args: args{
				ctx: context.Background(),
				doc: drivertest.MustDocument(map[string]any{}),
			},
			wantErr: true,
		},
		{
			name: "nextWhereCurrIsGreaterThanOrEqualToItemsAndLastIsNotNil",
			fields: fields{
				qr: &queryRunner{
					scanIn: &dyn.ScanInput{},
					// hack to return error from run
					beforeRun: func(asFunc func(i any) bool) error { return errors.New("invalid") },
				},
				items:  []map[string]dyn2Types.AttributeValue{{"key": &dyn2Types.AttributeValueMemberM{Value: map[string]dyn2Types.AttributeValue{"key": &dyn2Types.AttributeValueMemberS{Value: "value"}}}}},
				curr:   1,
				offset: 0,
				limit:  0,
				count:  0,
				last:   map[string]dyn2Types.AttributeValue{"key": &dyn2Types.AttributeValueMemberS{Value: "value"}},
			},
			args: args{
				ctx: context.Background(),
				doc: drivertest.MustDocument(map[string]any{}),
			},
			wantErr: true,
		},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			it := &documentIterator{
				qr:     tt.fields.qr,
				items:  tt.fields.items,
				curr:   tt.fields.curr,
				offset: tt.fields.offset,
				limit:  tt.fields.limit,
				count:  tt.fields.count,
				last:   tt.fields.last,
				asFunc: tt.fields.asFunc,
			}
			if err := it.Next(tt.args.ctx, tt.args.doc); (err != nil) != tt.wantErr {
				t.Errorf("documentIterator.Next() test=%v(%v) error = %v, wantErr %v", i+1, tt.name, err, tt.wantErr)
			}
		})
	}
}

// Regression test: docstore's Where() accepts "in"/"not-in" on any field,
// including a table's key fields. bestQueryable can then pick a Query plan
// while a key-field filter uses one of those ops, reaching toKeyCondition with
// an op it cannot express as a KeyCondition. That path must not panic (an
// unrecovered panic there crashes the calling process); the filter should be
// handled as a regular FilterExpression instead. Covers the op on both the
// partition key and the sort key.
func TestKeyFilterWithInOpDoesNotPanic(t *testing.T) {
	c := &collection{
		table:        "T",
		partitionKey: "pk",
		sortKey:      "sk",
		description:  &dyn2Types.TableDescription{},
		opts:         &Options{AllowScans: true},
	}
	for _, op := range []string{"in", "not-in"} {
		for _, keyField := range []string{"pk", "sk"} {
			// An "=" on the partition key is always present so bestQueryable
			// selects a Query plan (reaching toKeyCondition); the in/not-in
			// filter targets a key field on top of that.
			q := &driver.Query{
				Filters: []driver.Filter{
					{FieldPath: []string{"pk"}, Op: driver.EqualOp, Value: "x"},
					{FieldPath: []string{keyField}, Op: op, Value: []string{"a", "b"}},
				},
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("op %q on %q: planQuery panicked: %v", op, keyField, r)
					}
				}()
				// Only assert on the absence of a panic; whether the plan
				// returns nil or a graceful error is not the contract here.
				_, _ = c.planQuery(q)
			}()
		}
	}
}

func TestInMemorySortFallbackOffsetLimit(t *testing.T) {
	ctx := context.Background()
	// run returns the documents in scan order, applying Offset and Limit as
	// RunGetQuery does.
	run := func(_ context.Context, q *driver.Query) (driver.DocumentIterator, error) {
		var docs []driver.Document
		for _, n := range []int{3, 1, 4, 0, 2} {
			docs = append(docs, drivertest.MustDocument(map[string]any{"n": n}))
		}
		docs = docs[min(q.Offset, len(docs)):]
		if q.Limit > 0 && q.Limit < len(docs) {
			docs = docs[:q.Limit]
		}
		return &sliceIterator{docs: docs}, nil
	}
	fallback := InMemorySortFallback(nil)
	for _, test := range []struct {
		asc           bool
		offset, limit int
		want          []int
	}{
		{asc: true, want: []int{0, 1, 2, 3, 4}},
		{asc: true, limit: 2, want: []int{0, 1}},
		{asc: false, limit: 2, want: []int{4, 3}},
		{asc: true, offset: 3, want: []int{3, 4}},
		{asc: true, offset: 1, limit: 2, want: []int{1, 2}},
		{asc: true, offset: 5, want: nil},
	} {
		q := &driver.Query{OrderByField: "n", OrderAscending: test.asc, Offset: test.offset, Limit: test.limit}
		iter, err := fallback(ctx, q, run)
		if err != nil {
			t.Fatal(err)
		}
		var got []int
		for {
			m := map[string]any{}
			err := iter.Next(ctx, drivertest.MustDocument(m))
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, m["n"].(int))
		}
		if !cmp.Equal(got, test.want) {
			t.Errorf("asc=%t offset=%d limit=%d: got %v, want %v", test.asc, test.offset, test.limit, got, test.want)
		}
		if q.Offset != test.offset || q.Limit != test.limit {
			t.Errorf("asc=%t offset=%d limit=%d: query changed to offset=%d limit=%d", test.asc, test.offset, test.limit, q.Offset, q.Limit)
		}
	}
}

func TestInMemorySortFallbackFieldPaths(t *testing.T) {
	type player struct {
		Name  string
		Score int
	}

	ctx := context.Background()
	// run returns the documents in scan order, with only the fields in FieldPaths.
	run := func(_ context.Context, q *driver.Query) (driver.DocumentIterator, error) {
		var docs []driver.Document
		for _, p := range []map[string]any{
			{"Name": "Ann", "Score": 3},
			{"Name": "Bob", "Score": 1},
			{"Name": "Cat", "Score": 2},
		} {
			m := map[string]any{}
			for _, fp := range q.FieldPaths {
				m[fp[0]] = p[fp[0]]
			}
			docs = append(docs, drivertest.MustDocument(m))
		}
		return &sliceIterator{docs: docs}, nil
	}
	newMap := func() any { return map[string]any{} }
	newStruct := func() any { return &player{} }
	for _, test := range []struct {
		name   string
		create func() any
		fps    [][]string
		want   []any
	}{
		{
			name:   "map without OrderBy field",
			create: newMap,
			fps:    [][]string{{"Name"}},
			want:   []any{map[string]any{"Name": "Bob"}, map[string]any{"Name": "Cat"}},
		},
		{
			name:   "map with OrderBy field",
			create: newMap,
			fps:    [][]string{{"Name"}, {"Score"}},
			want:   []any{map[string]any{"Name": "Bob", "Score": 1}, map[string]any{"Name": "Cat", "Score": 2}},
		},
		{
			name:   "struct without OrderBy field",
			create: newStruct,
			fps:    [][]string{{"Name"}},
			want:   []any{&player{Name: "Bob"}, &player{Name: "Cat"}},
		},
		{
			name:   "struct with OrderBy field",
			create: newStruct,
			fps:    [][]string{{"Name"}, {"Score"}},
			want:   []any{&player{Name: "Bob", Score: 1}, &player{Name: "Cat", Score: 2}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			q := &driver.Query{FieldPaths: test.fps, OrderByField: "Score", OrderAscending: true, Limit: 2}
			iter, err := InMemorySortFallback(test.create)(ctx, q, run)
			if err != nil {
				t.Fatal(err)
			}
			var got []any
			for {
				d := test.create()
				err := iter.Next(ctx, drivertest.MustDocument(d))
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, d)
			}
			if diff := cmp.Diff(got, test.want); diff != "" {
				t.Error(diff)
			}
			if !cmp.Equal(q.FieldPaths, test.fps) {
				t.Errorf("query changed to FieldPaths=%v, want %v", q.FieldPaths, test.fps)
			}
		})
	}
}
