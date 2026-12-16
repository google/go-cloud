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

package gcpfirestore

import (
	"context"
	"fmt"
	"io"
	"math"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"github.com/google/go-cmp/cmp"
	"gocloud.dev/docstore/driver"
	"gocloud.dev/docstore/drivertest"
	"google.golang.org/protobuf/proto"
)

func TestFilterToProto(t *testing.T) {
	c := &collection{nameField: "name", collPath: "collPath"}
	for _, test := range []struct {
		in   driver.Filter
		want *pb.StructuredQuery_Filter
	}{
		{
			driver.NewFilter([]string{"a"}, ">", 1),
			&pb.StructuredQuery_Filter{FilterType: &pb.StructuredQuery_Filter_FieldFilter{
				FieldFilter: &pb.StructuredQuery_FieldFilter{
					Field: &pb.StructuredQuery_FieldReference{FieldPath: "a"},
					Op:    pb.StructuredQuery_FieldFilter_GREATER_THAN,
					Value: &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: 1}},
				},
			}},
		},
		{
			driver.NewFilter([]string{"a"}, driver.EqualOp, nil),
			&pb.StructuredQuery_Filter{FilterType: &pb.StructuredQuery_Filter_UnaryFilter{
				UnaryFilter: &pb.StructuredQuery_UnaryFilter{
					OperandType: &pb.StructuredQuery_UnaryFilter_Field{
						Field: &pb.StructuredQuery_FieldReference{FieldPath: "a"},
					},
					Op: pb.StructuredQuery_UnaryFilter_IS_NULL,
				},
			}},
		},
		{
			driver.NewFilter([]string{"a"}, driver.EqualOp, math.NaN()),
			&pb.StructuredQuery_Filter{FilterType: &pb.StructuredQuery_Filter_UnaryFilter{
				UnaryFilter: &pb.StructuredQuery_UnaryFilter{
					OperandType: &pb.StructuredQuery_UnaryFilter_Field{
						Field: &pb.StructuredQuery_FieldReference{FieldPath: "a"},
					},
					Op: pb.StructuredQuery_UnaryFilter_IS_NAN,
				},
			}},
		},
		{
			driver.NewFilter([]string{"name"}, "<", "foo"),
			&pb.StructuredQuery_Filter{FilterType: &pb.StructuredQuery_Filter_FieldFilter{
				FieldFilter: &pb.StructuredQuery_FieldFilter{
					Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"},
					Op:    pb.StructuredQuery_FieldFilter_LESS_THAN,
					Value: &pb.Value{ValueType: &pb.Value_ReferenceValue{ReferenceValue: "collPath/foo"}},
				},
			}},
		},
	} {
		got, err := c.filterToProto(test.in)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(got, test.want, cmp.Comparer(proto.Equal)); diff != "" {
			t.Errorf("%+v: %s", test.in, diff)
		}
	}
}

func TestSplitFilters(t *testing.T) {
	aEqual := driver.NewFilter([]string{"a"}, "=", 1)
	aLess := driver.NewFilter([]string{"a"}, "<", 1)
	aGreater := driver.NewFilter([]string{"a"}, ">", 1)
	bEqual := driver.NewFilter([]string{"b"}, "=", 1)
	bLess := driver.NewFilter([]string{"b"}, "<", 1)

	for _, test := range []struct {
		in                  []driver.Filter
		wantSend, wantLocal []driver.Filter
	}{
		{
			in:        nil,
			wantSend:  nil,
			wantLocal: nil,
		},
		{
			in:        []driver.Filter{aEqual},
			wantSend:  []driver.Filter{aEqual},
			wantLocal: nil,
		},
		{
			in:        []driver.Filter{aLess},
			wantSend:  []driver.Filter{aLess},
			wantLocal: nil,
		},
		{
			in:        []driver.Filter{aLess, aGreater},
			wantSend:  []driver.Filter{aLess, aGreater},
			wantLocal: nil,
		},
		{
			in:        []driver.Filter{aLess, bEqual, aGreater},
			wantSend:  []driver.Filter{aLess, bEqual, aGreater},
			wantLocal: nil,
		},
		{
			in:        []driver.Filter{aLess, bLess, aGreater},
			wantSend:  []driver.Filter{aLess, aGreater},
			wantLocal: []driver.Filter{bLess},
		},
		{
			in:        []driver.Filter{aEqual, aLess, bLess, aGreater, bEqual},
			wantSend:  []driver.Filter{aEqual, aLess, aGreater, bEqual},
			wantLocal: []driver.Filter{bLess},
		},
	} {
		gotSend, gotLocal := splitFilters(test.in)
		if diff := cmp.Diff(gotSend, test.wantSend); diff != "" {
			t.Errorf("%v, send:\n%s", test.in, diff)
		}
		if diff := cmp.Diff(gotLocal, test.wantLocal); diff != "" {
			t.Errorf("%v, local:\n%s", test.in, diff)
		}
	}
}

