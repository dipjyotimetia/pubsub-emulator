package emulator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

type nopLog struct{}

func (nopLog) Info(string, ...any) {}
func (nopLog) Warn(string, ...any) {}

// startPush runs a PushDispatcher for the env until the test ends.
func (e *env) startPush() {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	d := NewPushDispatcher(e.client, testProject, nopLog{})
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	e.t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			e.t.Error("push dispatcher did not stop")
		}
	})
}

type pushHit struct {
	body   []byte
	header http.Header
}

// pushEndpoint starts an HTTP server; handler decides the status per hit.
func pushEndpoint(t *testing.T, status func(n int) int) (string, <-chan pushHit) {
	t.Helper()
	hits := make(chan pushHit, 100)
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hits <- pushHit{body: b, header: r.Header.Clone()}
		w.WriteHeader(status(int(n.Add(1))))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, hits
}

func waitHit(t *testing.T, hits <-chan pushHit) pushHit {
	t.Helper()
	select {
	case h := <-hits:
		return h
	case <-time.After(10 * time.Second):
		t.Fatal("no push request received")
		return pushHit{}
	}
}

func TestPushDeliveryEnvelope(t *testing.T) {
	e := newEnv(t)
	url, hits := pushEndpoint(t, func(int) int { return http.StatusNoContent })
	e.createTopic("t")
	e.createSub("push", "t", func(s *pubsubpb.Subscription) {
		s.PushConfig = &pubsubpb.PushConfig{PushEndpoint: url}
	})
	e.startPush()

	id := e.publish("t", &pubsub.Message{Data: []byte("hello push"), Attributes: map[string]string{"k": "v"}})
	h := waitHit(t, hits)

	if ct := h.header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	var env pushEnvelope
	if err := json.Unmarshal(h.body, &env); err != nil {
		t.Fatalf("body is not the push envelope: %v: %s", err, h.body)
	}
	data, err := base64.StdEncoding.DecodeString(env.Message.Data)
	if err != nil || string(data) != "hello push" {
		t.Errorf("data = %q (%v)", data, err)
	}
	if env.Message.MessageID != id || env.Message.Attributes["k"] != "v" {
		t.Errorf("message = %+v, want id %s", env.Message, id)
	}
	if env.Subscription != subName("push") {
		t.Errorf("subscription = %q", env.Subscription)
	}
	if env.Message.PublishTime == "" {
		t.Error("publishTime missing")
	}

	// 2xx acknowledged the message: no redelivery.
	select {
	case h := <-hits:
		t.Errorf("message redelivered after a 204: %s", h.body)
	case <-time.After(1500 * time.Millisecond):
	}
}

func TestPushRedeliversOnNon2xx(t *testing.T) {
	e := newEnv(t)
	url, hits := pushEndpoint(t, func(n int) int {
		if n == 1 {
			return http.StatusInternalServerError
		}
		return http.StatusOK
	})
	e.createTopic("t")
	e.createSub("push", "t", func(s *pubsubpb.Subscription) {
		s.PushConfig = &pubsubpb.PushConfig{PushEndpoint: url}
	})
	e.startPush()
	e.publish("t", &pubsub.Message{Data: []byte("flaky")})

	first, second := waitHit(t, hits), waitHit(t, hits)
	var a, b pushEnvelope
	_ = json.Unmarshal(first.body, &a)
	_ = json.Unmarshal(second.body, &b)
	if a.Message.MessageID == "" || a.Message.MessageID != b.Message.MessageID {
		t.Errorf("redelivery carried a different message: %q vs %q", a.Message.MessageID, b.Message.MessageID)
	}
}

func TestPushNoWrapper(t *testing.T) {
	e := newEnv(t)
	url, hits := pushEndpoint(t, func(int) int { return http.StatusOK })
	e.createTopic("t")
	e.createSub("push", "t", func(s *pubsubpb.Subscription) {
		s.PushConfig = &pubsubpb.PushConfig{
			PushEndpoint: url,
			Wrapper:      &pubsubpb.PushConfig_NoWrapper_{NoWrapper: &pubsubpb.PushConfig_NoWrapper{}},
		}
	})
	e.startPush()
	e.publish("t", &pubsub.Message{Data: []byte("raw body"), Attributes: map[string]string{"x": "1"}})

	h := waitHit(t, hits)
	if string(h.body) != "raw body" {
		t.Errorf("body = %q", h.body)
	}
	if h.header.Get("X-Goog-Pubsub-Message-Id") == "" || h.header.Get("X-Goog-Pubsub-Attr-X") != "1" {
		t.Errorf("headers = %v", h.header)
	}
}

func TestPushPicksUpSubscriptionsCreatedLaterAndIgnoresPull(t *testing.T) {
	e := newEnv(t)
	url, hits := pushEndpoint(t, func(int) int { return http.StatusOK })
	e.createTopic("t")
	e.createSub("pull", "t", nil) // plain pull subscription: never pushed
	e.startPush()

	time.Sleep(700 * time.Millisecond) // dispatcher has polled at least once
	e.createSub("late-push", "t", func(s *pubsubpb.Subscription) {
		s.PushConfig = &pubsubpb.PushConfig{PushEndpoint: url}
	})
	e.publish("t", &pubsub.Message{Data: []byte("x")})

	waitHit(t, hits)
	// The pull subscription still holds its copy, untouched by the dispatcher.
	if got := e.collect("pull", 1, 5*time.Second); string(got[0].Data) != "x" {
		t.Errorf("pull sub got %q", got[0].Data)
	}
}

func TestPushStopsWhenEndpointRemoved(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	count := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		count++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	e.createTopic("t")
	e.createSub("push", "t", func(s *pubsubpb.Subscription) {
		s.PushConfig = &pubsubpb.PushConfig{PushEndpoint: srv.URL}
	})
	e.startPush()
	e.publish("t", &pubsub.Message{Data: []byte("1")})
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := count
		mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Switch the subscription back to pull; pushes must stop and the message
	// must remain available to pull.
	if _, err := e.client.SubscriptionAdminClient.UpdateSubscription(context.Background(), &pubsubpb.UpdateSubscriptionRequest{
		Subscription: &pubsubpb.Subscription{Name: subName("push"), PushConfig: &pubsubpb.PushConfig{}},
		UpdateMask:   &fieldmaskpb.FieldMask{Paths: []string{"push_config"}},
	}); err != nil {
		t.Fatalf("UpdateSubscription: %v", err)
	}
	time.Sleep(1500 * time.Millisecond)
	e.publish("t", &pubsub.Message{Data: []byte("2")})
	got := e.collect("push", 1, 5*time.Second)
	if string(got[0].Data) != "2" {
		t.Errorf("pull got %q", got[0].Data)
	}
	mu.Lock()
	defer mu.Unlock()
	if count != 1 {
		t.Errorf("endpoint hit %d times, want 1", count)
	}
}
