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

package kafkapubsub // import "gocloud.dev/pubsub/kafkapubsub"

// To run these tests against a real Kafka server, run localkafka.sh.
// See https://github.com/spotify/docker-kafka for more on the docker container
// that the script runs.

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/IBM/sarama"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"gocloud.dev/internal/testing/setup"
	"gocloud.dev/pubsub"
	"gocloud.dev/pubsub/driver"
	"gocloud.dev/pubsub/drivertest"
)

var (
	localBrokerAddrs = []string{"localhost:9092"}
	// Makes OpenSubscription wait ~forever until the subscriber has joined the
	// ConsumerGroup. Messages sent to the topic before the subscriber has joined
	// won't be received.
	subscriptionOptions = &SubscriptionOptions{WaitForJoin: 24 * time.Hour}
)

type harness struct {
	uniqueID  int
	numSubs   uint32
	numTopics uint32
}

func newHarness(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
	if !setup.HasDockerTestEnvironment() {
		t.Skip("Skipping Kafka tests since the Kafka server is not available")
	}
	return &harness{uniqueID: rand.Int()}, nil
}

func createKafkaTopic(topicName string, partitions int32) (func(), error) {
	// Create the topic.
	config := MinimalConfig()
	admin, err := sarama.NewClusterAdmin(localBrokerAddrs, config)
	if err != nil {
		return func() {}, err
	}
	close1 := func() { admin.Close() }

	topicDetail := &sarama.TopicDetail{
		NumPartitions:     partitions,
		ReplicationFactor: 1,
	}
	if err := admin.CreateTopic(topicName, topicDetail, false); err != nil {
		return close1, err
	}
	close2 := func() {
		admin.DeleteTopic(topicName)
		close1()
	}
	return close2, nil
}

func (h *harness) CreateTopic(ctx context.Context, testName string) (driver.Topic, func(), error) {
	topicName := fmt.Sprintf("%s-topic-%d-%d", sanitize(testName), h.uniqueID, atomic.AddUint32(&h.numTopics, 1))
	cleanup, err := createKafkaTopic(topicName, 1)
	if err != nil {
		return nil, cleanup, err
	}

	// Open it.
	dt, err := openTopic(localBrokerAddrs, MinimalConfig(), topicName, nil)
	if err != nil {
		return nil, cleanup, err
	}
	return dt, cleanup, nil
}

func (h *harness) MakeNonexistentTopic(ctx context.Context) (driver.Topic, error) {
	return openTopic(localBrokerAddrs, MinimalConfig(), "nonexistent-topic", nil)
}

func (h *harness) CreateSubscription(ctx context.Context, dt driver.Topic, testName string) (driver.Subscription, func(), error) {
	groupID := fmt.Sprintf("%s-sub-%d-%d", sanitize(testName), h.uniqueID, atomic.AddUint32(&h.numSubs, 1))
	ds, err := openSubscription(localBrokerAddrs, MinimalConfig(), groupID, []string{dt.(*topic).topicName}, subscriptionOptions)
	return ds, func() {}, err
}

func (h *harness) MakeNonexistentSubscription(ctx context.Context) (driver.Subscription, func(), error) {
	ds, err := openSubscription(localBrokerAddrs, MinimalConfig(), "unused-group", []string{"nonexistent-topic"}, subscriptionOptions)
	return ds, func() {}, err
}

func (h *harness) Close() {}

func (h *harness) MaxBatchSizes() (int, int) { return sendBatcherOpts.MaxBatchSize, 0 }

func (*harness) SupportsMultipleSubscriptions() bool { return true }

func TestConformance(t *testing.T) {
	asTests := []drivertest.AsTest{asTest{}}
	drivertest.RunConformanceTests(t, newHarness, asTests)
}

type asTest struct{}

func (asTest) Name() string {
	return "kafka"
}

func (asTest) TopicCheck(topic *pubsub.Topic) error {
	var sp sarama.SyncProducer
	if !topic.As(&sp) {
		return fmt.Errorf("cast failed for %T", sp)
	}
	return nil
}

