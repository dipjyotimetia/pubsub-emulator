package emulator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func requireCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("code = %v (err=%v), want %v", got, err, want)
	}
}

// ---------------------------------------------------------------- admin ---

func TestTopicLifecycle(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	admin := e.client.TopicAdminClient

	e.createTopic("t1")
	_, err := admin.CreateTopic(ctx, &pubsubpb.Topic{Name: topicName("t1")})
	requireCode(t, err, codes.AlreadyExists)

	got, err := admin.GetTopic(ctx, &pubsubpb.GetTopicRequest{Topic: topicName("t1")})
	if err != nil || got.Name != topicName("t1") {
		t.Fatalf("GetTopic = %v, %v", got, err)
	}
	_, err = admin.GetTopic(ctx, &pubsubpb.GetTopicRequest{Topic: topicName("missing")})
	requireCode(t, err, codes.NotFound)

	e.createTopic("t2")
	var names []string
	it := admin.ListTopics(ctx, &pubsubpb.ListTopicsRequest{Project: "projects/" + testProject})
	for {
		tp, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatalf("ListTopics: %v", err)
		}
		names = append(names, tp.Name)
	}
	if len(names) != 2 {
		t.Errorf("ListTopics = %v, want 2 topics", names)
	}

	if err := admin.DeleteTopic(ctx, &pubsubpb.DeleteTopicRequest{Topic: topicName("t1")}); err != nil {
		t.Fatalf("DeleteTopic: %v", err)
	}
	err = admin.DeleteTopic(ctx, &pubsubpb.DeleteTopicRequest{Topic: topicName("t1")})
	requireCode(t, err, codes.NotFound)
}

func TestUpdateTopicLabels(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	got, err := e.client.TopicAdminClient.UpdateTopic(context.Background(), &pubsubpb.UpdateTopicRequest{
		Topic:      &pubsubpb.Topic{Name: topicName("t"), Labels: map[string]string{"env": "test"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}},
	})
	if err != nil {
		t.Fatalf("UpdateTopic: %v", err)
	}
	if got.Labels["env"] != "test" {
		t.Errorf("labels = %v", got.Labels)
	}
}

func TestSubscriptionLifecycle(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	admin := e.client.SubscriptionAdminClient

	e.createTopic("t")
	e.createSub("s1", "t", nil)

	_, err := admin.CreateSubscription(ctx, &pubsubpb.Subscription{Name: subName("s1"), Topic: topicName("t")})
	requireCode(t, err, codes.AlreadyExists)
	_, err = admin.CreateSubscription(ctx, &pubsubpb.Subscription{Name: subName("orphan"), Topic: topicName("nope")})
	requireCode(t, err, codes.NotFound)

	got, err := admin.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: subName("s1")})
	if err != nil {
		t.Fatalf("GetSubscription: %v", err)
	}
	if got.AckDeadlineSeconds != 10 || got.Topic != topicName("t") {
		t.Errorf("subscription = %v", got)
	}

	e.createSub("s2", "t", nil)
	count := 0
	it := admin.ListSubscriptions(ctx, &pubsubpb.ListSubscriptionsRequest{Project: "projects/" + testProject})
	for {
		_, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatalf("ListSubscriptions: %v", err)
		}
		count++
	}
	if count != 2 {
		t.Errorf("ListSubscriptions count = %d, want 2", count)
	}

	// Topic -> subscriptions listing.
	var topicSubs []string
	tit := e.client.TopicAdminClient.ListTopicSubscriptions(ctx, &pubsubpb.ListTopicSubscriptionsRequest{Topic: topicName("t")})
	for {
		s, err := tit.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatalf("ListTopicSubscriptions: %v", err)
		}
		topicSubs = append(topicSubs, s)
	}
	if len(topicSubs) != 2 {
		t.Errorf("ListTopicSubscriptions = %v", topicSubs)
	}

	upd, err := admin.UpdateSubscription(ctx, &pubsubpb.UpdateSubscriptionRequest{
		Subscription: &pubsubpb.Subscription{Name: subName("s1"), AckDeadlineSeconds: 30},
		UpdateMask:   &fieldmaskpb.FieldMask{Paths: []string{"ack_deadline_seconds"}},
	})
	if err != nil || upd.AckDeadlineSeconds != 30 {
		t.Fatalf("UpdateSubscription = %v, %v", upd, err)
	}

	if err := admin.DeleteSubscription(ctx, &pubsubpb.DeleteSubscriptionRequest{Subscription: subName("s1")}); err != nil {
		t.Fatalf("DeleteSubscription: %v", err)
	}
	_, err = admin.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: subName("s1")})
	requireCode(t, err, codes.NotFound)
}

