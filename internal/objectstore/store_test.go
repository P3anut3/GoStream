package objectstore

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testConfig(endpoint string) Config {
	return Config{Endpoint: endpoint, Region: "us-east-1", Bucket: "media", AccessKey: "key", SecretKey: "a-secret-of-the-test"}
}

func TestNewChecksItsSettings(t *testing.T) {
	good := testConfig("http://storage:8333")
	if _, err := New(good); err != nil {
		t.Fatal(err)
	}
	slash := good
	slash.Endpoint += "/"
	if _, err := New(slash); err != nil {
		t.Fatalf("a slash at the end does no harm: %v", err)
	}
	for name, change := range map[string]func(*Config){
		"no address":      func(c *Config) { c.Endpoint = "" },
		"no scheme":       func(c *Config) { c.Endpoint = "storage:8333" },
		"another scheme":  func(c *Config) { c.Endpoint = "ftp://storage" },
		"no host":         func(c *Config) { c.Endpoint = "http://" },
		"a path":          func(c *Config) { c.Endpoint = "http://storage:8333/media" },
		"no bucket":       func(c *Config) { c.Bucket = "" },
		"no access key":   func(c *Config) { c.AccessKey = "" },
		"no secret key":   func(c *Config) { c.SecretKey = "" },
		"not even an URL": func(c *Config) { c.Endpoint = "http://[::1" },
		"a newline in it": func(c *Config) { c.Endpoint = "http://a\nb" },
	} {
		cfg := good
		change(&cfg)
		_, err := New(cfg)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), good.SecretKey) {
			t.Errorf("%s: the error must not show the secret key", name)
		}
	}
}

// The page sends a part to the address it was opened from, so the address has no host; what must not be changed
// is in the signature.
func TestSignPart(t *testing.T) {
	store, err := New(testConfig("http://storage:8333"))
	if err != nil {
		t.Fatal(err)
	}
	const digest = "0123456789abcdef0123456789abcdef"
	part, err := store.SignPart(context.Background(), "videos/a b.mp4", "up/1", 3, 5<<20, digest, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	sum, _ := hex.DecodeString(digest)
	if part.ContentMD5 != base64.StdEncoding.EncodeToString(sum) {
		t.Errorf("Content-MD5 is %q", part.ContentMD5)
	}
	address, err := url.Parse(part.URL)
	if err != nil || address.Host != "" || address.Scheme != "" || address.Path != "/media/videos/a b.mp4" {
		t.Fatalf("the address must be a path on the page's own host, got %q (%v)", part.URL, err)
	}
	query := address.Query()
	for name, want := range map[string]string{"partNumber": "3", "uploadId": "up/1", "X-Amz-Expires": "900", "X-Amz-SignedHeaders": "content-length;content-md5;host"} {
		if got := query.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if query.Get("X-Amz-Signature") == "" || strings.Contains(part.URL, "a-secret-of-the-test") {
		t.Errorf("the address must carry a signature and not the secret: %q", part.URL)
	}
	for _, wrong := range []string{"", "0123", digest + "00", strings.Repeat("g", 32)} {
		if _, err := store.SignPart(context.Background(), "k", "u", 1, 1, wrong, time.Minute); err == nil {
			t.Errorf("digest %q: accepted", wrong)
		}
	}
}

// answer is what the fake storage of a test says to every request.
func answering(t *testing.T, answer http.HandlerFunc) *Store {
	t.Helper()
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	store, err := New(testConfig(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func refuse(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+code+`</Code><Message>the storage says no</Message></Error>`)
	}
}

func TestWhatIsNotThere(t *testing.T) {
	ctx := context.Background()
	for _, code := range []string{"NoSuchKey", "NoSuchUpload", "NoSuchBucket"} {
		store := answering(t, refuse(http.StatusNotFound, code))
		if _, err := store.ReadStart(ctx, "k", 10); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: ReadStart says %v", code, err)
		}
		if _, err := store.Parts(ctx, "k", "u"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: Parts says %v", code, err)
		}
		if err := store.CompleteParts(ctx, "k", "u", []Part{{Number: 1, ETag: "e"}}); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: CompleteParts says %v", code, err)
		}
		// Removing what is already gone is what the caller wanted.
		if err := store.AbortParts(ctx, "k", "u"); err != nil {
			t.Errorf("%s: AbortParts says %v", code, err)
		}
		if err := store.Delete(ctx, "k"); err != nil {
			t.Errorf("%s: Delete says %v", code, err)
		}
	}
	// HEAD has no body, so there is only the status.
	store := answering(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
	if _, err := store.Size(ctx, "k"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Size says %v", err)
	}
}

func TestOtherErrorsAreErrors(t *testing.T) {
	ctx := context.Background()
	store := answering(t, refuse(http.StatusForbidden, "AccessDenied"))
	for name, call := range map[string]func() error{
		"Put":           func() error { return store.Put(ctx, "k", "video/mp4", strings.NewReader("x")) },
		"Delete":        func() error { return store.Delete(ctx, "k") },
		"Size":          func() error { _, err := store.Size(ctx, "k"); return err },
		"ReadStart":     func() error { _, err := store.ReadStart(ctx, "k", 1); return err },
		"StartParts":    func() error { _, err := store.StartParts(ctx, "k", "video/mp4"); return err },
		"Parts":         func() error { _, err := store.Parts(ctx, "k", "u"); return err },
		"CompleteParts": func() error { return store.CompleteParts(ctx, "k", "u", nil) },
		"AbortParts":    func() error { return store.AbortParts(ctx, "k", "u") },
		"Uploads":       func() error { _, err := store.Uploads(ctx, "videos/", 10); return err },
		"EnsureBucket":  func() error { return store.EnsureBucket(ctx) },
	} {
		if err := call(); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v, want an error that is not ErrNotFound", name, err)
		}
	}
}

// What goes over the wire when a file is stored: the storage repeats these headers to everybody who reads it.
func TestPutSendsWhatReadersWillSee(t *testing.T) {
	var got *http.Request
	var body []byte
	store := answering(t, func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
	})
	if err := store.Put(context.Background(), "covers/a.png", "image/png", strings.NewReader("the picture")); err != nil {
		t.Fatal(err)
	}
	if got.Method != http.MethodPut || got.URL.Path != "/media/covers/a.png" || string(body) != "the picture" || got.ContentLength != 11 {
		t.Errorf("%s %s, %d bytes: %q", got.Method, got.URL.Path, got.ContentLength, body)
	}
	if got.Header.Get("Content-Type") != "image/png" || got.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("Content-Type %q, Cache-Control %q", got.Header.Get("Content-Type"), got.Header.Get("Cache-Control"))
	}
}