func (asTest) SubscriptionCheck(sub *pubsub.Subscription) error {
	var cg sarama.ConsumerGroup
	if !sub.As(&cg) {
		return fmt.Errorf("cast failed for %T", cg)
	}
	var cgs sarama.ConsumerGroupSession
	if !sub.As(&cgs) {
		return fmt.Errorf("cast failed for %T", cgs)
	}
	return nil
}

func (asTest) TopicErrorCheck(t *pubsub.Topic, err error) error {
	var pe sarama.ProducerErrors
	if !t.ErrorAs(err, &pe) {
		return fmt.Errorf("failed to convert %w (%T)", err, err)
	}
	if !errors.As(err, &pe) {
		return fmt.Errorf("failed to use errors.As to convert %w (%T)", err, err)
	}
	return nil
}

func (asTest) SubscriptionErrorCheck(s *pubsub.Subscription, err error) error {
	var ke sarama.KError
	if !s.ErrorAs(err, &ke) {
		return fmt.Errorf("failed to convert %w (%T)", err, err)
	}
	if !errors.As(err, &ke) {
		return fmt.Errorf("failed to use errors.As to convert %w (%T)", err, err)
	}
	return nil
}

func (asTest) MessageCheck(m *pubsub.Message) error {
	var cm *sarama.ConsumerMessage
	if !m.As(&cm) {
		return fmt.Errorf("cast failed for %T", cm)
	}
	return nil
}

func (asTest) BeforeSend(as func(any) bool) error {
	var pm *sarama.ProducerMessage
	if !as(&pm) {
		return fmt.Errorf("cast failed for %T", &pm)
	}
	return nil
}

func (asTest) AfterSend(as func(any) bool) error {
	return nil
}

