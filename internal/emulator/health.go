package emulator

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"
)

// HealthCheck probes the running process and is used by the binary's
// -healthcheck flag so the scratch image needs no curl. When dashboardPort is
// set it requests the dashboard health endpoint; otherwise it checks that the
// Pub/Sub port accepts TCP connections.
func HealthCheck(ctx context.Context, pubsubPort, dashboardPort string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if dashboardPort != "" {
		url := fmt.Sprintf("http://127.0.0.1:%s/api/health", dashboardPort)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("dashboard health returned status %d", resp.StatusCode)
		}
		return nil
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", ClientAddr(pubsubPort))
	if err != nil {
		return err
	}
	return conn.Close()
}