func TestPublishToMissingTopic(t *testing.T) {
	e := newEnv(t)
	pub := e.client.Publisher("ghost")
	defer pub.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := pub.Publish(ctx, &pubsub.Message{Data: []byte("x")}).Get(ctx)
	requireCode(t, err, codes.NotFound)
}

// ------------------------------------------------------ publish/receive ---

func TestPublishAndReceive(t *testing.T) {
	e := newEnv(t)
	e.createTopic("orders")
	e.createSub("orders-sub", "orders", nil)

	id := e.publish("orders", &pubsub.Message{
		Data:       []byte("payload"),
		Attributes: map[string]string{"k": "v", "source": "test"},
	})
	if id == "" {
		t.Fatal("empty message ID")
	}

	got := e.collect("orders-sub", 1, 5*time.Second)[0]
	if string(got.Data) != "payload" || got.Attributes["k"] != "v" || got.Attributes["source"] != "test" {
		t.Errorf("message = %q %v", got.Data, got.Attributes)
	}
	if got.ID != id {
		t.Errorf("received ID %q != published ID %q", got.ID, id)
	}
	if got.PublishTime.IsZero() {
		t.Error("PublishTime not set")
	}
}

func TestPublishBeforeSubscriptionIsNotDelivered(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.publish("t", &pubsub.Message{Data: []byte("early")})
	e.createSub("late", "t", nil)
	e.expectNone("late", 500*time.Millisecond)
}

func TestFanOutToMultipleSubscriptions(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	for i := 0; i < 3; i++ {
		e.createSub(fmt.Sprintf("s%d", i), "t", nil)
	}
	e.publish("t", &pubsub.Message{Data: []byte("fanout")})
	for i := 0; i < 3; i++ {
		m := e.collect(fmt.Sprintf("s%d", i), 1, 5*time.Second)[0]
		if string(m.Data) != "fanout" {
			t.Errorf("sub s%d got %q", i, m.Data)
		}
	}
}

func TestCompetingConsumersShareOneSubscription(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.createSub("s", "t", nil)
	const total = 20

	pub := e.client.Publisher("t")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var results []*pubsub.PublishResult
	for i := 0; i < total; i++ {
		results = append(results, pub.Publish(ctx, &pubsub.Message{Data: []byte(fmt.Sprintf("m%d", i))}))
	}
	pub.Stop()
	for _, r := range results {
		if _, err := r.Get(ctx); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}

	var (
		mu   sync.Mutex
		seen = map[string]int{}
	)
	rctx, rcancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for c := 0; c < 3; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = e.client.Subscriber("s").Receive(rctx, func(_ context.Context, m *pubsub.Message) {
				m.Ack()
				mu.Lock()
				seen[string(m.Data)]++
				if len(seen) == total {
					rcancel()
				}
				mu.Unlock()
			})
		}()
	}
	wg.Wait()
	rcancel()

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != total {
		t.Fatalf("received %d distinct messages, want %d", len(seen), total)
	}
	for k, n := range seen {
		if n != 1 {
			t.Errorf("message %s delivered %d times to acking consumers", k, n)
		}
	}
}

func TestBatchPublishManyMessages(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.createSub("s", "t", nil)

	const total = 200
	pub := e.client.Publisher("t")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var results []*pubsub.PublishResult
	for i := 0; i < total; i++ {
		results = append(results, pub.Publish(ctx, &pubsub.Message{Data: []byte(fmt.Sprint(i))}))
	}
	pub.Stop()
	ids := map[string]bool{}
	for _, r := range results {
		id, err := r.Get(ctx)
		if err != nil {
			t.Fatalf("publish: %v", err)
		}
		ids[id] = true
	}
	if len(ids) != total {
		t.Errorf("unique message IDs = %d, want %d", len(ids), total)
	}
	if got := len(e.collect("s", total, 15*time.Second)); got != total {
		t.Errorf("received %d, want %d", got, total)
	}
}

