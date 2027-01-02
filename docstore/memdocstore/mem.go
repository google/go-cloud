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

// Package memdocstore provides an in-process in-memory implementation of the docstore
// API. It is suitable for local development and testing.
//
// Every document in a memdocstore collection has a unique primary key. The primary
// key values need not be strings; they may be any comparable Go value.
//
// # Action Lists
//
// Action lists are executed concurrently. Each action in an action list is executed
// in a separate goroutine.
//
// memdocstore supports atomic writes. When using AtomicWrites(), all write actions
// in the action list are executed atomically - either all succeed or all fail together.
//
// memdocstore calls the BeforeDo function of an ActionList once before executing the
// actions. Its As function never returns true.
//
// # URLs
//
// For docstore.OpenCollection, memdocstore registers for the scheme
// "mem".
// To customize the URL opener, or for more details on the URL format,
// see URLOpener.
// See https://gocloud.dev/concepts/urls/ for background information.
package memdocstore // import "gocloud.dev/docstore/memdocstore"

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gocloud.dev/docstore"
	"gocloud.dev/docstore/driver"
	"gocloud.dev/gcerrors"
	"gocloud.dev/internal/gcerr"
)

// Options are optional arguments to the OpenCollection functions.
type Options struct {
	// The name of the field holding the document revision.
	// Defaults to docstore.DefaultRevisionField.
	RevisionField string

	// The maximum number of concurrent goroutines started for a single call to
	// ActionList.Do. If less than 1, there is no limit.
	MaxOutstandingActions int

	// The filename associated with this collection.
	// When a collection is opened with a non-nil filename, the collection
	// is loaded from the file if it exists. Otherwise, an empty collection is created.
	// When the collection is closed, its contents are saved to the file.
	Filename string

	// AllowNestedSliceQueries allows querying into nested slices.
	// If true queries for a field path which points to a slice will return
	// true if any element of the slice has a value that validates with the operator.
	// This makes the memdocstore more compatible with MongoDB,
	// but other providers may not support this feature.
	AllowNestedSliceQueries bool

	// Call this function when the collection is closed.
	// For internal use only.
	onClose func()
}

// TODO(jba): make this package thread-safe.

// OpenCollection creates a *docstore.Collection backed by memory. keyField is the
// document field holding the primary key of the collection.
func OpenCollection(keyField string, opts *Options) (*docstore.Collection, error) {
	c, err := newCollection(keyField, nil, opts)
	if err != nil {
		return nil, err
	}
	return docstore.NewCollection(c), nil
}

// OpenCollectionWithKeyFunc creates a *docstore.Collection backed by memory. keyFunc takes
// a document and returns the document's primary key. It should return nil if the
// document is missing the information to construct a key. This will cause all
// actions, even Create, to fail.
//
// For the collection to be usable with Query.Delete and Query.Update,
// keyFunc must work with map[string]interface{} as well as whatever
// struct type the collection normally uses (if any).
func OpenCollectionWithKeyFunc(keyFunc func(docstore.Document) any, opts *Options) (*docstore.Collection, error) {
	c, err := newCollection("", keyFunc, opts)
	if err != nil {
		return nil, err
	}
	return docstore.NewCollection(c), nil
}

func newCollection(keyField string, keyFunc func(docstore.Document) any, opts *Options) (driver.Collection, error) {
	if keyField == "" && keyFunc == nil {
		return nil, gcerr.Newf(gcerr.InvalidArgument, nil, "must provide either keyField or keyFunc")
	}
	if opts == nil {
		opts = &Options{}
	}
	if opts.RevisionField == "" {
		opts.RevisionField = docstore.DefaultRevisionField
	}
	docs, err := loadDocs(opts.Filename)
	if err != nil {
		return nil, err
	}
	// Continue after the highest revision in the file. Reusing a revision would
	// hide a conflicting write.
	var curRevision int64
	byKey := make(mapOfDocs, len(docs))
	for k, doc := range docs {
		rev, _ := doc[opts.RevisionField].(int64)
		curRevision = max(curRevision, rev)
		// Files written by older versions hold the keys as the caller passed them,
		// so they can have the same key with different Go types. Keep the newest.
		key, err := comparableKey(k)
		if err != nil {
			return nil, err
		}
		if prev, ok := byKey[key]; ok {
			if prevRev, _ := prev[opts.RevisionField].(int64); prevRev > rev {
				continue
			}
		}
		byKey[key] = doc
	}
	return &collection{
		keyField:    keyField,
		keyFunc:     keyFunc,
		docs:        byKey,
		opts:        opts,
		curRevision: curRevision,
	}, nil
}

