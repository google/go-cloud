// Copyright 2018 The Go Cloud Development Kit Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package pubsub

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"gocloud.dev/gcerrors"
	"gocloud.dev/internal/gcerr"
	"gocloud.dev/internal/testing/oteltest"
	"gocloud.dev/pubsub/batcher"
	"gocloud.dev/pubsub/driver"
)

type driverTopic struct {
	driver.Topic
	subs []*driverSub
}

func (t *driverTopic) SendBatch(ctx context.Context, ms []*driver.Message) error {
	for _, s := range t.subs {
		select {
		case <-s.sem:
			s.q = append(s.q, ms...)
			s.sem <- struct{}{}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (*driverTopic) IsRetryable(error) bool             { return false }
func (*driverTopic) ErrorCode(error) gcerrors.ErrorCode { return gcerrors.Unknown }
func (*driverTopic) Close() error                       { return nil }

type driverSub struct {
	driver.Subscription
	sem chan struct{}
	// Normally this queue would live on a separate server in the cloud.
	q []*driver.Message
}

func NewDriverSub() *driverSub {
	ds := &driverSub{
		sem: make(chan struct{}, 1),
	}
	ds.sem <- struct{}{}
	return ds
}

func (s *driverSub) ReceiveBatch(ctx context.Context, maxMessages int) ([]*driver.Message, error) {
	for {
		select {
		case <-s.sem:
			ms := s.grabQueue(maxMessages)
			if len(ms) != 0 {
				return ms, nil
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *driverSub) grabQueue(maxMessages int) []*driver.Message {
	defer func() { s.sem <- struct{}{} }()
	if len(s.q) > 0 {
		if len(s.q) <= maxMessages {
			ms := s.q
			s.q = nil
			return ms
		}
		ms := s.q[:maxMessages]
		s.q = s.q[maxMessages:]
		return ms
	}
	return nil
}

func (s *driverSub) SendAcks(ctx context.Context, ackIDs []driver.AckID) error {
	return nil
}

func (*driverSub) IsRetryable(error) bool             { return false }
func (*driverSub) ErrorCode(error) gcerrors.ErrorCode { return gcerrors.Internal }
func (*driverSub) CanNack() bool                      { return false }
func (*driverSub) Close() error                       { return nil }

func shutdownTopic(ctx context.Context, t testing.TB, topic *Topic) {
	t.Helper()
	if err := topic.Shutdown(ctx); err != nil {
		t.Errorf("failed to Shutdown topic: %v", err)
	}
}

func shutdownSubscription(ctx context.Context, t testing.TB, sub *Subscription) {
	t.Helper()
	if err := sub.Shutdown(ctx); err != nil {
		t.Errorf("failed to Shutdown subscription: %v", err)
	}
}

func TestSendReceive(t *testing.T) {
	ctx := context.Background()
	ds := NewDriverSub()
	dt := &driverTopic{
		subs: []*driverSub{ds},
	}
	topic := NewTopic(dt, nil)
	defer shutdownTopic(ctx, t, topic)
	m := &Message{LoggableID: "foo", Body: []byte("user signed up")}
	if err := topic.Send(ctx, m); err == nil {
		t.Fatalf("expected a Send with a non-empty LoggableID to fail")
	}
	m.LoggableID = ""
	if err := topic.Send(ctx, m); err != nil {
		t.Fatal(err)
	}

	sub := NewSubscription(ds, nil, nil)
	defer shutdownSubscription(ctx, t, sub)
	m2, err := sub.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(m2.Body) != string(m.Body) {
		t.Fatalf("received message has body %q, want %q", m2.Body, m.Body)
	}
	m2.Ack()
}

func TestConcurrentReceivesGetAllTheMessages(t *testing.T) {
	howManyToSend := int(1e3)
	ctx, cancel := context.WithCancel(context.Background())
	dt := &driverTopic{}

	// wg is used to wait until all messages are received.
	var wg sync.WaitGroup
	wg.Add(howManyToSend)

	// Make a subscription.
	ds := NewDriverSub()
	dt.subs = append(dt.subs, ds)
	s := NewSubscription(ds, nil, nil)
	defer shutdownSubscription(context.Background(), t, s)

	// Start 10 goroutines to receive from it.
	var mu sync.Mutex
	receivedMsgs := make(map[string]bool)
	for range 10 {
		go func() {
			for {
				m, err := s.Receive(ctx)
				if err != nil {
					// Permanent error; ctx cancelled or subscription closed is
					// expected once we've received all the messages.
					mu.Lock()
					n := len(receivedMsgs)
					mu.Unlock()
					if n != howManyToSend {
						t.Errorf("Worker's Receive failed before all messages were received (%d)", n)
					}
					return
				}
				m.Ack()
				mu.Lock()
				receivedMsgs[string(m.Body)] = true
				mu.Unlock()
				wg.Done()
			}
		}()
	}

	// Send messages. Each message has a unique body used as a key to receivedMsgs.
	topic := NewTopic(dt, nil)
	defer shutdownTopic(context.Background(), t, topic)
	for i := range howManyToSend {
		key := fmt.Sprintf("message #%d", i)
		m := &Message{Body: []byte(key)}
		if err := topic.Send(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	// Wait for the goroutines to receive all of the messages, then cancel the
	// ctx so they all exit.
	wg.Wait()
	defer cancel()

	// Check that all the messages were received.
	for i := range howManyToSend {
		key := fmt.Sprintf("message #%d", i)
		if !receivedMsgs[key] {
			t.Errorf("message %q was not received", key)
		}
	}
}

func TestCancelSend(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ds := NewDriverSub()
	dt := &driverTopic{
		subs: []*driverSub{ds},
	}
	topic := NewTopic(dt, nil)
	defer shutdownTopic(context.Background(), t, topic)
	m := &Message{}

	// Intentionally break the driver subscription by acquiring its semaphore.
	// Now topic.Send will have to wait for cancellation.
	<-ds.sem

	cancel()
	if err := topic.Send(ctx, m); err == nil {
		t.Error("got nil, want cancellation error")
	}
}

func TestCancelReceive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ds := NewDriverSub()
	s := NewSubscription(ds, nil, nil)
	defer shutdownSubscription(context.Background(), t, s)
	cancel()
	// Without cancellation, this Receive would hang.
	if _, err := s.Receive(ctx); err == nil {
		t.Error("got nil, want cancellation error")
	}
}

type blockingDriverSub struct {
	driver.Subscription
	inReceiveBatch chan struct{}
}

func (b blockingDriverSub) ReceiveBatch(ctx context.Context, maxMessages int) ([]*driver.Message, error) {
	b.inReceiveBatch <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (blockingDriverSub) CanNack() bool          { return false }
func (blockingDriverSub) IsRetryable(error) bool { return false }
func (blockingDriverSub) Close() error           { return nil }

func TestCancelTwoReceives(t *testing.T) {
	// We want to create the following situation:
	// 1. Goroutine 1 calls Receive, obtains the lock (Subscription.mu),
	//    then releases the lock and calls driver.ReceiveBatch, which hangs.
	// 2. Goroutine 2 calls Receive.
	// 3. The context passed to the Goroutine 2 call is canceled.
	// We expect Goroutine 2's Receive to exit immediately. That won't
	// happen if Receive holds the lock during the call to ReceiveBatch.
	inReceiveBatch := make(chan struct{})
	s := NewSubscription(blockingDriverSub{inReceiveBatch: inReceiveBatch}, nil, nil)
	defer shutdownSubscription(context.Background(), t, s)
	go func() {
		_, err := s.Receive(context.Background())
		// This should happen at the very end of the test, during Shutdown.
		if err != context.Canceled {
			t.Errorf("got %v, want context.Canceled", err)
		}
	}()
	<-inReceiveBatch
	// Give the Receive call time to block on the mutex before timing out.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	errc := make(chan error)
	go func() {
		_, err := s.Receive(ctx)
		errc <- err
	}()
	err := <-errc
	if err != context.DeadlineExceeded {
		t.Errorf("got %v, want context.DeadlineExceeded", err)
	}
}

type secondReceiveBlockedDriverSub struct {
	driver.Subscription
	receiveCounter atomic.Uint64
}

func (s *secondReceiveBlockedDriverSub) ReceiveBatch(ctx context.Context, _ int) ([]*driver.Message, error) {
	// The first request will return a message right away.
	// The second one will block ~forever.
	if n := s.receiveCounter.Add(1); n > 1 {
		<-ctx.Done()
	}
	msg := &driver.Message{Body: fmt.Appendf(nil, "message #%d", s.receiveCounter.Load())}
	return []*driver.Message{msg}, nil
}
func (*secondReceiveBlockedDriverSub) CanNack() bool                                      { return false }
func (*secondReceiveBlockedDriverSub) SendAcks(_ context.Context, _ []driver.AckID) error { return nil }
func (*secondReceiveBlockedDriverSub) IsRetryable(error) bool                             { return false }
func (*secondReceiveBlockedDriverSub) Close() error                                       { return nil }

// TestIndependentBatchReturn verifies that when multiple batch requests are sent,
// as long as one of them succeeds it should not block Subscription.Receive.
func TestIndependentBatchReturn(t *testing.T) {
	s := NewSubscription(
		&secondReceiveBlockedDriverSub{},
		&batcher.Options{MaxBatchSize: 1, MaxHandlers: 2}, // force 2 batches by allowing 2 handlers and 1 msg per batch
		nil,
	)
	ctx := context.Background()
	defer shutdownSubscription(ctx, t, s)

	// Set the batch size to force 2 batches to be called.
	s.runningBatchSize = 2
	ctxTimeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	m, err := s.Receive(ctxTimeout)
	if err != nil {
		t.Fatal("Receive should not fail", err)
		return
	}
	m.Ack()
}

// prefetchDriverSub returns all its messages on the first ReceiveBatch call
// and records what is acked and nacked. If late is set, that call returns only
// once its context is canceled, like a receive still in flight at Shutdown.
type prefetchDriverSub struct {
	driver.Subscription
	canNack bool
	late    bool
	msgs    []*driver.Message

	mu    sync.Mutex
	calls int
	acks  []driver.AckID
	nacks []driver.AckID
}

func (s *prefetchDriverSub) ReceiveBatch(ctx context.Context, _ int) ([]*driver.Message, error) {
	s.mu.Lock()
	s.calls++
	first := s.calls == 1
	s.mu.Unlock()
	if !first || s.late {
		<-ctx.Done()
	}
	if !first {
		return nil, ctx.Err()
	}
	return s.msgs, nil
}

func (s *prefetchDriverSub) SendAcks(_ context.Context, ids []driver.AckID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acks = append(s.acks, ids...)
	return nil
}

func (s *prefetchDriverSub) SendNacks(_ context.Context, ids []driver.AckID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nacks = append(s.nacks, ids...)
	return nil
}

func (s *prefetchDriverSub) CanNack() bool        { return s.canNack }
func (*prefetchDriverSub) IsRetryable(error) bool { return false }
func (*prefetchDriverSub) Close() error           { return nil }

// TestShutdownNacksPrefetched verifies that Shutdown nacks messages that were
// prefetched but never returned by Receive, including ones from a ReceiveBatch
// call still in flight at Shutdown.
func TestShutdownNacksPrefetched(t *testing.T) {
	for _, test := range []struct {
		name          string
		canNack, late bool
		wantAcks      []driver.AckID
		wantNacks     []driver.AckID
	}{
		{name: "queued", canNack: true, wantAcks: []driver.AckID{0}, wantNacks: []driver.AckID{1, 2, 3, 4}},
		{name: "in flight", canNack: true, late: true, wantNacks: []driver.AckID{0, 1, 2, 3, 4}},
		{name: "can't nack", wantAcks: []driver.AckID{0}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			ds := &prefetchDriverSub{canNack: test.canNack, late: test.late}
			for i := 0; i < 5; i++ {
				ds.msgs = append(ds.msgs, &driver.Message{AckID: i, Body: []byte("m")})
			}
			s := NewSubscription(ds, nil, nil)
			if test.late {
				rctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
				if _, err := s.Receive(rctx); err != context.DeadlineExceeded {
					t.Fatalf("Receive: got %v, want context.DeadlineExceeded", err)
				}
			} else {
				m, err := s.Receive(ctx)
				if err != nil {
					t.Fatal(err)
				}
				m.Ack()
			}
			if err := s.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}

			ds.mu.Lock()
			defer ds.mu.Unlock()
			if diff := cmp.Diff(test.wantAcks, ds.acks, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("acks (-want +got):\n%s", diff)
			}
			sortIDs := cmpopts.SortSlices(func(a, b driver.AckID) bool { return a.(int) < b.(int) })
			if diff := cmp.Diff(test.wantNacks, ds.nacks, sortIDs, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("nacks (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRetryTopic(t *testing.T) {
	// Test that Send is retried if the driver returns a retryable error.
	ctx := context.Background()
	ft := &failTopic{}
	topic := NewTopic(ft, nil)
	defer shutdownTopic(ctx, t, topic)
	err := topic.Send(ctx, &Message{})
	if err != nil {
		t.Errorf("Send: got %v, want nil", err)
	}
	if got, want := ft.calls, nRetryCalls+1; got != want {
		t.Errorf("calls: got %d, want %d", got, want)
	}
}

var errRetry = errors.New("retry")

func isRetryable(err error) bool {
	return err == errRetry
}

const nRetryCalls = 2

// failTopic helps test retries for SendBatch.
//
// SendBatch will fail nRetryCall times before succeeding.
type failTopic struct {
	driver.Topic
	calls int
}

func (t *failTopic) SendBatch(ctx context.Context, ms []*driver.Message) error {
	t.calls++
	if t.calls <= nRetryCalls {
		return errRetry
	}
	return nil
}

func (*failTopic) IsRetryable(err error) bool         { return isRetryable(err) }
func (*failTopic) ErrorCode(error) gcerrors.ErrorCode { return gcerrors.Unknown }
func (*failTopic) Close() error                       { return nil }

func TestRetryReceive(t *testing.T) {
	ctx := context.Background()
	fs := &failSub{fail: true}
	sub := NewSubscription(fs, nil, nil)
	defer shutdownSubscription(ctx, t, sub)
	m, err := sub.Receive(ctx)
	if err != nil {
		t.Fatalf("Receive: got %v, want nil", err)
	}
	m.Ack()
	if got, want := fs.calls, nRetryCalls+1; got != want {
		t.Errorf("calls: got %d, want %d", got, want)
	}
}

type surfacingSub struct{ failSub }

func (*surfacingSub) IsRetryable(error) bool                 { return false }
func (*surfacingSub) IsTransientReceiveError(err error) bool { return err == errRetry }
func (*surfacingSub) ErrorCode(error) gcerrors.ErrorCode     { return gcerrors.ResourceExhausted }

func TestSurfaceTransientPrefetchErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		ds := &surfacingSub{failSub{fail: true}}
		sub := NewSubscription(ds, &batcher.Options{MaxHandlers: 2, MaxBatchSize: 2}, nil)
		defer shutdownSubscription(ctx, t, sub)

		// Both calls in one prefetch fail while a message is still buffered.
		sub.runningBatchSize = 4
		sub.q = []*driver.Message{{Body: []byte("a")}, {Body: []byte("b")}}
		for _, want := range []string{"a", "b"} {
			m, err := sub.Receive(ctx)
			if err != nil {
				t.Fatal(err)
			}
			m.Ack()
			if got := string(m.Body); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
			synctest.Wait()
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := sub.Receive(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Receive: %v", err)
		}
		// Report one error for the two failed calls, then let the caller retry.
		_, err := sub.Receive(ctx)
		if !errors.Is(err, ErrTransientReceive) || !errors.Is(err, errRetry) || gcerrors.Code(err) != gcerrors.ResourceExhausted {
			t.Fatalf("got %v, want transient ResourceExhausted wrapping errRetry", err)
		}
		synctest.Wait()
		if ds.calls != 2 {
			t.Fatalf("got %d ReceiveBatch calls before caller retry, want 2", ds.calls)
		}
		m, err := sub.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		m.Ack()
	})
}

type staggeredReceiveSub struct {
	surfacingSub
	started   atomic.Int32
	secondErr chan error
}

func (s *staggeredReceiveSub) ReceiveBatch(ctx context.Context, _ int) ([]*driver.Message, error) {
	switch s.started.Add(1) {
	case 1:
		return nil, errRetry
	case 2:
		select {
		case err := <-s.secondErr:
			return nil, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	default:
		return []*driver.Message{{Body: []byte("ok")}}, nil
	}
}

func TestLateTransientInSamePrefetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		ds := &staggeredReceiveSub{secondErr: make(chan error)}
		sub := NewSubscription(ds, &batcher.Options{MaxHandlers: 2, MaxBatchSize: 1}, nil)
		defer shutdownSubscription(ctx, t, sub)
		sub.runningBatchSize = 2
		if _, err := sub.Receive(ctx); !errors.Is(err, ErrTransientReceive) {
			t.Fatalf("got %v, want a transient error", err)
		}

		// The second call fails after the first error has been consumed.
		ds.secondErr <- errRetry
		synctest.Wait()
		m, err := sub.Receive(ctx)
		if err != nil {
			t.Fatalf("got %v, want a message from the next prefetch", err)
		}
		m.Ack()
	})
}

func TestPermanentErrorTakesPrecedenceOverPendingTransient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		ds := &staggeredReceiveSub{secondErr: make(chan error)}
		sub := NewSubscription(ds, &batcher.Options{MaxHandlers: 2, MaxBatchSize: 1}, nil)
		defer shutdownSubscription(ctx, t, sub)

		// Start a prefetch without consuming the first call's transient error.
		sub.runningBatchSize = 2
		sub.q = []*driver.Message{{Body: []byte("buffered")}}
		m, err := sub.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		m.Ack()
		synctest.Wait()
		if got := len(sub.transientErrs); got != 1 {
			t.Fatalf("got %d pending transient errors, want 1", got)
		}

		// The other call in the same prefetch now fails permanently.
		ds.secondErr <- errDriver
		synctest.Wait()
		for i := range 2 {
			if _, err := sub.Receive(ctx); !errors.Is(err, errDriver) || errors.Is(err, ErrTransientReceive) {
				t.Fatalf("Receive %d: got %v, want permanent driver error", i+1, err)
			}
		}
	})
}

func TestTransientInSeparatePrefetches(t *testing.T) {
	ctx := t.Context()
	ds := &surfacingSub{failSub{fail: true}}
	sub := NewSubscription(ds, &batcher.Options{MaxHandlers: 1, MaxBatchSize: 1}, nil)
	defer shutdownSubscription(ctx, t, sub)
	for i := range nRetryCalls {
		if _, err := sub.Receive(ctx); !errors.Is(err, ErrTransientReceive) {
			t.Fatalf("prefetch %d: got %v, want a transient error", i+1, err)
		}
	}
}

// TestBatchSizeDecay verifies that the batch size decays when no messages are available.
// (see https://github.com/google/go-cloud/issues/2849).
func TestBatchSizeDecays(t *testing.T) {
	ctx := context.Background()
	fs := &failSub{}
	// Allow multiple handlers and cap max batch size to ensure we get concurrency.
	sub := NewSubscription(fs, &batcher.Options{MaxHandlers: 10, MaxBatchSize: 2}, nil)
	defer shutdownSubscription(ctx, t, sub)

	// Records the last batch size.
	var mu sync.Mutex
	lastMaxMessages := 0
	sub.preReceiveBatchHook = func(maxMessages int) {
		mu.Lock()
		defer mu.Unlock()
		lastMaxMessages = maxMessages
	}

	// Do some receives to allow the number of batches to increase past 1.
	for range 100 {
		m, err := sub.Receive(ctx)
		if err != nil {
			t.Fatalf("Receive: got %v, want nil", err)
		}
		m.Ack()
	}

	// Tell the failSub to start returning no messages.
	fs.mu.Lock()
	fs.empty = true
	fs.mu.Unlock()

	mu.Lock()
	highWaterMarkBatchSize := lastMaxMessages
	if lastMaxMessages <= 1 {
		t.Fatal("max messages wasn't greater than 1")
	}
	mu.Unlock()

	// Make a bunch of calls to Receive to drain any outstanding
	// messages, and wait some extra time during which we should
	// continue polling, and the batch size should decay.
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()
		m, err := sub.Receive(ctx)
		if err != nil {
			// Expected: no more messages, and timed out.
			break
		}
		// Drained a message.
		m.Ack()
	}

	// Verify that the batch size decayed.
	mu.Lock()
	if lastMaxMessages >= highWaterMarkBatchSize {
		t.Fatalf("wanted batch size to decay; high water mark was %d, now %d", highWaterMarkBatchSize, lastMaxMessages)
	}
	mu.Unlock()
}

// TestRetryReceiveBatches verifies that batching and retries work without races
// (see https://github.com/google/go-cloud/issues/2676).
func TestRetryReceiveInBatchesDoesntRace(t *testing.T) {
	ctx := context.Background()
	fs := &failSub{}
	// Allow multiple handlers and cap max batch size to ensure we get concurrency.
	sub := NewSubscription(fs, &batcher.Options{MaxHandlers: 10, MaxBatchSize: 2}, nil)
	defer shutdownSubscription(ctx, t, sub)

	// Do some receives to allow the number of batches to increase past 1.
	for range 100 {
		m, err := sub.Receive(ctx)
		if err != nil {
			t.Fatalf("Receive: got %v, want nil", err)
		}
		m.Ack()
	}
	// Tell the failSub to start failing.
	fs.mu.Lock()
	fs.fail = true
	fs.mu.Unlock()

	// This call to Receive should result in nRetryCalls+1 calls to ReceiveBatch for
	// each batch. In the issue noted above, this would cause a race.
	for range 100 {
		m, err := sub.Receive(ctx)
		if err != nil {
			t.Fatalf("Receive: got %v, want nil", err)
		}
		m.Ack()
	}
	// Don't try to verify the exact number of calls, as it is unpredictable
	// based on the timing of the batching.
}

// failSub helps test retries for ReceiveBatch.
//
// Once start=true, ReceiveBatch will fail nRetryCalls times before succeeding.
type failSub struct {
	driver.Subscription
	fail  bool
	empty bool
	calls int
	mu    sync.Mutex
}

func (t *failSub) ReceiveBatch(ctx context.Context, maxMessages int) ([]*driver.Message, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fail {
		t.calls++
		if t.calls <= nRetryCalls {
			return nil, errRetry
		}
	}
	if t.empty {
		t.calls++
		return nil, nil
	}
	return []*driver.Message{{Body: []byte("")}}, nil
}

func (*failSub) SendAcks(ctx context.Context, ackIDs []driver.AckID) error { return nil }
func (*failSub) IsRetryable(err error) bool                                { return isRetryable(err) }
func (*failSub) CanNack() bool                                             { return false }
func (*failSub) Close() error                                              { return nil }

// TODO(jba): add a test for retry of SendAcks.

var errDriver = errors.New("driver error")

type erroringTopic struct {
	driver.Topic
}

func (erroringTopic) SendBatch(context.Context, []*driver.Message) error { return errDriver }
func (erroringTopic) IsRetryable(err error) bool                         { return isRetryable(err) }
func (erroringTopic) ErrorCode(error) gcerrors.ErrorCode                 { return gcerrors.AlreadyExists }
func (erroringTopic) Close() error                                       { return errDriver }

type erroringSubscription struct {
	driver.Subscription
}

func (erroringSubscription) ReceiveBatch(context.Context, int) ([]*driver.Message, error) {
	return nil, errDriver
}

func (erroringSubscription) SendAcks(context.Context, []driver.AckID) error { return errDriver }
func (erroringSubscription) IsRetryable(err error) bool                     { return isRetryable(err) }
func (erroringSubscription) ErrorCode(error) gcerrors.ErrorCode             { return gcerrors.AlreadyExists }
func (erroringSubscription) CanNack() bool                                  { return false }
func (erroringSubscription) Close() error                                   { return errDriver }

// TestErrorsAreWrapped tests that all errors returned from the driver are
// wrapped exactly once by the portable type.
func TestErrorsAreWrapped(t *testing.T) {
	ctx := context.Background()

	verify := func(err error) {
		t.Helper()
		if err == nil {
			t.Errorf("got nil error, wanted non-nil")
			return
		}
		if e, ok := err.(*gcerr.Error); !ok {
			t.Errorf("not wrapped: %v", err)
		} else if !errors.Is(e, errDriver) {
			t.Errorf("got %v for wrapped error, wanted Is(errDriver)", e)
		}
		if s := err.Error(); !strings.HasPrefix(s, "pubsub ") {
			t.Errorf("Error() for wrapped error doesn't start with 'pubsub': prefix: %s", s)
		}
	}

	topic := NewTopic(erroringTopic{}, nil)
	verify(topic.Send(ctx, &Message{}))
	err := topic.Shutdown(ctx)
	verify(err)

	sub := NewSubscription(erroringSubscription{}, nil, nil)
	_, err = sub.Receive(ctx)
	verify(err)
	err = sub.Shutdown(ctx)
	verify(err)
}

// TestOpenTelemetry tests that OpenTelemetry tracing is working correctly.
func TestOpenTelemetry(t *testing.T) {
	ctx := context.Background()

	te := oteltest.NewTestExporter(t, OpenTelemetryViews)
	defer func() {
		if err := te.Shutdown(ctx); err != nil {
			t.Logf("Error shutting down test exporter: %v", err)
		}
	}()

	ds := NewDriverSub()
	dt := &driverTopic{
		subs: []*driverSub{ds},
	}
	topic := NewTopic(dt, nil)
	sub := NewSubscription(ds, nil, nil)
	if err := topic.Send(ctx, &Message{Body: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if err := topic.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	msg, err := sub.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	msg.Ack()
	err = sub.Shutdown(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = sub.Receive(ctx)

	spans := te.GetSpans()
	metrics := te.GetMetrics(ctx)

	diff := oteltest.Diff(spans.Snapshots(), metrics, pkgName, "gocloud.dev/pubsub", []oteltest.Call{
		{Method: "driver.Topic.SendBatch", Code: gcerrors.OK},
		{Method: "Topic.Send", Code: gcerrors.OK},
		{Method: "Topic.Shutdown", Code: gcerrors.OK},
		{Method: "driver.Subscription.ReceiveBatch", Code: gcerrors.OK},
		{Method: "Subscription.Receive", Code: gcerrors.OK},
		{Method: "driver.Subscription.SendAcks", Code: gcerrors.OK},
		{Method: "Subscription.Shutdown", Code: gcerrors.OK},
		{Method: "Subscription.Receive", Code: gcerrors.FailedPrecondition},
	})
	if diff != "" {
		t.Error(diff)
	}
}

func TestURLMux(t *testing.T) {
	ctx := context.Background()

	mux := new(URLMux)
	fake := &fakeOpener{}
	mux.RegisterTopic("foo", fake)
	mux.RegisterTopic("err", fake)
	mux.RegisterSubscription("foo", fake)
	mux.RegisterSubscription("err", fake)

	if diff := cmp.Diff(mux.TopicSchemes(), []string{"err", "foo"}); diff != "" {
		t.Errorf("Schemes: %s", diff)
	}
	if !mux.ValidTopicScheme("foo") || !mux.ValidTopicScheme("err") {
		t.Errorf("ValidTopicScheme didn't return true for valid scheme")
	}
	if mux.ValidTopicScheme("foo2") || mux.ValidTopicScheme("http") {
		t.Errorf("ValidTopicScheme didn't return false for invalid scheme")
	}

	if diff := cmp.Diff(mux.SubscriptionSchemes(), []string{"err", "foo"}); diff != "" {
		t.Errorf("Schemes: %s", diff)
	}
	if !mux.ValidSubscriptionScheme("foo") || !mux.ValidSubscriptionScheme("err") {
		t.Errorf("ValidSubscriptionScheme didn't return true for valid scheme")
	}
	if mux.ValidSubscriptionScheme("foo2") || mux.ValidSubscriptionScheme("http") {
		t.Errorf("ValidSubscriptionScheme didn't return false for invalid scheme")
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
			url:     "bar://myps",
			wantErr: true,
		},
		{
			name:    "func returns error",
			url:     "err://myps",
			wantErr: true,
		},
		{
			name: "no query options",
			url:  "foo://myps",
		},
		{
			name: "empty query options",
			url:  "foo://myps?",
		},
		{
			name: "query options",
			url:  "foo://myps?aAa=bBb&cCc=dDd",
		},
		{
			name: "multiple query options",
			url:  "foo://myps?x=a&x=b&x=c",
		},
		{
			name: "fancy ps name",
			url:  "foo:///foo/bar/baz",
		},
		{
			name: "using api schema prefix",
			url:  "pubsub+foo://foo",
		},
	} {
		t.Run("topic: "+tc.name, func(t *testing.T) {
			_, gotErr := mux.OpenTopic(ctx, tc.url)
			if (gotErr != nil) != tc.wantErr {
				t.Fatalf("got err %v, want error %v", gotErr, tc.wantErr)
			}
			if gotErr != nil {
				return
			}
			if got := fake.u.String(); got != tc.url {
				t.Errorf("got %q want %q", got, tc.url)
			}
			// Repeat with OpenTopicURL.
			parsed, err := url.Parse(tc.url)
			if err != nil {
				t.Fatal(err)
			}
			_, gotErr = mux.OpenTopicURL(ctx, parsed)
			if gotErr != nil {
				t.Fatalf("got err %v, want nil", gotErr)
			}
			if got := fake.u.String(); got != tc.url {
				t.Errorf("got %q want %q", got, tc.url)
			}
		})
		t.Run("subscription: "+tc.name, func(t *testing.T) {
			_, gotErr := mux.OpenSubscription(ctx, tc.url)
			if (gotErr != nil) != tc.wantErr {
				t.Fatalf("got err %v, want error %v", gotErr, tc.wantErr)
			}
			if gotErr != nil {
				return
			}
			if got := fake.u.String(); got != tc.url {
				t.Errorf("got %q want %q", got, tc.url)
			}
			// Repeat with OpenSubscriptionURL.
			parsed, err := url.Parse(tc.url)
			if err != nil {
				t.Fatal(err)
			}
			_, gotErr = mux.OpenSubscriptionURL(ctx, parsed)
			if gotErr != nil {
				t.Fatalf("got err %v, want nil", gotErr)
			}
			if got := fake.u.String(); got != tc.url {
				t.Errorf("got %q want %q", got, tc.url)
			}
		})
	}
}

type fakeOpener struct {
	u *url.URL // last url passed to OpenTopicURL/OpenSubscriptionURL
}

func (o *fakeOpener) OpenTopicURL(ctx context.Context, u *url.URL) (*Topic, error) {
	if u.Scheme == "err" {
		return nil, errors.New("fail")
	}
	o.u = u
	return nil, nil
}

func (o *fakeOpener) OpenSubscriptionURL(ctx context.Context, u *url.URL) (*Subscription, error) {
	if u.Scheme == "err" {
		return nil, errors.New("fail")
	}
	o.u = u
	return nil, nil
}
