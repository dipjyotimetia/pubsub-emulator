# Google Cloud Pub/Sub Emulator

<div align="center">

[![Publish Docker image](https://github.com/dipjyotimetia/pubsub-emulator/actions/workflows/docker-publish.yaml/badge.svg)](https://github.com/dipjyotimetia/pubsub-emulator/actions/workflows/docker-publish.yaml)
[![codecov](https://codecov.io/github/dipjyotimetia/pubsub-emulator/graph/badge.svg?token=PO4ID8VSP5)](https://codecov.io/github/dipjyotimetia/pubsub-emulator)
[![Go Report Card](https://goreportcard.com/badge/github.com/dipjyotimetia/pubsub-emulator)](https://goreportcard.com/report/github.com/dipjyotimetia/pubsub-emulator)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

</div>

A local emulator for [Google Cloud Pub/Sub](https://cloud.google.com/pubsub/docs/emulator) with a web dashboard. Run Pub/Sub locally for development and testing without cloud credentials or internet connection.

## Features

- Emulator for Google Cloud Pub/Sub
- Web dashboard with live message monitoring
- Manage multiple topics and subscriptions
- Docker images ready to use
- Works offline, no cloud credentials needed

## Quick Start

### What you'll need

- Docker or Docker Compose
- Familiarity with Pub/Sub (topics and subscriptions)

### Docker Compose (easiest way)

Create `docker-compose.yml`:

```yaml
services:
  pubsub-emulator:
    image: dipjyotimetia/pubsub-emulator:latest
    container_name: pubsub-emulator
    environment:
      - PUBSUB_PROJECT=test-project
      - PUBSUB_TOPIC=orders,payments,notifications
      - PUBSUB_SUBSCRIPTION=orders-sub,payments-sub,notifications-sub
      - PUBSUB_PORT=8085          # Emulator port (default: 8085)
      - DASHBOARD_PORT=8080       # Dashboard port (omit to disable)
    ports:
      - "8085:8085"  # Pub/Sub emulator
      - "8080:8080"  # Web dashboard
    healthcheck:
      test: ["CMD", "/pubsub-emulator", "-healthcheck"]
      interval: 10s
      timeout: 5s
      retries: 3
```

Then start it:

```bash
docker-compose up -d
```

### Or use Docker directly

```bash
docker run -d \
  --name pubsub-emulator \
  -p 8085:8085 \
  -p 8080:8080 \
  -e PUBSUB_PROJECT=test-project \
  -e PUBSUB_TOPIC=topic1,topic2 \
  -e PUBSUB_SUBSCRIPTION=sub1,sub2 \
  -e DASHBOARD_PORT=8080 \
  dipjyotimetia/pubsub-emulator:latest
```

## Configuration

### Environment Variables

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `PUBSUB_PROJECT` | Yes | - | Google Cloud project ID |
| `PUBSUB_TOPIC` | Yes | - | Comma-separated list of topic names |
| `PUBSUB_SUBSCRIPTION` | Yes | - | Comma-separated list of subscription names (must match topic count) |
| `PUBSUB_PORT` | No | `8085` | Port for Pub/Sub emulator gRPC endpoint |
| `DASHBOARD_PORT` | No | _disabled_ | Port for web dashboard (omit to disable) |

### Topic-Subscription Pairing

Topics and subscriptions are paired by position:

```bash
PUBSUB_TOPIC=orders,payments,notifications
PUBSUB_SUBSCRIPTION=orders-sub,payments-sub,notifications-sub
# Pairs: orders↔orders-sub, payments↔payments-sub, notifications↔notifications-sub
```

## Web Dashboard

The emulator comes with a built-in web UI. Set `DASHBOARD_PORT=8080` to enable it, then open:

```
http://localhost:8080
```

<div align="center">
  <img src="docs/images/dashboard.png" alt="Pub/Sub Emulator Dashboard" width="800">
</div>

### What you can do

- View live stats (topics, subscriptions, message counts)
- Browse recent messages (up to 1,000)
- Search and filter messages
- Publish test messages
- Create topics and subscriptions on the fly
- Replay messages for testing
- Live updates (dashboard auto-refreshes stats and messages)
- Dark mode toggle

## Using it in your code

Point your Pub/Sub client at the emulator by setting `PUBSUB_EMULATOR_HOST` before creating the client. The official client libraries pick this up automatically and skip authentication.

```bash
export PUBSUB_EMULATOR_HOST=localhost:8085
```

```go
package main

import (
	"context"
	"log"

	"cloud.google.com/go/pubsub/v2"
)

func main() {
	ctx := context.Background()

	// With PUBSUB_EMULATOR_HOST set, the client talks to the local emulator.
	client, err := pubsub.NewClient(ctx, "test-project")
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	publisher := client.Publisher("orders")
	defer publisher.Stop()

	result := publisher.Publish(ctx, &pubsub.Message{Data: []byte("hello")})
	id, err := result.Get(ctx)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("published message %s", id)
}
```

## Why use this?

- Develop locally without cloud credentials or costs
- Test message flows in your CI/CD pipeline
- Debug issues using the web dashboard
- Run demos without internet
- Learn Pub/Sub concepts offline

## Limitations

This is meant for local development and testing. Keep in mind:

- The Pub/Sub server is the in-process fake (`pstest`) from the official Go client library, shipped as a single static binary in a `scratch` image (no gcloud SDK or Java). It is less battle-tested than Google's own emulator; see below
- Not optimized for production-level throughput
- Messages are stored in memory (no persistence)
- No authentication or IAM
- Single instance only

### Known differences from Google's emulator / the real service

Verified by the tests in `internal/emulator`:

- **Seek is rejected** (`Unimplemented`). The upstream fake crashes the process on Seek, so it is blocked on purpose. Snapshots are also unsupported.
- **Retry policy backoff is ignored.** The policy is stored, but nacked messages are redelivered immediately.
- **Push subscriptions** are delivered by a built-in dispatcher: each message is POSTed to the endpoint in the standard JSON envelope (or raw with `NoWrapper`), a 2xx response acks and anything else is redelivered. Only the configured `PUBSUB_PROJECT` is watched, and push authentication (OIDC tokens) is not sent.
- **Exactly-once delivery** is accepted and acks resolve, but the server-side guarantees (such as rejecting acks with expired ack IDs) are not enforced. Unknown ack IDs are silently ignored.
- **Schemas** are stored; AVRO definitions must be valid JSON, but full AVRO/protobuf parsing and message validation against the schema are not performed.
- **Message size:** messages up to the service's 10 MB limit are accepted.
- **Flow control** (`MaxOutstandingMessages`) is enforced by the client library and behaves as usual. Ordering keys, filters, dead-letter topics and multi-subscription fan-out work.

Always test against real GCP Pub/Sub before going to production.

## License

MIT License - see [LICENSE](LICENSE) for details.

## Credits

Inspired by [RoryQ/spanner-emulator](https://github.com/RoryQ/spanner-emulator). Built with the [Google Cloud Pub/Sub Go Client](https://pkg.go.dev/cloud.google.com/go/pubsub) and styled with [Pico CSS](https://picocss.com/).

## Need help?

- Found a bug? [Open an issue](https://github.com/dipjyotimetia/pubsub-emulator/issues)
- Have questions? [Start a discussion](https://github.com/dipjyotimetia/pubsub-emulator/discussions)
- Want to learn more? Check the [official Pub/Sub docs](https://cloud.google.com/pubsub/docs)