// TestKafkaKey tests sending/receiving a message with the Kafka message key set.
func TestKafkaKey(t *testing.T) {
	if !setup.HasDockerTestEnvironment() {
		t.Skip("Skipping Kafka tests since the Kafka server is not available")
	}
	const (
		keyName  = "kafkakey"
		keyValue = "kafkakeyvalue"
	)
	uniqueID := rand.Int()
	ctx := context.Background()

	topicName := fmt.Sprintf("%s-topic-%d", sanitize(t.Name()), uniqueID)
	topicCleanup, err := createKafkaTopic(topicName, 1)
	defer topicCleanup()
	if err != nil {
		t.Fatal(err)
	}
	topic, err := OpenTopic(localBrokerAddrs, MinimalConfig(), topicName, &TopicOptions{KeyName: keyName})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := topic.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()

	groupID := fmt.Sprintf("%s-sub-%d", sanitize(t.Name()), uniqueID)
	subOpts := *subscriptionOptions
	subOpts.KeyName = keyName
	sub, err := OpenSubscription(localBrokerAddrs, MinimalConfig(), groupID, []string{topicName}, &subOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := sub.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()

	m := &pubsub.Message{
		Metadata: map[string]string{
			"foo":   "bar",
			keyName: keyValue,
		},
		Body: []byte("hello world"),
		BeforeSend: func(as func(any) bool) error {
			// Verify that the Key field was set correctly on the outgoing Kafka
			// message.
			var pm *sarama.ProducerMessage
			if !as(&pm) {
				return errors.New("failed to convert to ProducerMessage")
			}
			gotKeyBytes, err := pm.Key.Encode()
			if err != nil {
				return fmt.Errorf("failed to Encode Kafka Key: %w", err)
			}
			if gotKey := string(gotKeyBytes); gotKey != keyValue {
				return errors.New("Kafka key wasn't set appropriately")
			}
			return nil
		},
	}
	err = topic.Send(ctx, m)
	if err != nil {
		t.Fatal(err)
	}

	// The test will hang here if the message isn't available, so use a shorter timeout.
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	got, err := sub.Receive(ctx2)
	if err != nil {
		t.Fatal(err)
	}
	got.Ack()

	m.BeforeSend = nil // don't expect this in the received message
	m.LoggableID = keyValue
	if diff := cmp.Diff(got, m, cmpopts.IgnoreUnexported(pubsub.Message{})); diff != "" {
		t.Errorf("got\n%v\nwant\n%v\ndiff\n%v", got, m, diff)
	}

	// Verify that Key was set in the received Kafka message via As.
	var cm *sarama.ConsumerMessage
	if !got.As(&cm) {
		t.Fatal("failed to get message As ConsumerMessage")
	}
	if gotKey := string(cm.Key); gotKey != keyValue {
		t.Errorf("got key %q want %q", gotKey, keyValue)
	}
}

// TestMultiplePartionsWithRebalancing tests use of a topic with multiple
// partitions, including the rebalancing that happens when a new consumer
// appears in the group.
func TestMultiplePartionsWithRebalancing(t *testing.T) {
	if !setup.HasDockerTestEnvironment() {
		t.Skip("Skipping Kafka tests since the Kafka server is not available")
	}
	const (
		keyName   = "kafkakey"
		nMessages = 10
	)
	uniqueID := rand.Int()
	ctx := context.Background()

	// Create a topic with 10 partitions. Using 10 instead of just 2 because
	// that also tests having multiple claims.
	topicName := fmt.Sprintf("%s-topic-%d", sanitize(t.Name()), uniqueID)
	topicCleanup, err := createKafkaTopic(topicName, 10)
	defer topicCleanup()
	if err != nil {
		t.Fatal(err)
	}
	topic, err := OpenTopic(localBrokerAddrs, MinimalConfig(), topicName, &TopicOptions{KeyName: keyName})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := topic.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()

	// Open a subscription.
	groupID := fmt.Sprintf("%s-sub-%d", sanitize(t.Name()), uniqueID)
	subOpts := *subscriptionOptions
	subOpts.KeyName = keyName
	sub, err := OpenSubscription(localBrokerAddrs, MinimalConfig(), groupID, []string{topicName}, &subOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := sub.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()

	// Send some messages.
	send := func() {
		for i := 0; i < nMessages; i++ {
			m := &pubsub.Message{
				Metadata: map[string]string{
					keyName: fmt.Sprintf("key%d", i),
				},
				Body: []byte("hello world"),
			}
			if err := topic.Send(ctx, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	send()

	// Receive the messages via the subscription.
	got := make(chan int)
	done := make(chan error)
	read := func(ctx context.Context, subNum int, sub *pubsub.Subscription) {
		for {
			m, err := sub.Receive(ctx)
			if err != nil {
				if err == context.Canceled {
					// Expected after all messages are received, no error.
					done <- nil
				} else {
					done <- err
				}
				return
			}
			m.Ack()
			got <- subNum
		}
	}
	// The test will hang here if the messages aren't available, so use a shorter
	// timeout.
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	go read(ctx2, 0, sub)
	for i := 0; i < nMessages; i++ {
		select {
		case <-got:
		case err := <-done:
			// Premature error.
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// Add another subscription to the same group. Kafka will rebalance the
	// consumer group, causing the Cleanup/Setup/ConsumeClaim loop. Each of the
	// two subscriptions should get claims for 50% of the partitions.
	sub2, err := OpenSubscription(localBrokerAddrs, MinimalConfig(), groupID, []string{topicName}, &subOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := sub2.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()

	// Send and receive some messages.
	// Now both subscriptions should get some messages.
	send()

	// The test will hang here if the message isn't available, so use a shorter timeout.
	ctx3, cancel := context.WithTimeout(ctx, 30*time.Second)
	go read(ctx3, 0, sub)
	go read(ctx3, 1, sub2)
	counts := []int{0, 0}
	for i := 0; i < nMessages; i++ {
		select {
		case sub := <-got:
			counts[sub]++
		case err := <-done:
			// Premature error.
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	cancel()
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if counts[0] == 0 || counts[1] == 0 {
		t.Errorf("one of the partitioned subscriptions didn't get any messages: %v", counts)
	}
}

func sanitize(testName string) string {
	return strings.Replace(testName, "/", "_", -1)
}

func BenchmarkKafka(b *testing.B) {
	ctx := context.Background()
	uniqueID := rand.Int()

	// Create the topic.
	topicName := fmt.Sprintf("%s-topic-%d", b.Name(), uniqueID)
	cleanup, err := createKafkaTopic(topicName, 1)
	defer cleanup()
	if err != nil {
		b.Fatal(err)
	}

	topic, err := OpenTopic(localBrokerAddrs, MinimalConfig(), topicName, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer topic.Shutdown(ctx)

	groupID := fmt.Sprintf("%s-subscription-%d", b.Name(), uniqueID)
	sub, err := OpenSubscription(localBrokerAddrs, MinimalConfig(), groupID, []string{topicName}, subscriptionOptions)
	if err != nil {
		b.Fatal(err)
	}
	defer sub.Shutdown(ctx)

	drivertest.RunBenchmarks(b, topic, sub)
}

func TestOpenTopicFromURL(t *testing.T) {
	t.Setenv("KAFKA_BROKERS", "localhost:10000")

	tests := []struct {
		URL     string
		WantErr bool
	}{
		// OK.
		{"kafka://mytopic", false},
		// OK, specifying key_name.
		{"kafka://mytopic?key_name=x-partition-key", false},
		// Invalid key_name value.
		{"kafka://mytopic?key_name=", true},
		// Invalid parameter.
		{"kafka://mytopic?param=value", true},
	}

	ctx := context.Background()
	for _, test := range tests {
		topic, err := pubsub.OpenTopic(ctx, test.URL)
		if err != nil && errors.Is(err, sarama.ErrOutOfBrokers) {
			// Since we don't have a real kafka broker to talk to, we will always get an error when
			// opening a topic. This test is checking specifically for query parameter usage, so
			// we treat the "no brokers" error message as a nil error.
			err = nil
		}

		if (err != nil) != test.WantErr {
			t.Errorf("%s: got error %v, want error %v", test.URL, err, test.WantErr)
		}
		if topic != nil {
			topic.Shutdown(ctx)
		}
	}
}

func TestOpenSubscriptionFromURL(t *testing.T) {
	t.Setenv("KAFKA_BROKERS", "localhost:10000")

	tests := []struct {
		URL     string
		WantErr bool
	}{
		// OK.
		{"kafka://mygroup?topic=mytopic", false},
		// OK, specifying initial offset.
		{"kafka://mygroup?topic=mytopic&offset=oldest", false},
		{"kafka://mygroup?topic=mytopic&offset=newest", false},
		// Invalid offset specified.
		{"kafka://mygroup?topic=mytopic&offset=value", true},
		// Invalid parameter.
		{"kafka://mygroup?topic=mytopic&param=value", true},
	}

	ctx := context.Background()

	for _, test := range tests {
		sub, err := pubsub.OpenSubscription(ctx, test.URL)
		if err != nil && errors.Is(err, sarama.ErrOutOfBrokers) {
			// Since we don't have a real kafka broker to talk to, we will always get an error when
			// opening a subscription. This test is checking specifically for query parameter usage, so
			// we treat the "no brokers" error message as a nil error.
			err = nil
		}

		if (err != nil) != test.WantErr {
			t.Errorf("%s: got error %v, want error %v", test.URL, err, test.WantErr)
		}
		if sub != nil {
			sub.Shutdown(ctx)
		}
	}
}

// TestURLOpenerDoesNotShareParameters verifies that query parameters only
// apply to the URL they are in, not to URLs opened later.
func TestURLOpenerDoesNotShareParameters(t *testing.T) {
	ctx := context.Background()
	// There's no broker here, so opening fails, but only after the query
	// parameters have been processed.
	o := &URLOpener{Brokers: []string{"localhost:10000"}, Config: MinimalConfig()}

	u, err := url.Parse("kafka://mytopic?key_name=x-partition-key")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.OpenTopicURL(ctx, u); !errors.Is(err, sarama.ErrOutOfBrokers) {
		t.Fatalf("%s: got error %v, want %v", u, err, sarama.ErrOutOfBrokers)
	}
	if got := o.TopicOptions.KeyName; got != "" {
		t.Errorf("%s: changed the opener's KeyName to %q", u, got)
	}

	want := o.Config.Consumer.Offsets.Initial
	for _, offset := range []string{"oldest", "newest"} {
		u, err := url.Parse("kafka://mygroup?topic=mytopic&offset=" + offset)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.OpenSubscriptionURL(ctx, u); !errors.Is(err, sarama.ErrOutOfBrokers) {
			t.Fatalf("%s: got error %v, want %v", u, err, sarama.ErrOutOfBrokers)
		}
		if got := o.Config.Consumer.Offsets.Initial; got != want {
			t.Errorf("%s: changed the opener's initial offset to %d, want %d", u, got, want)
		}
	}

	// An invalid offset is an error, even without a config.
	u, err = url.Parse("kafka://mygroup?topic=mytopic&offset=bogus")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&URLOpener{Brokers: o.Brokers}).OpenSubscriptionURL(ctx, u); err == nil {
		t.Errorf("%s: got no error", u)
	}
}

// TestOpenSubscriptionURLOffsets verifies that a subscription opened with
// offset=oldest gets existing messages when another one is opened with
// offset=newest right after it.
func TestOpenSubscriptionURLOffsets(t *testing.T) {
	if !setup.HasDockerTestEnvironment() {
		t.Skip("Skipping Kafka tests since the Kafka server is not available")
	}
	uniqueID := rand.Int()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	topicName := fmt.Sprintf("%s-topic-%d", sanitize(t.Name()), uniqueID)
	topicCleanup, err := createKafkaTopic(topicName, 1)
	defer topicCleanup()
	if err != nil {
		t.Fatal(err)
	}
	topic, err := OpenTopic(localBrokerAddrs, MinimalConfig(), topicName, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = topic.Shutdown(ctx) }()
	if err := topic.Send(ctx, &pubsub.Message{Body: []byte("hello world")}); err != nil {
		t.Fatal(err)
	}

	o := &URLOpener{Brokers: localBrokerAddrs, Config: MinimalConfig()}
	open := func(offset string) *pubsub.Subscription {
		t.Helper()
		u, err := url.Parse(fmt.Sprintf("kafka://%s-%d?topic=%s&offset=%s", offset, uniqueID, topicName, offset))
		if err != nil {
			t.Fatal(err)
		}
		sub, err := o.OpenSubscriptionURL(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		return sub
	}
	oldest := open("oldest")
	defer func() { _ = oldest.Shutdown(ctx) }()
	newest := open("newest")
	defer func() { _ = newest.Shutdown(ctx) }()

	m, err := oldest.Receive(ctx)
	if err != nil {
		t.Fatalf("offset=oldest subscription didn't get the existing message: %v", err)
	}
	m.Ack()
}

// TestReceiveAfterMessagesDeleted verifies that a subscription continues with
// the oldest available message if Kafka deletes the messages it would have
// fetched next, as it does when their retention time is over.
func TestReceiveAfterMessagesDeleted(t *testing.T) {
	if !setup.HasDockerTestEnvironment() {
		t.Skip("Skipping Kafka tests since the Kafka server is not available")
	}
	const nMessages = 50
	uniqueID := rand.Int()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	topicName := fmt.Sprintf("%s-topic-%d", sanitize(t.Name()), uniqueID)
	topicCleanup, err := createKafkaTopic(topicName, 1)
	defer topicCleanup()
	if err != nil {
		t.Fatal(err)
	}
	topic, err := OpenTopic(localBrokerAddrs, MinimalConfig(), topicName, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = topic.Shutdown(ctx) }()
	for i := range nMessages {
		if err := topic.Send(ctx, &pubsub.Message{Body: fmt.Append(nil, i)}); err != nil {
			t.Fatal(err)
		}
	}

	config := MinimalConfig()
	config.Consumer.Offsets.Initial = sarama.OffsetOldest
	// Fetch one message at a time, so that most of them are still in Kafka when
	// they are deleted.
	config.Consumer.Fetch.Default = 1
	config.ChannelBufferSize = 1
	groupID := fmt.Sprintf("%s-sub-%d", sanitize(t.Name()), uniqueID)
	sub, err := OpenSubscription(localBrokerAddrs, config, groupID, []string{topicName}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Shutdown(ctx) }()
	m, err := sub.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	m.Ack()

	// Delete all messages except the last one.
	admin, err := sarama.NewClusterAdmin(localBrokerAddrs, MinimalConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	if err := admin.DeleteRecords(topicName, map[int32]int64{0: nMessages - 1}); err != nil {
		t.Fatal(err)
	}

	want := fmt.Sprint(nMessages - 1)
	for got := ""; got != want; {
		m, err := sub.Receive(ctx)
		if err != nil {
			t.Fatalf("didn't get the last message: %v", err)
		}
		got = string(m.Body)
		m.Ack()
	}
}

type fakeSession struct {
	sarama.ConsumerGroupSession
	ctx context.Context
}

func (s *fakeSession) Claims() map[string][]int32 { return map[string][]int32{"topic": {0, 1}} }
func (s *fakeSession) Context() context.Context   { return s.ctx }

type fakeClaim struct {
	sarama.ConsumerGroupClaim
	messages chan *sarama.ConsumerMessage
}

func (c *fakeClaim) Messages() <-chan *sarama.ConsumerMessage { return c.messages }

// TestClosedClaim verifies that ConsumeClaim returns if sarama closes the
// claim's Messages channel during a session, as sarama requires, and that
// ReceiveBatch still gets messages from other claims.
func TestClosedClaim(t *testing.T) {
	for _, resetOffsets := range []bool{true, false} {
		t.Run(fmt.Sprintf("ResetInvalidOffsets=%v", resetOffsets), func(t *testing.T) {
			testClosedClaim(t, resetOffsets)
		})
	}
}

func testClosedClaim(t *testing.T, resetOffsets bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{ctx: ctx}
	sub := &subscription{closeCh: make(chan struct{}), resetOffsets: resetOffsets}
	if err := sub.Setup(sess); err != nil {
		t.Fatal(err)
	}

	var claims [2]*fakeClaim
	var returned [2]chan error
	for i := range claims {
		claims[i] = &fakeClaim{messages: make(chan *sarama.ConsumerMessage, 1)}
		returned[i] = make(chan error, 1)
		go func() { returned[i] <- sub.ConsumeClaim(sess, claims[i]) }()
	}
	// Wait until ReceiveBatch uses both claims.
	for i, c := range claims {
		c.messages <- &sarama.ConsumerMessage{Partition: int32(i)}
	}
	for n := 0; n < len(claims); {
		msgs, err := sub.ReceiveBatch(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		n += len(msgs)
	}

	close(claims[0].messages)
	if msgs, err := sub.ReceiveBatch(ctx, 1); err != nil || len(msgs) != 0 {
		t.Fatalf("got %d messages and error %v, want none", len(msgs), err)
	}
	if resetOffsets {
		select {
		case err := <-returned[0]:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ConsumeClaim didn't return after its Messages channel was closed")
		}
	}

	claims[1].messages <- &sarama.ConsumerMessage{Partition: 1, Value: []byte("hello")}
	msgs, err := sub.ReceiveBatch(ctx, 1)
	if err != nil || len(msgs) != 1 || string(msgs[0].Body) != "hello" {
		t.Errorf("got messages %v and error %v, want the message of the other claim", msgs, err)
	}
	// ConsumeClaim must not return for the other claim, nor, without
	// ResetInvalidOffsets, for the closed one, because that ends the session.
	select {
	case <-returned[0]:
		t.Error("ConsumeClaim returned for the closed claim")
	case <-returned[1]:
		t.Error("ConsumeClaim returned for a claim that is still open")
	default:
	}
}
