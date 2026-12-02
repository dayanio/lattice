package nats

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/nats-io/nats-server/v2/server"
)

// RunEmbedded starts an embedded NATS Server (with JetStream) within the current process.
//
// ready is closed when the Server is ready, allowing callers to detect startup completion; pass nil to ignore.
// The function blocks until ctx is cancelled, then performs a graceful shutdown.
func RunEmbedded(ctx context.Context, port int, ready chan<- struct{}) error {
	storeDir := os.Getenv("NATS_STORE_DIR")
	if storeDir == "" {
		storeDir = "data/nats-jetstream"
	}
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		return fmt.Errorf("create nats store dir: %w", err)
	}

	host := os.Getenv("NATS_HOST")
	if host == "" {
		// Safe default: bind loopback only so embedded NATS is never exposed
		// unauthenticated on 0.0.0.0. Set NATS_HOST=0.0.0.0 explicitly (alongside
		// NATS_TOKEN or NATS_USERNAME/NATS_PASSWORD) when remote agents must connect.
		host = "127.0.0.1"
	}

	token := os.Getenv("NATS_TOKEN")
	username := os.Getenv("NATS_USERNAME")
	password := os.Getenv("NATS_PASSWORD")

	if host != "127.0.0.1" && host != "::1" && host != "localhost" && token == "" && username == "" {
		log.Printf("WARNING: embedded NATS is binding %s:%d without authentication; set NATS_TOKEN or NATS_USERNAME/NATS_PASSWORD", host, port)
	}

	opts := &server.Options{
		Host:          host,
		Port:          port,
		NoSigs:        true, // lifecycle controlled by external ctx, prevent NATS from capturing signals
		NoLog:         true, // suppress NATS internal logs in embedded mode to avoid noise
		Authorization: token,
		Username:      username,
		Password:      password,

		// JetStream persistence
		JetStream: true,
		StoreDir:  storeDir,
	}

	ns, err := server.NewServer(opts)
	if err != nil {
		return fmt.Errorf("create nats server: %w", err)
	}

	go ns.Start()

	if !ns.ReadyForConnections(10 * time.Second) {
		return fmt.Errorf("nats server did not become ready within 10s")
	}

	log.Printf("embedded NATS running at nats://%s:%d  store=%s", host, port, storeDir)

	if ready != nil {
		close(ready)
	}

	<-ctx.Done()

	log.Println("shutting down embedded NATS...")
	ns.Shutdown()
	ns.WaitForShutdown()
	return nil
}