// A storedDoc is a document that is stored in a collection.
//
// We store documents as maps from keys to values. Even if the user is using
// map[string]interface{}, we make our own copy.
//
// Using a separate helps distinguish documents coming from a user (those "on
// the client," in a more typical driver that acts as a network client) from
// those stored in a collection (those "on the server").
type storedDoc map[string]any

// copy returns a copy of d that shares no maps or lists with it.
func (d storedDoc) copy() storedDoc {
	return storedDoc(copyValue(map[string]any(d)).(map[string]any))
}

// copyValue returns a deep copy of v. The encoder stores maps as
// map[string]any, lists as []any and bytes as []byte; the other values it
// stores (nil, bool, int64, float64, string and time.Time) are immutable.
func copyValue(v any) any {
	switch v := v.(type) {
	case []byte:
		return bytes.Clone(v)
	case map[string]any:
		cp := make(map[string]any, len(v))
		for k, x := range v {
			cp[k] = copyValue(x)
		}
		return cp
	case []any:
		cp := make([]any, len(v))
		for i, x := range v {
			cp[i] = copyValue(x)
		}
		return cp
	}
	return v
}

type collection struct {
	keyField    string
	keyFunc     func(docstore.Document) any
	opts        *Options
	mu          sync.Mutex
	docs        map[any]storedDoc
	curRevision int64 // incremented on each write
}

func (c *collection) Key(doc driver.Document) (any, error) {
	if c.keyField != "" {
		key, _ := doc.GetField(c.keyField) // no error on missing key, and it will be nil
		return comparableKey(key)
	}
	key := c.keyFunc(doc.Origin)
	if key == nil || driver.IsEmptyValue(reflect.ValueOf(key)) {
		return nil, gcerr.Newf(gcerr.InvalidArgument, nil, "missing document key")
	}
	return comparableKey(key)
}

// bytesKey is a binary key value. Keys must be comparable, and a []byte is not.
// It is a separate type so that it never equals a string key.
type bytesKey string

func (k bytesKey) String() string { return fmt.Sprint([]byte(k)) }

// comparableKey returns the form of key that identifies a document. Keys that
// are encoded to the same number, string, bool or bytes are the same key, even
// if their Go types differ: a document is stored encoded, so for example an int
// key is an int64 when the document is read into a map.
func comparableKey(key any) (any, error) {
	v := reflect.ValueOf(key)
	if key == nil || v.Kind() == reflect.Pointer {
		return key, nil // docstore handles missing keys, and rejects pointers
	}
	if _, ok := key.(bytesKey); ok {
		return key, nil // loaded from a file
	}
	if enc, err := encodeValue(key); err == nil {
		switch enc := enc.(type) {
		case int64, float64, string, bool:
			return enc, nil
		case []byte:
			return bytesKey(enc), nil
		}
	}
	if !v.Comparable() {
		return nil, gcerr.Newf(gcerr.InvalidArgument, nil, "document key %v of type %[1]T is not comparable", key)
	}
	return key, nil
}

func (c *collection) RevisionField() string {
	return c.opts.RevisionField
}

// ErrorCode implements driver.ErrorCode.
func (c *collection) ErrorCode(err error) gcerrors.ErrorCode {
	return gcerrors.Code(err)
}

