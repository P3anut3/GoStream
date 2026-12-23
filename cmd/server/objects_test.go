package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"gostream/internal/config"
	"gostream/internal/objectstore/objecttest"
)

func objectSettings(endpoint string) config.ObjectStorageConfig {
	return config.ObjectStorageConfig{Endpoint: endpoint, Region: "us-east-1", Bucket: "media", AccessKey: "api", SecretKey: "test-secret"}
}

func TestOpenObjectsWithoutASetting(t *testing.T) {
	quietLogs(t)
	if store, err := openObjects(t.Context(), config.ObjectStorageConfig{Bucket: "media"}); store != nil || err != nil {
		t.Fatalf("without an address there is no storage: %v, %v", store, err)
	}
	if store, err := openObjects(t.Context(), objectSettings("storage:8333")); store != nil || err == nil {
		t.Fatalf("an address that is none: %v, %v", store, err)
	}
}

// The API starts without the storage, and finds it when it comes.
func TestOpenObjectsWaitsForTheStorage(t *testing.T) {
	quietLogs(t)
	asked := make(chan string, 10)
	up := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-up:
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
		select {
		case asked <- r.Method + " " + r.URL.Path:
		default:
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	began := time.Now()
	if store, err := openObjects(ctx, objectSettings(server.URL)); store == nil || err != nil || time.Since(began) > 500*time.Millisecond {
		t.Fatalf("%v, %v after %v: starting must not wait for the storage", store, err, time.Since(began))
	}
	for i := range 2 {
		select {
		case request := <-asked:
			if !strings.HasSuffix(strings.TrimSuffix(request, "/"), " /media") {
				t.Fatalf("asked for %s, want the bucket", request)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("it must ask again until the bucket is there; asked %d times", i)
		}
		if i == 0 {
			close(up)
		}
	}
	// Once it is there nobody asks any more.
	time.Sleep(1200 * time.Millisecond)
	if len(asked) != 0 {
		t.Fatalf("asked again: %s", <-asked)
	}
}

// Which routes there are depends on where the files are.
func TestRoutesWithObjectStorage(t *testing.T) {
	quietLogs(t)
	redisServer := miniredis.RunT(t)
	client := newRedisClient(redisServer.Addr(), "")
	t.Cleanup(func() { client.Close() })
	store, err := openObjects(t.Context(), config.ObjectStorageConfig{Endpoint: "http://127.0.0.1:1", Region: "r", Bucket: "media", AccessKey: "a", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		self  *instance
		media bool
	}{"disk": {&instance{}, true}, "storage": {&instance{objects: store}, false}} {
		router := newRouter(nil, []byte("test-only-jwt-secret-at-least-32-bytes"), newTestFeedCursor(t), newTestStorage(t), client, false, c.self, nil, nil)
		routes := map[string]bool{}
		for _, route := range router.Routes() {
			routes[route.Method+" "+route.Path] = true
		}
		for route, want := range map[string]bool{
			"GET /media/videos/*filepath":             c.media,
			"GET /media/covers/*filepath":             c.media,
			"PUT /uploads/sessions/:id/chunks/:index": true, // with the storage it tells an old page to reload
			"POST /uploads/sessions/:id/parts/:index": !c.media,
			"POST /uploads/sessions":                  true,
			"POST /uploads/videos":                    true,
			"POST /uploads/sessions/:id/complete":     true,
		} {
			if routes[route] != want {
				t.Errorf("%s: %s registered %v, want %v", name, route, routes[route], want)
			}
		}
	}
}

func TestOpenObjectsCreatesTheBucket(t *testing.T) {
	quietLogs(t)
	settings := objecttest.Config(t)
	store, err := openObjects(t.Context(), config.ObjectStorageConfig(settings))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the bucket", func() bool {
		return store.Put(t.Context(), "covers/a.png", "image/png", strings.NewReader("x")) == nil
	})
}
