package httpx

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// webRoot writes a compiled page into a new directory: files maps names under web/dist to their content.
func webRoot(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func newTestArchive(t *testing.T) (*AssetArchive, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1, DialerRetries: 1})
	t.Cleanup(func() { client.Close() })
	return &AssetArchive{Client: client, TTL: 30 * 24 * time.Hour}, server
}

func get(t *testing.T, router http.Handler, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(method, path, nil))
	return response
}

// TestInstancesServeEachOthersAssets is a rolling release: the page comes from the new version, and the
// script it asks for may be asked of the old one (and the other way round). Either instance must have both.
func TestInstancesServeEachOthersAssets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	archive, server := newTestArchive(t)
	oldRoot := webRoot(t, map[string]string{"index.html": "old page", "assets/index-old1.js": "old script", "assets/same-9999.css": "body{}"})
	newRoot := webRoot(t, map[string]string{"index.html": "new page", "assets/index-new2.js": "new script", "assets/same-9999.css": "body{}"})
	routers := map[string]*gin.Engine{}
	for name, root := range map[string]string{"old": oldRoot, "new": newRoot} {
		if err := archive.Save(context.Background(), filepath.Join(root, "assets")); err != nil {
			t.Fatal(err)
		}
		routers[name] = gin.New()
		RegisterWeb(routers[name], root, archive)
	}
	for name, router := range routers {
		for path, want := range map[string]string{"/assets/index-old1.js": "old script", "/assets/index-new2.js": "new script", "/assets/same-9999.css": "body{}"} {
			response := get(t, router, http.MethodGet, path)
			if response.Code != http.StatusOK || response.Body.String() != want {
				t.Fatalf("the %s instance must have %s: %d %q", name, path, response.Code, response.Body)
			}
			wantType := "text/javascript"
			if strings.HasSuffix(path, ".css") {
				wantType = "text/css"
			}
			// A browser refuses to run a module script that has the wrong type.
			if got := response.Header().Get("Content-Type"); !strings.HasPrefix(got, wantType) {
				t.Fatalf("%s from the %s instance has the type %q", path, name, got)
			}
			if got := response.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
				t.Fatalf("the name changes with the content, so %s may be kept for a year: %q", path, got)
			}
			if head := get(t, router, http.MethodHead, path); head.Code != http.StatusOK || head.Body.Len() != 0 {
				t.Fatalf("HEAD %s: %d with %d bytes", path, head.Code, head.Body.Len())
			}
		}
		// The page itself is always the instance's own and never cached: it names the scripts.
		response := get(t, router, http.MethodGet, "/")
		if response.Body.String() != name+" page" || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("the %s page: %q, %q", name, response.Body, response.Header().Get("Cache-Control"))
		}
	}
	// Saving again renews the 30 days, so the files of a running version never disappear.
	server.FastForward(29 * 24 * time.Hour)
	if err := archive.Save(context.Background(), filepath.Join(newRoot, "assets")); err != nil {
		t.Fatal(err)
	}
	server.FastForward(2 * 24 * time.Hour)
	if response := get(t, routers["old"], http.MethodGet, "/assets/index-new2.js"); response.Code != http.StatusOK {
		t.Fatalf("a renewed file is kept, got %d", response.Code)
	}
	if response := get(t, routers["new"], http.MethodGet, "/assets/index-old1.js"); response.Code != http.StatusNotFound {
		t.Fatalf("30 days after its version was last seen a file is gone, got %d", response.Code)
	}
}

// TestAssetsThatDoNotExist checks that a 404 is never cached (the file may be there a second later, on
// the other instance), and that nothing outside the directory can be asked for.
func TestAssetsThatDoNotExist(t *testing.T) {
	gin.SetMode(gin.TestMode)
	archive, server := newTestArchive(t)
	root := webRoot(t, map[string]string{"index.html": "page", "secret.txt": "private-marker", "assets/index-1.js": "script", "assets/sub/deep.js": "deep"})
	if err := archive.Save(context.Background(), filepath.Join(root, "assets")); err != nil {
		t.Fatal(err)
	}
	if err := server.Set("gostream:session:x", "private-marker"); err != nil {
		t.Fatal(err)
	}
	for name, archive := range map[string]*AssetArchive{"with_archive": archive, "without": nil} {
		t.Run(name, func(t *testing.T) {
			router := gin.New()
			RegisterWeb(router, root, archive)
			for _, path := range []string{"/assets/", "/assets/missing.js", "/assets/.", "/assets/..", "/assets/../secret.txt", "/assets/..%2Fsecret.txt",
				"/assets/..%5Csecret.txt", "/assets//index-1.js", "/assets/sub", "/assets/sub/deep.js", "/assets/../../session:x"} {
				response := get(t, router, http.MethodGet, path)
				if response.Code != http.StatusNotFound || response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), "private-marker") {
					t.Fatalf("%s: %d, Cache-Control %q, %q", path, response.Code, response.Header().Get("Cache-Control"), response.Body)
				}
			}
			if response := get(t, router, http.MethodGet, "/assets/index-1.js"); response.Code != http.StatusOK || response.Body.String() != "script" {
				t.Fatalf("the instance's own file: %d %q", response.Code, response.Body)
			}
		})
	}
}

// TestAssetsWhileRedisIsDown: the archive is only for other versions. The instance's own files must not
// depend on Redis, and a file that cannot be looked up is a 404 that nobody caches.
func TestAssetsWhileRedisIsDown(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(logger) })
	archive, server := newTestArchive(t)
	root := webRoot(t, map[string]string{"index.html": "page", "assets/index-1.js": "script"})
	router := gin.New()
	RegisterWeb(router, root, archive)
	server.Close()
	if response := get(t, router, http.MethodGet, "/assets/index-1.js"); response.Code != http.StatusOK || response.Body.String() != "script" {
		t.Fatalf("the instance's own file without Redis: %d %q", response.Code, response.Body)
	}
	if response := get(t, router, http.MethodGet, "/assets/index-other.js"); response.Code != http.StatusNotFound || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("another version's file without Redis: %d, %q", response.Code, response.Header().Get("Cache-Control"))
	}
	if err := archive.Save(context.Background(), filepath.Join(root, "assets")); err == nil {
		t.Fatal("a failed save must be reported")
	}
	if err := archive.Save(context.Background(), filepath.Join(root, "nowhere")); err == nil {
		t.Fatal("a missing directory must be reported")
	}
}
