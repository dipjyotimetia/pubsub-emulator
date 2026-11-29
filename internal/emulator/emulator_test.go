package emulator

import (
	"context"
	"net"
	"strings"
	"testing"
)

func TestStartAndClose(t *testing.T) {
	emu, err := Start("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if emu.Addr() == "" || emu.Server() == nil {
		t.Fatalf("Addr/Server not populated: %q", emu.Addr())
	}
	conn, err := net.Dial("tcp", emu.Addr())
	if err != nil {
		t.Fatalf("emulator not accepting connections: %v", err)
	}
	_ = conn.Close()

	if err := emu.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := net.Dial("tcp", emu.Addr()); err == nil {
		t.Fatal("expected dial to fail after Close")
	}
}

func TestStartInvalidAddress(t *testing.T) {
	if _, err := Start("not-an-address"); err == nil {
		t.Fatal("expected error for address without port")
	}
}

func TestStartPortInUseReturnsError(t *testing.T) {
	first, err := Start("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = first.Close() }()

	// pstest panics on bind failure; Start must convert that into an error.
	if _, err := Start(first.Addr()); err == nil {
		t.Fatal("expected error when port is already in use")
	}
}

func TestAddressHelpers(t *testing.T) {
	if got := ListenAddr("8085"); got != "0.0.0.0:8085" {
		t.Errorf("ListenAddr = %q", got)
	}
	if got := ClientAddr("8085"); got != "127.0.0.1:8085" {
		t.Errorf("ClientAddr = %q", got)
	}
}

func TestEnvVarClientConnectsToEmulator(t *testing.T) {
	// The binary relies on PUBSUB_EMULATOR_HOST to make the client library use
	// an insecure connection to the embedded server; verify that path.
	emu, err := Start("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = emu.Close() }()
	t.Setenv("PUBSUB_EMULATOR_HOST", emu.Addr())

	e := &env{t: t, emu: emu}
	client := newClientFromEnv(t)
	defer func() { _ = client.Close() }()
	e.client = client

	e.createTopic("env-topic")
	e.createSub("env-sub", "env-topic", nil)
	if _, err := newPublishResult(e, "env-topic"); err != nil {
		t.Fatalf("publish via env-configured client: %v", err)
	}
	msgs := e.collect("env-sub", 1, 5e9)
	if string(msgs[0].Data) != "hello" {
		t.Errorf("data = %q", msgs[0].Data)
	}
}

func TestHealthCheckTCP(t *testing.T) {
	emu, err := Start("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = emu.Close() }()
	_, port, _ := net.SplitHostPort(emu.Addr())

	if err := HealthCheck(context.Background(), port, "", 2e9); err != nil {
		t.Errorf("expected healthy: %v", err)
	}
	_ = emu.Close()
	if err := HealthCheck(context.Background(), port, "", 2e9); err == nil {
		t.Error("expected unhealthy after Close")
	}
}

func TestHealthCheckDashboard(t *testing.T) {
	srv := newHealthServer(t, 200)
	if err := HealthCheck(context.Background(), "1", srv, 2e9); err != nil {
		t.Errorf("expected healthy dashboard: %v", err)
	}
	bad := newHealthServer(t, 503)
	err := HealthCheck(context.Background(), "1", bad, 2e9)
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("expected 503 error, got %v", err)
	}
	if err := HealthCheck(context.Background(), "1", "1", 2e9); err == nil {
		t.Error("expected error when nothing listens on dashboard port")
	}
}
