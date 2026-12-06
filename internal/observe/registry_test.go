package observe

import "testing"

func TestNewRegistryHasTheRuntimeMetrics(t *testing.T) {
	registry := NewRegistry()
	for _, name := range []string{
		"go_goroutines", "go_memstats_heap_alloc_bytes", "go_gc_duration_seconds",
		"process_cpu_seconds_total", "process_resident_memory_bytes", "process_start_time_seconds",
	} {
		if len(gather(t, registry, name)) != 1 {
			t.Fatalf("%s is missing from the registry", name)
		}
	}
	// Each call gives a registry of its own, so the HTTP metrics can be registered in each.
	NewHTTPMetrics(registry)
	NewHTTPMetrics(NewRegistry())
}