// Only the start is asked for, and only the start is kept when the storage sends the whole file all the same.
func TestReadStartReadsNoMore(t *testing.T) {
	var asked string
	store := answering(t, func(w http.ResponseWriter, r *http.Request) {
		asked = r.Header.Get("Range")
		_, _ = io.WriteString(w, "a file that is longer than that")
	})
	if start, err := store.ReadStart(context.Background(), "k", 6); err != nil || string(start) != "a file" || asked != "bytes=0-5" {
		t.Fatalf("asked for %q, got %q, %v", asked, start, err)
	}
}

// A list that does not fit into one answer is continued where the last one ended.
func TestUploadsReadsEveryPage(t *testing.T) {
	store := answering(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		key, more := "videos/a.mp4", "<IsTruncated>true</IsTruncated><NextKeyMarker>videos/a.mp4</NextKeyMarker><NextUploadIdMarker>id-a</NextUploadIdMarker>"
		if q.Get("key-marker") == "videos/a.mp4" && q.Get("upload-id-marker") == "id-a" {
			key, more = "videos/b.mp4", "<IsTruncated>false</IsTruncated>"
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, "<ListMultipartUploadsResult>"+more+"<Upload><Key>"+key+"</Key><UploadId>id</UploadId><Initiated>2026-12-23T10:00:00.000Z</Initiated></Upload></ListMultipartUploadsResult>")
	})
	uploads, err := store.Uploads(context.Background(), "videos/", 10)
	if err != nil || len(uploads) != 2 || uploads[0].Key != "videos/a.mp4" || uploads[1].Key != "videos/b.mp4" {
		t.Fatalf("%+v, %v", uploads, err)
	}
}

// A storage that is busy for a moment gets one more try, and not more: the user is waiting.
func TestOneMoreTry(t *testing.T) {
	var requests atomic.Int32
	store := answering(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		refuse(http.StatusServiceUnavailable, "SlowDown")(w, r)
	})
	if err := store.Delete(context.Background(), "k"); err == nil || requests.Load() != 2 {
		t.Fatalf("%v after %d requests, want an error after 2", err, requests.Load())
	}
}

func TestEnsureBucket(t *testing.T) {
	var methods []string
	created := func(answer http.HandlerFunc) *Store {
		methods = nil
		return answering(t, func(w http.ResponseWriter, r *http.Request) {
			methods = append(methods, r.Method+" "+r.URL.Path)
			answer(w, r)
		})
	}
	there := created(func(w http.ResponseWriter, r *http.Request) {})
	if err := there.EnsureBucket(context.Background()); err != nil || strings.Join(methods, ",") != "HEAD /media" {
		t.Errorf("a bucket that is there: %v, %v", err, methods)
	}
	missing := created(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if err := missing.EnsureBucket(context.Background()); err != nil || strings.Join(methods, ",") != "HEAD /media,PUT /media" {
		t.Errorf("a missing bucket: %v, %v", err, methods)
	}
	// Another instance was a moment faster.
	for _, code := range []string{"BucketAlreadyOwnedByYou", "BucketAlreadyExists"} {
		raced := created(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			refuse(http.StatusConflict, code)(w, r)
		})
		if err := raced.EnsureBucket(context.Background()); err != nil {
			t.Errorf("%s: %v", code, err)
		}
	}
}
