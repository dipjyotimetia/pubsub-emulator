ARG GO_VERSION=1.27.4
ARG PUBSUB_PROJECT="demo-project"
ARG PUBSUB_TOPIC="demo-topic"
ARG PUBSUB_SUBSCRIPTION="demo-sub"
ARG PUBSUB_PORT=8085
ARG DASHBOARD_PORT=8080

FROM golang:${GO_VERSION}-bookworm AS builder

WORKDIR /build

ENV GO111MODULE=on

# Copy dependency files first for better caching
COPY go.mod go.sum ./

RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . ./

# Static, stripped binary: the Pub/Sub server (pstest) is embedded, so no
# gcloud SDK, Java runtime or shell is needed at runtime.
RUN --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=linux GOEXPERIMENT=greenteagc \
    go build -trimpath -ldflags="-s -w" -o /out/pubsub-emulator .

FROM scratch

LABEL maintainer="dipjyotimetia"
LABEL description="Single-binary GCP Pub/Sub emulator with web dashboard"
LABEL repository="https://github.com/dipjyotimetia/pubsub-emulator"

ARG PUBSUB_PROJECT
ARG PUBSUB_TOPIC
ARG PUBSUB_SUBSCRIPTION
ARG PUBSUB_PORT
ARG DASHBOARD_PORT

ENV PUBSUB_PROJECT=${PUBSUB_PROJECT} \
    PUBSUB_TOPIC=${PUBSUB_TOPIC} \
    PUBSUB_SUBSCRIPTION=${PUBSUB_SUBSCRIPTION} \
    PUBSUB_PORT=${PUBSUB_PORT} \
    DASHBOARD_PORT=${DASHBOARD_PORT}

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/pubsub-emulator /pubsub-emulator

EXPOSE ${PUBSUB_PORT}
EXPOSE ${DASHBOARD_PORT}

USER 65532:65532

HEALTHCHECK --interval=10s --timeout=5s --retries=3 \
    CMD ["/pubsub-emulator", "-healthcheck"]

ENTRYPOINT ["/pubsub-emulator"]
