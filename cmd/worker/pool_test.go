package main

import (
	"testing"
	"time"
)

// The worker keeps every connection it opens (no churn), within a small limit, and renews them.
func TestWorkerPoolKeepsItsConnections(t *testing.T) {
	p := workerPool
	if p.MaxOpen != 10 || p.MaxIdle != p.MaxOpen || p.MaxLifetime != 3*time.Minute || p.MaxIdleTime != time.Minute {
		t.Fatalf("10 connections, all kept when idle, renewed every 3 minutes, closed after a minute idle: %+v", p)
	}
}
