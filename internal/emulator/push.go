package emulator

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/iterator"
)

// Logger is the minimal logging surface the dispatcher needs.
type Logger interface {
	Info(format string, v ...any)
	Warn(format string, v ...any)
}

const (
	pushPollInterval = 500 * time.Millisecond
	pushHTTPTimeout  = 30 * time.Second
)

// PushDispatcher delivers messages to push subscriptions. pstest stores a
// subscription's PushConfig but never calls the endpoint, so this watches for
// push subscriptions and POSTs each message in the same JSON envelope the real
// service uses. A 2xx response acknowledges the message; anything else nacks it
// so it is redelivered. Only the configured project is watched, and push
// authentication (OIDC) settings are ignored.
type PushDispatcher struct {
	client  *pubsub.Client
	project string
	log     Logger
	http    *http.Client

	mu      sync.Mutex
	running map[string]*pushWorker // keyed by subscription name
	wg      sync.WaitGroup
}

type pushWorker struct {
	endpoint string
	cancel   context.CancelFunc
}

// NewPushDispatcher creates a dispatcher for the given client and project.
func NewPushDispatcher(client *pubsub.Client, project string, log Logger) *PushDispatcher {
	return &PushDispatcher{
		client:  client,
		project: project,
		log:     log,
		http:    &http.Client{Timeout: pushHTTPTimeout},
		running: map[string]*pushWorker{},
	}
}

// Run watches for push subscriptions until ctx is cancelled, then waits for
// workers to stop.
func (d *PushDispatcher) Run(ctx context.Context) {
	ticker := time.NewTicker(pushPollInterval)
	defer ticker.Stop()
	for {
		d.reconcile(ctx)
		select {
		case <-ctx.Done():
			d.stopAll()
			d.wg.Wait()
			return
		case <-ticker.C:
		}
	}
}

// reconcile starts workers for new push subscriptions, restarts those whose
// endpoint changed, and stops those no longer configured for push.
func (d *PushDispatcher) reconcile(ctx context.Context) {
	want := map[string]*pubsubpb.Subscription{}
	it := d.client.SubscriptionAdminClient.ListSubscriptions(ctx, &pubsubpb.ListSubscriptionsRequest{
		Project: "projects/" + d.project,
	})
	for {
		sub, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return // transient (or shutting down); try again next tick
		}
		if sub.GetPushConfig().GetPushEndpoint() != "" {
			want[sub.Name] = sub
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	for name, w := range d.running {
		if s, ok := want[name]; !ok || s.PushConfig.PushEndpoint != w.endpoint {
			w.cancel()
			delete(d.running, name)
		}
	}
	for name, sub := range want {
		if _, ok := d.running[name]; ok {
			continue
		}
		wctx, cancel := context.WithCancel(ctx)
		w := &pushWorker{endpoint: sub.PushConfig.PushEndpoint, cancel: cancel}
		d.running[name] = w
		d.wg.Add(1)
		go d.work(wctx, sub, w)
	}
}

func (d *PushDispatcher) stopAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name, w := range d.running {
		w.cancel()
		delete(d.running, name)
	}
}

func (d *PushDispatcher) work(ctx context.Context, sub *pubsubpb.Subscription, w *pushWorker) {
	defer d.wg.Done()
	d.log.Info("Push delivery started for %s -> %s", sub.Name, w.endpoint)

	noWrapper := sub.PushConfig.GetNoWrapper() != nil
	err := d.client.Subscriber(sub.Name).Receive(ctx, func(ctx context.Context, m *pubsub.Message) {
		if err := d.deliver(ctx, w.endpoint, sub.Name, noWrapper, m); err != nil {
			d.log.Warn("Push to %s failed, will redeliver: %v", w.endpoint, err)
			m.Nack()
			return
		}
		m.Ack()
	})
	if err != nil && ctx.Err() == nil {
		d.log.Warn("Push receiver for %s stopped: %v", sub.Name, err)
		// Drop our entry (if it is still ours) so the next poll restarts it.
		d.mu.Lock()
		if d.running[sub.Name] == w {
			delete(d.running, sub.Name)
		}
		d.mu.Unlock()
	}
}

type pushEnvelope struct {
	Message         pushMessage `json:"message"`
	Subscription    string      `json:"subscription"`
	DeliveryAttempt *int        `json:"deliveryAttempt,omitempty"`
}

type pushMessage struct {
	Data        string            `json:"data"`
	Attributes  map[string]string `json:"attributes,omitempty"`
	MessageID   string            `json:"messageId"`
	PublishTime string            `json:"publishTime"`
	OrderingKey string            `json:"orderingKey,omitempty"`
}

func (d *PushDispatcher) deliver(ctx context.Context, endpoint, subscription string, noWrapper bool, m *pubsub.Message) error {
	var (
		body        []byte
		contentType = "application/json"
	)
	if noWrapper {
		body, contentType = m.Data, "application/octet-stream"
	} else {
		env := pushEnvelope{
			Message: pushMessage{
				Data:        base64.StdEncoding.EncodeToString(m.Data),
				Attributes:  m.Attributes,
				MessageID:   m.ID,
				PublishTime: m.PublishTime.UTC().Format(time.RFC3339Nano),
				OrderingKey: m.OrderingKey,
			},
			Subscription:    subscription,
			DeliveryAttempt: m.DeliveryAttempt,
		}
		var err error
		if body, err = json.Marshal(env); err != nil {
			return err
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	if noWrapper {
		req.Header.Set("X-Goog-Pubsub-Message-Id", m.ID)
		req.Header.Set("X-Goog-Pubsub-Subscription-Name", subscription)
		for k, v := range m.Attributes {
			req.Header.Set("X-Goog-Pubsub-Attr-"+k, v)
		}
	}

	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	// The real service treats 102, 200, 201, 202 and 204 as success.
	switch resp.StatusCode {
	case http.StatusProcessing, http.StatusOK, http.StatusCreated, http.StatusAccepted, http.StatusNoContent:
		return nil
	}
	return fmt.Errorf("endpoint returned status %d", resp.StatusCode)
}
