package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"gostream/internal/observe"
)

func TestStartDebugServerIsOffWithoutAnAddress(t *testing.T) {
	server, err := startDebugServer("", http.NotFoundHandler())
	if server != nil || err != nil {
		t.Fatalf("an empty address keeps the debug port off, got %v %v", server, err)
	}
}

func TestStartDebugServerServesUntilShutdown(t *testing.T) {
	server, err := startDebugServer("127.0.0.1:0", observe.NewDebugHandler(observe.NewRegistry()))
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + server.Addr
	client := &http.Client{Timeout: 10 * time.Second}
	get := func(path string) (int, string) {
		t.Helper()
		response, err := client.Get(base + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(body)
	}
	if code, body := get("/metrics"); code != http.StatusOK || !strings.Contains(body, "go_goroutines ") {
		t.Fatalf("the debug port must serve the registry's metrics, got %d", code)
	}
	// Slow clients are bounded. pprof extends the write deadline of the response it samples for, so a
	// profile may run longer than the write timeout; a short one comes back through the real server.
	if server.ReadHeaderTimeout != 5*time.Second || server.WriteTimeout != 30*time.Second {
		t.Fatalf("timeouts are %v and %v", server.ReadHeaderTimeout, server.WriteTimeout)
	}
	if code, body := get("/debug/pprof/profile?seconds=1"); code != http.StatusOK || len(body) < 2 || body[0] != 0x1f || body[1] != 0x8b {
		t.Fatalf("the debug port must serve a gzipped CPU profile, got %d", code)
	}
	// The port is taken: another debug server on it fails at once instead of silently not serving.
	if second, err := startDebugServer(server.Addr, http.NotFoundHandler()); err == nil {
		second.Close()
		t.Fatal("a debug address already in use must be an error")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if response, err := client.Get(base + "/metrics"); err == nil {
		response.Body.Close()
		t.Fatal("after Shutdown the debug port must be closed")
	}
}