// RunActions implements driver.RunActions.
func (c *collection) RunActions(ctx context.Context, actions []*driver.Action, opts *driver.RunActionsOptions) driver.ActionListError {
	errs := make([]error, len(actions))

	// Run the actions concurrently with each other.
	run := func(as []*driver.Action) {
		t := driver.NewThrottle(c.opts.MaxOutstandingActions)
		for _, a := range as {
			t.Acquire()
			go func() {
				defer t.Release()
				errs[a.Index] = c.runAction(ctx, a)
			}()
		}
		t.Wait()
	}

	if opts.BeforeDo != nil {
		if err := opts.BeforeDo(func(any) bool { return false }); err != nil {
			for i := range errs {
				errs[i] = err
			}
			return driver.NewActionListError(errs)
		}
	}

	beforeGets, gets, writes, writesTx, afterGets := driver.GroupActions(actions)
	run(beforeGets)
	run(gets)
	run(writes)

	// Handle atomic writes separately to ensure they are truly atomic
	if len(writesTx) > 0 {
		c.runAtomicWrites(ctx, writesTx, errs)
	}

	run(afterGets)
	return driver.NewActionListError(errs)
}

// runAtomicWrites executes multiple write actions atomically.
// All writes either succeed or all fail together.
func (c *collection) runAtomicWrites(ctx context.Context, actions []*driver.Action, errs []error) {
	// Stop if the context is done.
	if ctx.Err() != nil {
		for _, a := range actions {
			errs[a.Index] = ctx.Err()
		}
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// First, validate all actions and collect current documents
	type actionInfo struct {
		action  *driver.Action
		current storedDoc
		exists  bool
	}

	actionInfos := make([]actionInfo, len(actions))
	for i, a := range actions {
		info := &actionInfos[i]
		info.action = a

		if a.Key != nil {
			info.current, info.exists = c.docs[a.Key]
		}

		// Check for NotFound errors
		if !info.exists && (a.Kind == driver.Replace || a.Kind == driver.Update || a.Kind == driver.Get) {
			for _, a2 := range actions {
				errs[a2.Index] = gcerr.Newf(gcerr.NotFound, nil, "document with key %v does not exist", a.Key)
			}
			return
		}

		// Check revision conflicts
		if err := c.checkRevision(a.Doc, info.current); err != nil {
			for _, a2 := range actions {
				errs[a2.Index] = err
			}
			return
		}
	}

	// Now execute all actions atomically. Keep each document as it was before,
	// so that a failing action can undo the ones that already ran.
	original := map[any]storedDoc{}
	for _, info := range actionInfos {
		prev := c.docs[info.action.Key]
		if info.action.Kind == driver.Update {
			// Update changes the stored document in place.
			prev = prev.copy()
		}
		err := c.executeAction(info.action, info.current, info.exists)
		// Record the rollback entry only after the action ran: a Create
		// without a key gets its generated key in executeAction.
		original[info.action.Key] = prev
		if err != nil {
			for key, doc := range original {
				if doc == nil {
					// There was no document with this key before, so the
					// action was a Create, Put or Replace that added one.
					// Remove it.
					delete(c.docs, key)
				} else {
					c.docs[key] = doc
				}
			}
			// If any action fails, mark all actions as failed
			for _, a2 := range actions {
				errs[a2.Index] = err
			}
			return
		}
	}

	// Every write succeeded, so the new revisions are final.
	for _, a := range actions {
		errs[a.Index] = c.setRevision(a)
	}
}

// runAction executes a single action.
func (c *collection) runAction(ctx context.Context, a *driver.Action) error {
	// Stop if the context is done.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Get the key from the doc so we can look it up in the map.
	c.mu.Lock()
	defer c.mu.Unlock()
	// If there is a key, get the current document with that key.
	var (
		current storedDoc
		exists  bool
	)
	if a.Key != nil {
		current, exists = c.docs[a.Key]
	}
	// Check for a NotFound error.
	if !exists && (a.Kind == driver.Replace || a.Kind == driver.Update || a.Kind == driver.Get) {
		return gcerr.Newf(gcerr.NotFound, nil, "document with key %v does not exist", a.Key)
	}

	// Check revision conflicts
	if a.Kind != driver.Get && a.Kind != driver.Create {
		if err := c.checkRevision(a.Doc, current); err != nil {
			return err
		}
	}

	// Execute the action for Get
	if a.Kind == driver.Get {
		// Handle Get separately since it doesn't modify the document.
		// We've already retrieved the document into current, above.
		// Now we copy its fields into the user-provided document.
		return decodeDoc(current, a.Doc, a.FieldPaths)
	}

	if err := c.executeAction(a, current, exists); err != nil {
		return err
	}
	return c.setRevision(a)
}

// setRevision sets the revision field of a's document, if it has one, to the
// revision that a stored. Must be called with the lock held.
func (c *collection) setRevision(a *driver.Action) error {
	if a.Kind == driver.Delete || !a.Doc.HasField(c.opts.RevisionField) {
		return nil
	}
	return a.Doc.SetField(c.opts.RevisionField, c.docs[a.Key][c.opts.RevisionField])
}

// executeAction executes a single action. Must be called with the lock held.
// This method is shared between runAction and runAtomicWrites to eliminate code duplication.
func (c *collection) executeAction(a *driver.Action, current storedDoc, exists bool) error {
	switch a.Kind {
	case driver.Create:
		// It is an error to attempt to create an existing document.
		if exists {
			return gcerr.Newf(gcerr.AlreadyExists, nil, "Create: document with key %v exists", a.Key)
		}
		// If the user didn't supply a value for the key field, create a new one.
		if a.Key == nil {
			a.Key = driver.UniqueString()
			// Set the new key in the document.
			if err := a.Doc.SetField(c.keyField, a.Key); err != nil {
				return gcerr.Newf(gcerr.InvalidArgument, nil, "cannot set key field %q", c.keyField)
			}
		}
		fallthrough

	case driver.Replace, driver.Put:
		doc, err := encodeDoc(a.Doc)
		if err != nil {
			return err
		}
		if a.Doc.HasField(c.opts.RevisionField) {
			c.changeRevision(doc)
		}
		c.docs[a.Key] = doc

	case driver.Delete:
		delete(c.docs, a.Key)

	case driver.Update:
		if err := c.update(current, a.Mods); err != nil {
			return err
		}
		if a.Doc.HasField(c.opts.RevisionField) {
			c.changeRevision(current)
		}

	default:
		return gcerr.Newf(gcerr.Internal, nil, "unknown kind %v", a.Kind)
	}
	return nil
}

// Must be called with the lock held.
// Does not change the stored doc's revision field; that is up to the caller.
func (c *collection) update(doc storedDoc, mods []driver.Mod) error {
	// Sort mods by first field path element so tests are deterministic.
	sort.Slice(mods, func(i, j int) bool { return mods[i].FieldPath[0] < mods[j].FieldPath[0] })

	// To make update atomic, we first convert the actions into a form that can't
	// fail.
	type guaranteedMod struct {
		fieldPath    []string
		parentMap    map[string]any // the map holding the key to be modified; nil if it doesn't exist yet
		key          string
		encodedValue any // the value after encoding
	}

	gmods := make([]guaranteedMod, len(mods))
	var err error
	for i, mod := range mods {
		gmod := &gmods[i]
		// Check that the field path is valid. That is, every component of the path
		// but the last that is present refers to a map. Missing maps are
		// created below, when the mods are executed.
		gmod.fieldPath = mod.FieldPath
		if gmod.parentMap, err = getParentMap(doc, mod.FieldPath, false); err != nil {
			return err
		}
		gmod.key = mod.FieldPath[len(mod.FieldPath)-1]
		if inc, ok := mod.Value.(driver.IncOp); ok {
			amt, err := encodeValue(inc.Amount)
			if err != nil {
				return err
			}
			if gmod.encodedValue, err = add(gmod.parentMap[gmod.key], amt); err != nil {
				return err
			}
		} else if mod.Value != nil {
			// Make sure the value encodes successfully.
			if gmod.encodedValue, err = encodeValue(mod.Value); err != nil {
				return err
			}
		}
	}
	// Now execute the guaranteed mods.
	for _, m := range gmods {
		switch {
		case m.encodedValue == nil:
			delete(m.parentMap, m.key)
		case m.parentMap == nil:
			// A map along the field path doesn't exist yet, so create it.
			// This can't fail because we checked the field path above.
			_ = setAtFieldPath(doc, m.fieldPath, m.encodedValue)
		default:
			m.parentMap[m.key] = m.encodedValue
		}
	}
	return nil
}

// Add two encoded numbers.
// Since they're encoded, they are either int64 or float64.
// Allow adding a float to an int, producing a float.
// TODO(jba): see how other drivers handle that.
func add(x, y any) (any, error) {
	if x == nil {
		return y, nil
	}
	switch x := x.(type) {
	case int64:
		switch y := y.(type) {
		case int64:
			return x + y, nil
		case float64:
			return float64(x) + y, nil
		default:
			// This shouldn't happen because it should be checked by docstore.
			return nil, gcerr.Newf(gcerr.Internal, nil, "bad increment aount type %T", y)
		}
	case float64:
		switch y := y.(type) {
		case int64:
			return x + float64(y), nil
		case float64:
			return x + y, nil
		default:
			// This shouldn't happen because it should be checked by docstore.
			return nil, gcerr.Newf(gcerr.Internal, nil, "bad increment aount type %T", y)
		}
	default:
		return nil, gcerr.Newf(gcerr.InvalidArgument, nil, "value %v being incremented not int64 or float64", x)
	}
}

// Must be called with the lock held.
func (c *collection) changeRevision(doc storedDoc) {
	c.curRevision++
	doc[c.opts.RevisionField] = c.curRevision
}

func (c *collection) checkRevision(arg driver.Document, current storedDoc) error {
	if current == nil {
		return nil // no existing document or the incoming doc has no revision
	}
	curRev, ok := current[c.opts.RevisionField]
	if !ok {
		return nil // there is no revision to check
	}
	curRev = curRev.(int64)
	r, err := arg.GetField(c.opts.RevisionField)
	if err != nil || r == nil {
		return nil // no incoming revision information: nothing to check
	}
	wantRev, ok := r.(int64)
	if !ok {
		return gcerr.Newf(gcerr.InvalidArgument, nil, "revision field %s is not an int64", c.opts.RevisionField)
	}
	if wantRev != curRev {
		return gcerr.Newf(gcerr.FailedPrecondition, nil, "mismatched revisions: want %d, current %d", wantRev, curRev)
	}
	return nil
}

// getAtFieldPath gets the value of m at fp. It returns an error if fp is invalid.
// If the field is present with a null value, it returns (nil, nil). If the field is
// missing, it returns a NotFound error.
// If nested is true compare against all elements of a slice, see AllowNestedSliceQueries
// (see getParentMap).
func getAtFieldPath(m map[string]any, fp []string, nested bool) (result any, err error) {
	var get func(m any, name string) (any, bool)
	get = func(m any, name string) (any, bool) {
		switch m := m.(type) {
		case map[string]any:
			value, ok := m[name]
			return value, ok
		case []any:
			if !nested {
				return nil, false
			}
			var result []any
			for _, e := range m {
				next, _ := get(e, name)
				// Flatten values collected from nested slices along the field path.
				sliced, ok := next.([]any)
				if ok {
					result = append(result, sliced...)
				} else {
					result = append(result, next)
				}
			}
			return result, true
		}
		return nil, false
	}
	result = m
	for _, k := range fp {
		next, ok := get(result, k)
		if !ok {
			return nil, gcerr.Newf(gcerr.NotFound, nil, "field %s not found", strings.Join(fp, "."))
		}
		result = next
	}
	return result, nil
}

// setAtFieldPath sets m's value at fp to val. It creates intermediate maps as
// needed. It returns an error if a non-final component of fp does not denote a map.
func setAtFieldPath(m map[string]any, fp []string, val any) error {
	m2, err := getParentMap(m, fp, true)
	if err != nil {
		return err
	}
	m2[fp[len(fp)-1]] = val
	return nil
}

// getParentMap returns the map that directly contains the given field path;
// that is, the value of m at the field path that excludes the last component
// of fp. If a non-map is encountered along the way, an InvalidArgument error is
// returned. If nil is encountered, nil is returned unless create is true, in
// which case a map is added at that point.
func getParentMap(m map[string]any, fp []string, create bool) (map[string]any, error) {
	var ok bool
	for _, k := range fp[:len(fp)-1] {
		if m[k] == nil {
			if !create {
				return nil, nil
			}
			m[k] = map[string]any{}
		}
		m, ok = m[k].(map[string]any)
		if !ok {
			return nil, gcerr.Newf(gcerr.InvalidArgument, nil, "invalid field path %q at %q", strings.Join(fp, "."), k)
		}
	}
	return m, nil
}

// RevisionToBytes implements driver.RevisionToBytes.
func (c *collection) RevisionToBytes(rev any) ([]byte, error) {
	r, ok := rev.(int64)
	if !ok {
		return nil, gcerr.Newf(gcerr.InvalidArgument, nil, "revision %v of type %[1]T is not an int64", rev)
	}
	return strconv.AppendInt(nil, r, 10), nil
}

// BytesToRevision implements driver.BytesToRevision.
func (c *collection) BytesToRevision(b []byte) (any, error) {
	return strconv.ParseInt(string(b), 10, 64)
}

// As implements driver.As.
func (c *collection) As(i any) bool { return false }

// As implements driver.Collection.ErrorAs.
func (c *collection) ErrorAs(err error, i any) bool { return false }

// Close implements driver.Collection.Close.
// If the collection was created with a Filename option, Close writes the
// collection's documents to the file.
func (c *collection) Close() error {
	if c.opts.onClose != nil {
		c.opts.onClose()
	}
	return saveDocs(c.opts.Filename, c.docs)
}

type mapOfDocs = map[any]storedDoc

func init() {
	// gob needs to know the types that the encoder stores in a document, other
	// than the basic types it already registers.
	gob.Register(map[string]any{})
	gob.Register([]any{})
	gob.Register(time.Time{})
	// It also needs to know the types of keys.
	gob.Register(bytesKey(""))
}

// Read a map from the filename if is is not empty and the file exists.
// Otherwise return an empty (not nil) map.
func loadDocs(filename string) (m mapOfDocs, err error) {
	if filename == "" {
		return mapOfDocs{}, nil
	}
	f, err := os.Open(filename)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		// If the file doesn't exist, return an empty map without error.
		return mapOfDocs{}, nil
	}
	defer func() {
		if e := f.Close(); e != nil && err == nil {
			err = e
		}
	}()
	if err := gob.NewDecoder(f).Decode(&m); err != nil {
		return nil, fmt.Errorf("failed to decode from %q: %w", filename, err)
	}
	return m, nil
}

// saveDocs saves m to filename if filename is not empty.
func saveDocs(filename string, m mapOfDocs) error {
	if filename == "" {
		return nil
	}
	// Encode before opening the file, which truncates it. If a document can't be
	// encoded, the file keeps the documents from the last save.
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(m); err != nil {
		return fmt.Errorf("failed to encode to %q: %w", filename, err)
	}
	return os.WriteFile(filename, buf.Bytes(), 0o666)
}
