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

import (
	"context"
	"net/url"
	"testing"

	"gocloud.dev/docstore"
	"gocloud.dev/docstore/drivertest"
)

func TestOpenCollectionURL(t *testing.T) {
	t.Setenv("MONGO_SERVER_URL", "mongodb://localhost")

	tests := []struct {
		URL     string
		WantErr bool
	}{
		// OK.
		{"mongo://mydb/mycollection", false},
		// Missing database name.
		{"mongo:///mycollection", true},
		// Missing collection name.
		{"mongo://mydb/", true},
		// Passing id_field parameter.
		{"mongo://mydb/mycollection?id_field=foo", false},
		// Passing revision field.
		{"mongo://mydb/mycollection?id_field=foo&revision_field=123", false},
		// Invalid parameter.
		{"mongo://mydb/mycollection?param=value", true},
	}

	ctx := context.Background()
	for _, test := range tests {
		d, err := docstore.OpenCollection(ctx, test.URL)
		if d != nil {
			defer d.Close()
		}
		if (err != nil) != test.WantErr {
			t.Errorf("%s: got error %v, want error %v", test.URL, err, test.WantErr)
		}
	}
}

func TestDefaultDialerOpenCollectionURL(t *testing.T) {
	tests := []struct {
		name                  string
		currentMongoServerURL string
		currentWantErr        bool
		newMongoServerURL     string
		newWantErr            bool
	}{
		{
			name:                  "fail when MONGO_SERVER_URL is empty / unset",
			currentMongoServerURL: "",
			currentWantErr:        true,
			newMongoServerURL:     "",
			newWantErr:            true,
		},
		{
			name:                  "fail when updated MONGO_SERVER_URL is empty / unset",
			currentMongoServerURL: "mongodb://localhost",
			currentWantErr:        false,
			newMongoServerURL:     "",
			newWantErr:            true,
		},
		{
			name:                  "pass when MONGO_SERVER_URL is updated to new value",
			currentMongoServerURL: "mongodb://localhost",
			currentWantErr:        false,
			newMongoServerURL:     "mongodb://localhost:27017",
			newWantErr:            false,
		},
	}

	// Set starting conditions
	d := new(defaultDialer)
	ctx := context.Background()
	mongoURLString := "mongo://mydb/mycollection"
	u, err := url.Parse(mongoURLString)
	if err != nil {
		t.Error(err)
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Set MONGO_SERVER_URL
			t.Setenv("MONGO_SERVER_URL", test.currentMongoServerURL)
			_, err = d.OpenCollectionURL(ctx, u)
			if err != nil && !test.currentWantErr {
				t.Error(err)
			}

			// Update MONGO_SERVER_URL
			t.Setenv("MONGO_SERVER_URL", test.newMongoServerURL)
			_, err = d.OpenCollectionURL(ctx, u)
			if err != nil && !test.newWantErr {
				t.Error(err)
			}

			// Check if the MONGO_SERVER_URL was updated after rotation
			if !test.newWantErr {
				if d.mongoServerURL != test.newMongoServerURL {
					t.Errorf("expected updated MONGO_SERVER_URL to be set to: %s, but got: %s", test.newMongoServerURL, d.mongoServerURL)
				}
			}
		})
	}
}

func TestURLOpenerOptions(t *testing.T) {
	client, err := Dial(context.Background(), "mongodb://localhost")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	opener := &URLOpener{Client: client, Options: Options{RevisionField: "rev"}}
	for _, s := range []string{"mongo://mydb/c1?revision_field=other", "mongo://mydb/c2"} {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		c, err := opener.OpenCollectionURL(context.Background(), u)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		if got := opener.Options.RevisionField; got != "rev" {
			t.Errorf("%s: opener.Options.RevisionField changed to %q, want %q", s, got, "rev")
		}
	}
}

// TestURLOpenerRevisionField checks that a collection opened without
// revision_field uses the opener's RevisionField.
func TestURLOpenerRevisionField(t *testing.T) {
	ctx := context.Background()
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(ctx) }()
	opener := &URLOpener{Client: client, Options: Options{RevisionField: "rev"}}
	u, err := url.Parse("mongo://" + dbName + "/url-opener-revision-field")
	if err != nil {
		t.Fatal(err)
	}
	coll, err := opener.OpenCollectionURL(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = coll.Close() }()
	defer drivertest.ClearCollection(t, coll)

	doc := map[string]any{"_id": "a", "rev": nil}
	if err := coll.Create(ctx, doc); err != nil {
		t.Fatal(err)
	}
	if doc["rev"] == nil {
		t.Errorf("Create did not set the revision in %q: %v", "rev", doc)
	}
}
