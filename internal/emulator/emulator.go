// Package emulator runs an in-process Pub/Sub gRPC server built on the
// pstest fake that ships with the official Go client library. It replaces the
// Java-based emulator from the Google Cloud SDK, so the whole project can ship
// as a single static binary.
package emulator

import (
	"fmt"
	"net"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/pubsub/v2/pstest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// rejectSeek stops Seek requests from reaching pstest. In pstest v2.9.0 Seek
// re-queues messages without their payload, and the next delivery pass
// dereferences nil and crashes the whole process. Returning Unimplemented keeps
// the emulator alive; clients get a clear error instead of a crash.
type rejectSeek struct{}

func (rejectSeek) React(interface{}) (bool, interface{}, error) {
	return true, &pubsubpb.SeekResponse{}, status.Error(codes.Unimplemented,
		"Seek is not supported by the embedded emulator")
}

// Emulator is a running in-process Pub/Sub server.
type Emulator struct {
	srv *pstest.Server
}

// Start begins listening for Pub/Sub gRPC traffic on addr (host:port).
// Use "127.0.0.1:0" to pick a free port; the chosen address is returned by Addr.
func Start(addr string) (e *Emulator, err error) {
	// pstest panics when the listener cannot be created (for example when the
	// port is already in use). Surface that as an ordinary error instead.
	defer func() {
		if r := recover(); r != nil {
			e, err = nil, fmt.Errorf("start pub/sub emulator on %q: %v", addr, r)
		}
	}()

	if _, _, splitErr := net.SplitHostPort(addr); splitErr != nil {
		return nil, fmt.Errorf("invalid emulator address %q: %w", addr, splitErr)
	}

	return &Emulator{srv: pstest.NewServerWithAddress(addr,
		pstest.ServerReactorOption{FuncName: "Seek", Reactor: rejectSeek{}})}, nil
}

// Addr returns the address the emulator is listening on.
func (e *Emulator) Addr() string { return e.srv.Addr }

// Server exposes the underlying pstest server (for inspection in tests).
func (e *Emulator) Server() *pstest.Server { return e.srv }

// Close stops the emulator and releases its resources.
func (e *Emulator) Close() error { return e.srv.Close() }

// ListenAddr builds the listen address for the given port. It binds all
// interfaces so the emulator is reachable from outside a container.
func ListenAddr(port string) string {
	return net.JoinHostPort("0.0.0.0", port)
}

// ClientAddr returns the address the in-process client should dial for the
// given port.
func ClientAddr(port string) string {
	return net.JoinHostPort("127.0.0.1", port)
}
