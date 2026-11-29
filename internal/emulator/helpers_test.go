package emulator

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
	vkit "cloud.google.com/go/pubsub/v2/apiv1"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const testProject = "test-project"

// env bundles a running emulator and a client connected to it.
type env struct {
	t      *testing.T
	emu    *Emulator
	client *pubsub.Client
	conn   *grpc.ClientConn
}

func newEnv(t *testing.T) *env {
	t.Helper()

	emu, err := Start("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	conn, err := grpc.NewClient(emu.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	client, err := pubsub.NewClient(context.Background(), testProject, option.WithGRPCConn(conn))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = conn.Close()
		_ = emu.Close()
	})
	return &env{t: t, emu: emu, client: client, conn: conn}
}

func topicName(id string) string { return fmt.Sprintf("projects/%s/topics/%s", testProject, id) }
func subName(id string) string   { return fmt.Sprintf("projects/%s/subscriptions/%s", testProject, id) }

func (e *env) createTopic(id string) {
	e.t.Helper()
	if _, err := e.client.TopicAdminClient.CreateTopic(context.Background(), &pubsubpb.Topic{Name: topicName(id)}); err != nil {
		e.t.Fatalf("CreateTopic(%s): %v", id, err)
	}
}

// createSub creates a subscription; mutate may adjust the proto before creation.
func (e *env) createSub(id, topic string, mutate func(*pubsubpb.Subscription)) *pubsubpb.Subscription {
	e.t.Helper()
	s := &pubsubpb.Subscription{
		Name:               subName(id),
		Topic:              topicName(topic),
		AckDeadlineSeconds: 10,
	}
	if mutate != nil {
		mutate(s)
	}
	got, err := e.client.SubscriptionAdminClient.CreateSubscription(context.Background(), s)
	if err != nil {
		e.t.Fatalf("CreateSubscription(%s): %v", id, err)
	}
	return got
}

// publish publishes and waits for the server-assigned ID.
func (e *env) publish(topic string, msg *pubsub.Message) string {
	e.t.Helper()
	pub := e.client.Publisher(topic)
	defer pub.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, err := pub.Publish(ctx, msg).Get(ctx)
	if err != nil {
		e.t.Fatalf("publish to %s: %v", topic, err)
	}
	return id
}

// collect receives up to n messages from sub (acking each) or fails on timeout.
func (e *env) collect(sub string, n int, timeout time.Duration) []*pubsub.Message {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var (
		mu   sync.Mutex
		msgs []*pubsub.Message
	)
	err := e.client.Subscriber(sub).Receive(ctx, func(_ context.Context, m *pubsub.Message) {
		m.Ack()
		mu.Lock()
		msgs = append(msgs, m)
		done := len(msgs) >= n
		mu.Unlock()
		if done {
			cancel()
		}
	})
	if err != nil {
		e.t.Fatalf("Receive(%s): %v", sub, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(msgs) < n {
		e.t.Fatalf("Receive(%s): got %d messages, want %d", sub, len(msgs), n)
	}
	return msgs
}

// expectNone asserts that no message arrives on sub within the window.
func (e *env) expectNone(sub string, window time.Duration) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), window)
	defer cancel()
	err := e.client.Subscriber(sub).Receive(ctx, func(_ context.Context, m *pubsub.Message) {
		m.Ack()
		e.t.Errorf("unexpected message on %s: %q", sub, m.Data)
	})
	if err != nil {
		e.t.Fatalf("Receive(%s): %v", sub, err)
	}
}

func newClientFromEnv(t *testing.T) *pubsub.Client {
	t.Helper()
	c, err := pubsub.NewClient(context.Background(), testProject)
	if err != nil {
		t.Fatalf("NewClient (env): %v", err)
	}
	return c
}

func newPublishResult(e *env, topic string) (string, error) {
	pub := e.client.Publisher(topic)
	defer pub.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return pub.Publish(ctx, &pubsub.Message{Data: []byte("hello")}).Get(ctx)
}

// newHealthServer starts an HTTP server answering /api/health with status and
// returns its port.
func newHealthServer(t *testing.T, status int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	return port
}

func timestampOf(t time.Time) *timestamppb.Timestamp { return timestamppb.New(t) }

func newCountingServer(t *testing.T, hits *atomic.Int32) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (e *env) schemaClient() *vkit.SchemaClient {
	e.t.Helper()
	sc, err := vkit.NewSchemaClient(context.Background(), option.WithGRPCConn(e.conn))
	if err != nil {
		e.t.Fatalf("NewSchemaClient: %v", err)
	}
	return sc
}