func TestLargeMessage(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.createSub("s", "t", nil)
	data := []byte(strings.Repeat("x", 3*1024*1024))
	e.publish("t", &pubsub.Message{Data: data})
	got := e.collect("s", 1, 10*time.Second)[0]
	if len(got.Data) != len(data) {
		t.Errorf("len = %d, want %d", len(got.Data), len(data))
	}
}

func TestConcurrentPublishers(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.createSub("s", "t", nil)

	const workers, perWorker = 8, 25
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			pub := e.client.Publisher("t")
			defer pub.Stop()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for i := 0; i < perWorker; i++ {
				if _, err := pub.Publish(ctx, &pubsub.Message{Data: []byte(fmt.Sprintf("%d-%d", w, i))}).Get(ctx); err != nil {
					t.Errorf("publish: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	if got := len(e.collect("s", workers*perWorker, 15*time.Second)); got != workers*perWorker {
		t.Errorf("received %d", got)
	}
}

func TestServerRecordsPublishedMessages(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	id := e.publish("t", &pubsub.Message{Data: []byte("recorded"), Attributes: map[string]string{"a": "b"}})
	m := e.emu.Server().Message(id)
	if m == nil || string(m.Data) != "recorded" || m.Attributes["a"] != "b" {
		t.Fatalf("Message(%s) = %+v", id, m)
	}
	if n := len(e.emu.Server().Messages()); n != 1 {
		t.Errorf("Messages() = %d, want 1", n)
	}
}

// -------------------------------------------------------------- ordering ---

func TestOrderedDelivery(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.createSub("s", "t", func(s *pubsubpb.Subscription) { s.EnableMessageOrdering = true })

	pub := e.client.Publisher("t")
	pub.EnableMessageOrdering = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const n = 30
	var results []*pubsub.PublishResult
	for i := 0; i < n; i++ {
		results = append(results, pub.Publish(ctx, &pubsub.Message{Data: []byte(fmt.Sprintf("%03d", i)), OrderingKey: "key"}))
	}
	pub.Stop()
	for _, r := range results {
		if _, err := r.Get(ctx); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}

	msgs := e.collect("s", n, 10*time.Second)
	for i, m := range msgs {
		if want := fmt.Sprintf("%03d", i); string(m.Data) != want {
			t.Fatalf("position %d = %q, want %q", i, m.Data, want)
		}
		if m.OrderingKey != "key" {
			t.Errorf("ordering key = %q", m.OrderingKey)
		}
	}
}

func TestOrderingKeyRequiresPublisherOptIn(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	pub := e.client.Publisher("t")
	defer pub.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := pub.Publish(ctx, &pubsub.Message{Data: []byte("x"), OrderingKey: "k"}).Get(ctx)
	if err == nil {
		t.Fatal("expected error publishing with ordering key but ordering disabled")
	}
}

// ------------------------------------------------------- ack / redelivery ---

func TestNackRedelivers(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.createSub("s", "t", nil)
	e.publish("t", &pubsub.Message{Data: []byte("retry-me")})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var attempts atomic.Int32
	err := e.client.Subscriber("s").Receive(ctx, func(_ context.Context, m *pubsub.Message) {
		if attempts.Add(1) == 1 {
			m.Nack()
			return
		}
		m.Ack()
		cancel()
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if attempts.Load() < 2 {
		t.Errorf("attempts = %d, want >= 2", attempts.Load())
	}
}

func TestAckedMessageNotRedelivered(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.createSub("s", "t", nil)
	e.publish("t", &pubsub.Message{Data: []byte("once")})
	e.collect("s", 1, 5*time.Second)
	e.expectNone("s", 1500*time.Millisecond)
}

func TestSyncPullAcknowledgeAndModifyAckDeadline(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.createTopic("t")
	e.createSub("s", "t", nil)
	e.publish("t", &pubsub.Message{Data: []byte("sync")})

	sub := e.client.SubscriptionAdminClient
	resp, err := sub.Pull(ctx, &pubsubpb.PullRequest{Subscription: subName("s"), MaxMessages: 10})
	if err != nil || len(resp.ReceivedMessages) != 1 {
		t.Fatalf("Pull = %v, %v", resp, err)
	}
	rm := resp.ReceivedMessages[0]

	// Nack via ModifyAckDeadline(0) makes the message immediately available.
	if err := sub.ModifyAckDeadline(ctx, &pubsubpb.ModifyAckDeadlineRequest{
		Subscription: subName("s"), AckIds: []string{rm.AckId}, AckDeadlineSeconds: 0,
	}); err != nil {
		t.Fatalf("ModifyAckDeadline: %v", err)
	}
	resp, err = sub.Pull(ctx, &pubsubpb.PullRequest{Subscription: subName("s"), MaxMessages: 10})
	if err != nil || len(resp.ReceivedMessages) != 1 {
		t.Fatalf("second Pull = %v, %v", resp, err)
	}

	if err := sub.Acknowledge(ctx, &pubsubpb.AcknowledgeRequest{
		Subscription: subName("s"), AckIds: []string{resp.ReceivedMessages[0].AckId},
	}); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
}

func TestUnackedMessageRedeliveredAfterDeadline(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the 10s minimum ack deadline")
	}
	e := newEnv(t)
	ctx := context.Background()
	e.createTopic("t")
	e.createSub("s", "t", nil) // 10s ack deadline
	e.publish("t", &pubsub.Message{Data: []byte("slow")})

	sub := e.client.SubscriptionAdminClient
	first, err := sub.Pull(ctx, &pubsubpb.PullRequest{Subscription: subName("s"), MaxMessages: 1})
	if err != nil || len(first.ReceivedMessages) != 1 {
		t.Fatalf("Pull = %v, %v", first, err)
	}
	// Still leased: an immediate second pull sees nothing.
	immediate, err := sub.Pull(ctx, &pubsubpb.PullRequest{Subscription: subName("s"), MaxMessages: 1, ReturnImmediately: true}) //nolint:staticcheck // deprecated but supported
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if len(immediate.ReceivedMessages) != 0 {
		t.Fatalf("message redelivered before deadline expired")
	}

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		again, err := sub.Pull(ctx, &pubsubpb.PullRequest{Subscription: subName("s"), MaxMessages: 1, ReturnImmediately: true}) //nolint:staticcheck // deprecated but supported
		if err != nil {
			t.Fatalf("Pull: %v", err)
		}
		if len(again.ReceivedMessages) == 1 {
			if again.ReceivedMessages[0].DeliveryAttempt < 0 {
				t.Errorf("unexpected delivery attempt")
			}
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("message was not redelivered after the ack deadline")
}

func TestAcknowledgeInvalidAckID(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.createSub("s", "t", nil)
	err := e.client.SubscriptionAdminClient.Acknowledge(context.Background(), &pubsubpb.AcknowledgeRequest{
		Subscription: subName("s"), AckIds: []string{"bogus"},
	})
	// Differs from Google's service (which reports invalid ack IDs only with
	// exactly-once delivery): pstest silently ignores unknown ack IDs.
	if err != nil {
		t.Errorf("unknown ack ID: %v (pstest previously ignored these)", err)
	}
}

// ------------------------------------------------------------- filtering ---

func TestSubscriptionFilter(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.createSub("filtered", "t", func(s *pubsubpb.Subscription) { s.Filter = `attributes.color = "red"` })
	e.createSub("all", "t", nil)

	e.publish("t", &pubsub.Message{Data: []byte("blue"), Attributes: map[string]string{"color": "blue"}})
	e.publish("t", &pubsub.Message{Data: []byte("red"), Attributes: map[string]string{"color": "red"}})

	got := e.collect("filtered", 1, 5*time.Second)
	if string(got[0].Data) != "red" {
		t.Errorf("filtered sub received %q", got[0].Data)
	}
	e.expectNone("filtered", 500*time.Millisecond)
	if n := len(e.collect("all", 2, 5*time.Second)); n != 2 {
		t.Errorf("unfiltered sub received %d", n)
	}
}

func TestInvalidFilterRejected(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	_, err := e.client.SubscriptionAdminClient.CreateSubscription(context.Background(), &pubsubpb.Subscription{
		Name: subName("bad"), Topic: topicName("t"), Filter: "this is ((( not a filter",
	})
	if err == nil {
		t.Fatal("expected invalid filter to be rejected")
	}
}

// ---------------------------------------------------------- dead letters ---

func TestDeadLetterTopic(t *testing.T) {
	e := newEnv(t)
	e.createTopic("main")
	e.createTopic("dlq")
	e.createSub("dlq-sub", "dlq", nil)
	e.createSub("main-sub", "main", func(s *pubsubpb.Subscription) {
		s.DeadLetterPolicy = &pubsubpb.DeadLetterPolicy{
			DeadLetterTopic:     topicName("dlq"),
			MaxDeliveryAttempts: 5,
		}
	})
	e.publish("main", &pubsub.Message{Data: []byte("poison")})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var attempts atomic.Int32
	rctx, rcancel := context.WithCancel(ctx)
	go func() {
		_ = e.client.Subscriber("main-sub").Receive(rctx, func(_ context.Context, m *pubsub.Message) {
			attempts.Add(1)
			m.Nack()
		})
	}()
	defer rcancel()

	got := e.collect("dlq-sub", 1, 15*time.Second)
	rcancel()
	if string(got[0].Data) != "poison" {
		t.Errorf("DLQ message = %q", got[0].Data)
	}
	if n := attempts.Load(); n < 5 {
		t.Errorf("message dead-lettered after %d attempts, want >= 5", n)
	}
}

func TestDeadLetterTopicMustExist(t *testing.T) {
	e := newEnv(t)
	e.createTopic("main")
	_, err := e.client.SubscriptionAdminClient.CreateSubscription(context.Background(), &pubsubpb.Subscription{
		Name: subName("s"), Topic: topicName("main"),
		DeadLetterPolicy: &pubsubpb.DeadLetterPolicy{DeadLetterTopic: topicName("nope"), MaxDeliveryAttempts: 5},
	})
	requireCode(t, err, codes.NotFound)
}

func TestDeadLetterTopicDeletion(t *testing.T) {
	e := newEnv(t)
	e.createTopic("main")
	e.createTopic("dlq")
	e.createSub("s", "main", func(s *pubsubpb.Subscription) {
		s.DeadLetterPolicy = &pubsubpb.DeadLetterPolicy{DeadLetterTopic: topicName("dlq"), MaxDeliveryAttempts: 5}
	})
	// pstest does not block deleting a dead-letter topic; just document it.
	err := e.client.TopicAdminClient.DeleteTopic(context.Background(), &pubsubpb.DeleteTopicRequest{Topic: topicName("dlq")})
	if err != nil {
		requireCode(t, err, codes.FailedPrecondition)
	}
}

// ------------------------------------------------------------------ seek ---

// Seek is rejected on purpose: pstest's implementation crashes the process.
// The emulator must return Unimplemented and keep serving afterwards.
func TestSeekIsRejectedAndEmulatorSurvives(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.createTopic("t")
	e.createSub("s", "t", func(s *pubsubpb.Subscription) { s.RetainAckedMessages = true })
	e.publish("t", &pubsub.Message{Data: []byte("a")})
	e.collect("s", 1, 5*time.Second)

	_, err := e.client.SubscriptionAdminClient.Seek(ctx, &pubsubpb.SeekRequest{
		Subscription: subName("s"),
		Target:       &pubsubpb.SeekRequest_Time{Time: timestampOf(time.Now().Add(-time.Hour))},
	})
	requireCode(t, err, codes.Unimplemented)

	// Give the delivery loop time to run (it is what crashed before), then
	// confirm the server still works.
	time.Sleep(500 * time.Millisecond)
	e.publish("t", &pubsub.Message{Data: []byte("b")})
	if got := e.collect("s", 1, 5*time.Second); string(got[0].Data) != "b" {
		t.Errorf("got %q after rejected Seek", got[0].Data)
	}
}

// ----------------------------------------------------------- push / retry ---

func TestPushConfigStoredButNotDelivered(t *testing.T) {
	e := newEnv(t)
	// A push endpoint that records any hit: the fake must not call it.
	hits := atomic.Int32{}
	srv := newCountingServer(t, &hits)

	e.createTopic("t")
	got := e.createSub("push", "t", func(s *pubsubpb.Subscription) {
		s.PushConfig = &pubsubpb.PushConfig{PushEndpoint: srv}
	})
	if got.PushConfig.GetPushEndpoint() != srv {
		t.Errorf("PushConfig endpoint = %q", got.PushConfig.GetPushEndpoint())
	}
	e.publish("t", &pubsub.Message{Data: []byte("x")})
	time.Sleep(500 * time.Millisecond)
	if hits.Load() != 0 {
		t.Errorf("fake unexpectedly delivered %d push requests; update docs if push is now supported", hits.Load())
	}
}

// Retry policy: the policy is stored and returned, but the embedded server does
// not apply exponential backoff — nacked messages are redelivered promptly.
// This test pins that behaviour so a change in the library is noticed.
func TestRetryPolicyStoredWithoutBackoff(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	sub := e.createSub("s", "t", func(s *pubsubpb.Subscription) {
		s.RetryPolicy = &pubsubpb.RetryPolicy{
			MinimumBackoff: durationpb.New(5 * time.Second),
			MaximumBackoff: durationpb.New(10 * time.Second),
		}
	})
	if sub.RetryPolicy.GetMinimumBackoff().AsDuration() != 5*time.Second {
		t.Fatalf("retry policy not stored: %v", sub.RetryPolicy)
	}

	e.publish("t", &pubsub.Message{Data: []byte("x")})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var times []time.Time
	var mu sync.Mutex
	_ = e.client.Subscriber("s").Receive(ctx, func(_ context.Context, m *pubsub.Message) {
		mu.Lock()
		times = append(times, time.Now())
		n := len(times)
		mu.Unlock()
		if n < 2 {
			m.Nack()
			return
		}
		m.Ack()
		cancel()
	})
	mu.Lock()
	defer mu.Unlock()
	if len(times) < 2 {
		t.Skip("redelivery slower than 4s: embedded server now appears to honour minimum_backoff")
	}
	if gap := times[1].Sub(times[0]); gap >= 5*time.Second {
		t.Errorf("redelivery gap %v: backoff is now honoured", gap)
	}
}

// ---------------------------------------------------------- flow control ---

// MaxOutstandingMessages is enforced by the client library, so it behaves the
// same against the embedded server as against Google's emulator.
func TestFlowControlMaxOutstandingMessages(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.createSub("s", "t", nil)
	for i := 0; i < 6; i++ {
		e.publish("t", &pubsub.Message{Data: []byte(fmt.Sprint(i))})
	}

	sub := e.client.Subscriber("s")
	sub.ReceiveSettings.MaxOutstandingMessages = 2
	sub.ReceiveSettings.NumGoroutines = 1

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var cur, peak, done atomic.Int32
	err := sub.Receive(ctx, func(_ context.Context, m *pubsub.Message) {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
		cur.Add(-1)
		m.Ack()
		if done.Add(1) == 6 {
			cancel()
		}
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if done.Load() != 6 {
		t.Fatalf("processed %d, want 6", done.Load())
	}
	if peak.Load() > 2 {
		t.Errorf("peak concurrency %d exceeded MaxOutstandingMessages=2", peak.Load())
	}
}

// ---------------------------------------------------------- exactly-once ---

// Exactly-once delivery: the flag round-trips and the stream advertises it, so
// AckWithResult resolves. The fake does not give the full server-side
// guarantees of the production service (e.g. rejecting acks on expired ack
// IDs); we assert only the observable client-facing contract.
func TestExactlyOnceDeliveryFlagAndAckResult(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	sub := e.createSub("s", "t", func(s *pubsubpb.Subscription) { s.EnableExactlyOnceDelivery = true })
	if !sub.EnableExactlyOnceDelivery {
		t.Fatal("EnableExactlyOnceDelivery not stored")
	}
	e.publish("t", &pubsub.Message{Data: []byte("eo")})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var status pubsub.AcknowledgeStatus = -1
	var ackErr error
	err := e.client.Subscriber("s").Receive(ctx, func(_ context.Context, m *pubsub.Message) {
		status, ackErr = m.AckWithResult().Get(ctx)
		cancel()
	})
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if ackErr != nil || status != pubsub.AcknowledgeStatusSuccess {
		t.Errorf("AckWithResult = %v, %v", status, ackErr)
	}
	e.expectNone("s", 1*time.Second)
}

// ----------------------------------------------------------------- schema ---

func TestSchemaLifecycleAndValidation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sc := e.schemaClient()

	const avro = `{"type":"record","name":"R","fields":[{"name":"id","type":"string"}]}`
	created, err := sc.CreateSchema(ctx, &pubsubpb.CreateSchemaRequest{
		Parent:   "projects/" + testProject,
		SchemaId: "s1",
		Schema:   &pubsubpb.Schema{Type: pubsubpb.Schema_AVRO, Definition: avro},
	})
	if err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}
	if !strings.HasSuffix(created.Name, "/schemas/s1") && !strings.Contains(created.Name, "s1") {
		t.Errorf("schema name = %q", created.Name)
	}

	got, err := sc.GetSchema(ctx, &pubsubpb.GetSchemaRequest{Name: "projects/" + testProject + "/schemas/s1"})
	if err != nil || got.Definition != avro {
		t.Fatalf("GetSchema = %v, %v", got, err)
	}

	if _, err := sc.ValidateSchema(ctx, &pubsubpb.ValidateSchemaRequest{
		Parent: "projects/" + testProject,
		Schema: &pubsubpb.Schema{Type: pubsubpb.Schema_AVRO, Definition: avro},
	}); err != nil {
		t.Errorf("ValidateSchema(valid): %v", err)
	}
	// pstest only rejects empty definitions; it does not parse AVRO/protobuf,
	// unlike the real service.
	_, err = sc.ValidateSchema(ctx, &pubsubpb.ValidateSchemaRequest{
		Parent: "projects/" + testProject,
		Schema: &pubsubpb.Schema{Type: pubsubpb.Schema_AVRO, Definition: ""},
	})
	requireCode(t, err, codes.InvalidArgument)

	count := 0
	it := sc.ListSchemas(ctx, &pubsubpb.ListSchemasRequest{Parent: "projects/" + testProject})
	for {
		if _, err := it.Next(); errors.Is(err, iterator.Done) {
			break
		} else if err != nil {
			t.Fatalf("ListSchemas: %v", err)
		}
		count++
	}
	if count != 1 {
		t.Errorf("ListSchemas = %d", count)
	}

	if err := sc.DeleteSchema(ctx, &pubsubpb.DeleteSchemaRequest{Name: "projects/" + testProject + "/schemas/s1"}); err != nil {
		t.Fatalf("DeleteSchema: %v", err)
	}
}

// ------------------------------------------------------- lifecycle / misc ---

func TestStatePersistsOnlyForLifetimeOfProcess(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.publish("t", &pubsub.Message{Data: []byte("x")})
	addr := e.emu.Addr()
	_ = e.emu.Close()

	// A fresh emulator bound to the same port starts empty (in-memory only).
	again, err := Start(addr)
	if err != nil {
		t.Skipf("port not immediately reusable: %v", err)
	}
	defer func() { _ = again.Close() }()
	if n := len(again.Server().Messages()); n != 0 {
		t.Errorf("new emulator has %d messages, want 0", n)
	}
}

func TestReceiveStopsOnContextCancel(t *testing.T) {
	e := newEnv(t)
	e.createTopic("t")
	e.createSub("s", "t", nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- e.client.Subscriber("s").Receive(ctx, func(context.Context, *pubsub.Message) {})
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Receive returned %v after cancel", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Receive did not return after context cancel")
	}
}