func TestEvaluateFilter(t *testing.T) {
	m := map[string]any{
		"i":  32,
		"f":  5.5,
		"f2": 5.0,
		"s":  "32",
		"t":  time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
		"b":  true,
		"mi": int64(math.MaxInt64),
		"n":  nil,
	}
	doc := drivertest.MustDocument(m)
	for _, test := range []struct {
		field, op string
		value     any
		want      bool
	}{
		// Firestore compares numbers to each other ignoring type (int vs. float).
		// Just a few simple tests here; see driver.TestCompareNumbers for more.
		{"i", "=", 32, true},
		{"i", ">", 32, false},
		{"i", "<", 32, false},
		{"i", "=", 32.0, true},
		{"i", ">", 32.0, false},
		{"i", "<", 32.0, false},
		{"f", "=", 5.5, true},
		{"f", "<", 5.5, false},
		{"f2", "=", 5, true},
		{"f2", ">", 5, false},
		// Firestore compares strings to each other, but not to numbers.
		{"s", "=", "32", true},
		{"s", ">", "32", false},
		{"s", "<", "32", false},
		{"s", ">", "3", true},
		{"i", "=", "32", false},
		{"i", ">", "32", false},
		{"i", "<", "32", false},
		{"f", "=", "5.5", false},
		{"f", ">", "5.5", false},
		{"f", "<", "5.5", false},
		// Firestore compares times to each other.
		{"t", "<", time.Date(2014, 1, 1, 0, 0, 0, 0, time.UTC), true},
		// Comparisons with other types fail.
		{"b", "=", "true", false},
		{"b", ">", "true", false},
		{"b", "<", "true", false},
		{"t", "=", 0, false},
		{"t", ">", 0, false},
		{"t", "<", 0, false},
		// in and not-in check whether the field equals any element.
		{"i", "in", []any{1, 32}, true},
		{"i", "in", []any{1, 2}, false},
		{"s", "in", []string{"a", "32"}, true},
		{"i", "not-in", []any{1, 32}, false},
		{"i", "not-in", []any{1, 2}, true},
		{"missing", "not-in", []any{1}, false},
		// Like Firestore, a null field matches neither.
		{"n", "in", []any{1}, false},
		{"n", "not-in", []any{1}, false},
	} {
		f := driver.Filter{FieldPath: []string{test.field}, Op: test.op, Value: test.value}
		got := evaluateFilter(f, doc)
		if got != test.want {
			t.Errorf("%s %s %v: got %t, want %t", test.field, test.op, test.value, got, test.want)
		}
	}
}

func TestQueryToProtoOffsetLimit(t *testing.T) {
	c := &collection{collPath: "projects/p/databases/(default)/documents/C", opts: &Options{AllowLocalFilters: true}}
	for _, test := range []struct {
		filters  []driver.Filter
		wantSent bool
	}{
		{[]driver.Filter{{FieldPath: []string{"a"}, Op: ">", Value: 1}}, true},
		// The filter on b is evaluated locally, so Firestore must not apply Offset and Limit.
		{[]driver.Filter{{FieldPath: []string{"a"}, Op: ">", Value: 1}, {FieldPath: []string{"b"}, Op: ">", Value: 1}}, false},
	} {
		p, _, err := c.queryToProto(&driver.Query{Filters: test.filters, Offset: 2, Limit: 3})
		if err != nil {
			t.Fatal(err)
		}
		if gotSent := p.Offset != 0; gotSent != test.wantSent {
			t.Errorf("%v: offset=%d, want sent=%t", test.filters, p.Offset, test.wantSent)
		}
		if gotSent := p.Limit != nil; gotSent != test.wantSent {
			t.Errorf("%v: limit=%v, want sent=%t", test.filters, p.Limit, test.wantSent)
		}
	}
}

// fakeRunQueryClient returns the documents, then io.EOF.
type fakeRunQueryClient struct {
	pb.Firestore_RunQueryClient
	docs  []*pb.Document
	reads int
}

func (f *fakeRunQueryClient) Recv() (*pb.RunQueryResponse, error) {
	f.reads++
	if len(f.docs) == 0 {
		return nil, io.EOF
	}
	d := f.docs[0]
	f.docs = f.docs[1:]
	return &pb.RunQueryResponse{Document: d}, nil
}

func TestLocalFilterOffsetLimit(t *testing.T) {
	ctx := context.Background()
	// Documents with b = 0..9; the local filter keeps the even ones.
	newIter := func(offset, limit int) (*docIterator, *fakeRunQueryClient, *bool) {
		var docs []*pb.Document
		for i := range 10 {
			docs = append(docs, &pb.Document{
				Name:   fmt.Sprintf("projects/p/databases/(default)/documents/C/d%d", i),
				Fields: map[string]*pb.Value{"b": {ValueType: &pb.Value_IntegerValue{IntegerValue: int64(i)}}},
			})
		}
		sc := &fakeRunQueryClient{docs: docs}
		cancelled := new(bool)
		return &docIterator{
			streamClient: sc,
			localFilters: []driver.Filter{{FieldPath: []string{"b"}, Op: "in", Value: []any{0, 2, 4, 6, 8}}},
			offset:       offset,
			limit:        limit,
			cancel:       func() { *cancelled = true },
		}, sc, cancelled
	}
	for _, test := range []struct {
		offset, limit int
		want          []int64
		wantReads     int // Recv calls, including the one that returns io.EOF
	}{
		{0, 0, []int64{0, 2, 4, 6, 8}, 11},
		{0, 2, []int64{0, 2}, 3},
		{2, 0, []int64{4, 6, 8}, 11},
		{1, 3, []int64{2, 4, 6}, 7},
		{5, 0, nil, 11},
	} {
		it, sc, cancelled := newIter(test.offset, test.limit)
		var got []int64
		for {
			m := map[string]any{}
			err := it.Next(ctx, drivertest.MustDocument(m))
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, m["b"].(int64))
		}
		if !cmp.Equal(got, test.want) {
			t.Errorf("offset=%d limit=%d: got %v, want %v", test.offset, test.limit, got, test.want)
		}
		// Stopping at the limit must not read more documents, and must cancel the stream.
		if sc.reads != test.wantReads {
			t.Errorf("offset=%d limit=%d: %d reads, want %d", test.offset, test.limit, sc.reads, test.wantReads)
		}
		if wantCancel := test.limit > 0; *cancelled != wantCancel {
			t.Errorf("offset=%d limit=%d: cancelled=%t, want %t", test.offset, test.limit, *cancelled, wantCancel)
		}
	}
}
