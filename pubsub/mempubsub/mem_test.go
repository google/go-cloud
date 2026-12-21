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

package mempubsub

import (
	"context"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"gocloud.dev/pubsub"
	"gocloud.dev/pubsub/driver"
)

func TestReceive(t *testing.T) {
	ctx := context.Background()
	topic := &topic{}
	sub := newSubscription(topic, 3*time.Second)
	if err := topic.SendBatch(ctx, []*driver.Message{
		{Body: []byte("a")},
		{Body: []byte("b")},
		{Body: []byte("c")},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// We should get only two of the published messages.
	msgs := sub.receiveNoWait(now, 2)
	if got, want := len(msgs), 2; got != want {
		t.Fatalf("got %d, want %d", got, want)
	}
	// We should get the remaining message.
	msgs = sub.receiveNoWait(now, 2)
	if got, want := len(msgs), 1; got != want {
		t.Fatalf("got %d, want %d", got, want)
	}
	// Since all the messages are outstanding, we shouldn't get any.
	msgs2 := sub.receiveNoWait(now, 10)
	if got, want := len(msgs2), 0; got != want {
		t.Fatalf("got %d, want %d", got, want)
	}
	// Advance time past expiration, and we should get all the messages again,
	// since we didn't ack any.
	now = now.Add(time.Hour)
	msgs = sub.receiveNoWait(now, 10)
	if got, want := len(msgs), 3; got != want {
		t.Fatalf("got %d, want %d", got, want)
	}
	// Again, since all the messages are outstanding, we shouldn't get any.
	msgs2 = sub.receiveNoWait(now, 10)
	if got, want := len(msgs2), 0; got != want {
		t.Fatalf("got %d, want %d", got, want)
	}
	// Now ack the messages.
	var ackIDs []driver.AckID
	for _, m := range msgs {
		ackIDs = append(ackIDs, m.AckID)
	}
	if err := sub.SendAcks(ctx, ackIDs); err != nil {
		t.Errorf("failed to send Acks: %v", err)
	}
	// They will never be delivered again, even if we wait past the ack deadline.
	now = now.Add(time.Hour)
	msgs = sub.receiveNoWait(now, 10)
	if got, want := len(msgs), 0; got != want {
		t.Fatalf("got %d, want %d", got, want)
	}
}

func TestOpenTopicFromURL(t *testing.T) {
	tests := []struct {
		URL     string
		WantErr bool
	}{
		// OK.
		{"mem://mytopic", false},
		// Invalid parameter.
		{"mem://mytopic?param=value", true},
	}

	ctx := context.Background()
	for _, test := range tests {
		topic, err := pubsub.OpenTopic(ctx, test.URL)
		if (err != nil) != test.WantErr {
			t.Errorf("%s: got error %v, want error %v", test.URL, err, test.WantErr)
		}
		if topic != nil {
			if err := topic.Shutdown(ctx); err != nil {
				t.Errorf("failed to Shutdown: %v", err)
			}
		}
	}
}

func TestOpenSubscriptionFromURL(t *testing.T) {
	tests := []struct {
		URL     string
		WantErr bool
	}{
		// OK.
		{"mem://mytopic", false},
		// OK with ackdeadline
		{"mem://mytopic?ackdeadline=30s", false},
		// Invalid ackdeadline
		{"mem://mytopic?ackdeadline=notaduration", true},
		// Nonexistent topic.
		{"mem://nonexistenttopic", true},
		// Invalid parameter.
		{"mem://myproject/mysub?param=value", true},
	}

	ctx := context.Background()
	if _, err := pubsub.OpenTopic(ctx, "mem://mytopic"); err != nil {
		t.Fatalf("failed to open: %v", err)
	}
	for _, test := range tests {
		sub, err := pubsub.OpenSubscription(ctx, test.URL)
		if (err != nil) != test.WantErr {
			t.Errorf("%s: got error %v, want error %v", test.URL, err, test.WantErr)
		}
		if sub != nil {
			if err := sub.Shutdown(ctx); err != nil {
				t.Errorf("failed to Shutdown: %v", err)
			}
		}
	}
}

func TestSendNoSubs(t *testing.T) {
	// It's OK to send a message to a topic with no subscribers.
	// (But it will log a warning: that is untested.)
	ctx := context.Background()
	topic := NewTopic()
	defer func() {
		if err := topic.Shutdown(ctx); err != nil {
			t.Errorf("failed to Shutdown: %v", err)
		}
	}()
	if err := topic.Send(ctx, &pubsub.Message{Body: []byte("OK")}); err != nil {
		t.Fatal(err)
	}
}

/*
// This test runs forever, so it's commented out. It's useful for playing
// around with batching. Add a Printf in ../pubsub.go that prints the batch size.
func TestReceiveBatching(t *testing.T) {
	ctx := context.Background()
	topic := NewTopic()
	defer topic.Shutdown(ctx)
	sub := NewSubscriptionWithOptions(topic, 10*time.Second, &SubscriptionOptions{ReceiveBatcherOptions: batcher.Options{MaxBatchSize: 10, MaxHandlers: 100}})
	defer sub.Shutdown(ctx)

	// Receive messages as quickly as possible.
	go func() {
		for {
			msg, _ := sub.Receive(ctx)
			if msg != nil {
				msg.Ack()
			}
		}
	}()

	// Send slightly slower than the 250ms Sleep.
	for {
		if err := topic.Send(ctx, &pubsub.Message{Body: []byte("a")}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(333 * time.Millisecond)
	}
	// With the above parameters, ideally the batch size would settle down to around 2.
}
*/

func TestShutdownRemovesSubscription(t *testing.T) {
	// After a Subscription is Shutdown, no one can receive its messages,
	// so the topic must stop storing messages for it.
	ctx := context.Background()
	pt := NewTopic()
	defer func() {
		if err := pt.Shutdown(ctx); err != nil {
			t.Errorf("failed to Shutdown: %v", err)
		}
	}()
	var dt *topic
	if !pt.As(&dt) {
		t.Fatal("As failed")
	}
	keep := NewSubscription(pt, time.Minute)
	defer func() {
		if err := keep.Shutdown(ctx); err != nil {
			t.Errorf("failed to Shutdown: %v", err)
		}
	}()
	for range 3 {
		sub := NewSubscription(pt, time.Minute)
		if err := sub.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := pt.Send(ctx, &pubsub.Message{Body: []byte("a")}); err != nil {
		t.Fatal(err)
	}
	dt.mu.Lock()
	n := len(dt.subs)
	dt.mu.Unlock()
	if n != 1 {
		t.Errorf("topic has %d subscriptions after Shutdown, want 1", n)
	}
	m, err := keep.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	m.Ack()
	if got := string(m.Body); got != "a" {
		t.Errorf("got %q, want %q", got, "a")
	}
}

func TestMessagesDontShareMemory(t *testing.T) {
	// Real services keep their own copy of a message, so neither the sender
	// reusing its buffers after Send nor a receiver changing a received
	// message may change what is delivered later.
	ctx := context.Background()
	pt := NewTopic()
	defer func() {
		if err := pt.Shutdown(ctx); err != nil {
			t.Errorf("failed to Shutdown: %v", err)
		}
	}()
	sub1 := NewSubscription(pt, time.Minute)
	defer func() {
		if err := sub1.Shutdown(ctx); err != nil {
			t.Errorf("failed to Shutdown: %v", err)
		}
	}()
	sub2 := NewSubscription(pt, time.Minute)
	defer func() {
		if err := sub2.Shutdown(ctx); err != nil {
			t.Errorf("failed to Shutdown: %v", err)
		}
	}()

	body := []byte("a")
	md := map[string]string{"k": "v"}
	if err := pt.Send(ctx, &pubsub.Message{Body: body, Metadata: md}); err != nil {
		t.Fatal(err)
	}
	body[0] = 'x'
	md["k"] = "x"

	receive := func(sub *pubsub.Subscription) *pubsub.Message {
		t.Helper()
		m, err := sub.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(m.Body); got != "a" {
			t.Errorf("got body %q, want %q", got, "a")
		}
		if got := m.Metadata["k"]; got != "v" {
			t.Errorf("got metadata %q, want %q", got, "v")
		}
		return m
	}
	m := receive(sub1)
	m.Body[0] = 'y'
	m.Metadata["k"] = "y"
	m.Nack()
	// The redelivered message and the other subscription's copy are unchanged.
	receive(sub1).Ack()
	receive(sub2).Ack()
}

func TestCopyMessage(t *testing.T) {
	// The copy keeps nil and empty Body and Metadata as they were.
	for _, m := range []*driver.Message{
		{AckID: 1, LoggableID: "msg #1"},
		{Body: []byte{}, Metadata: map[string]string{}, AckID: 2, LoggableID: "msg #2"},
		{Body: []byte("a"), Metadata: map[string]string{"k": "v"}, AckID: 3, LoggableID: "msg #3"},
	} {
		if diff := cmp.Diff(m, copyMessage(m)); diff != "" {
			t.Errorf("%s: copyMessage mismatch (-want +got):\n%s", m.LoggableID, diff)
		}
	}
}
