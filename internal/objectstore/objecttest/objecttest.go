// Package objecttest gives the integration tests a bucket of their own on a real S3 server.
package objecttest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"os"
	"testing"
	"time"

	"gostream/internal/objectstore"
)

// Endpoint is where the test server is; the test is skipped without one. scripts/integration-test.sh and the CI
// integration job start a disposable SeaweedFS and set the three variables.
func Endpoint(t *testing.T) string {
	t.Helper()
	endpoint := os.Getenv("GOSTREAM_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("set GOSTREAM_TEST_S3_ENDPOINT, GOSTREAM_TEST_S3_ACCESS_KEY and GOSTREAM_TEST_S3_SECRET_KEY")
	}
	return endpoint
}

// Config returns the settings of a new bucket name on the test server. Nothing is created yet.
func Config(t *testing.T) objectstore.Config {
	t.Helper()
	endpoint := Endpoint(t)
	name := make([]byte, 6)
	_, _ = rand.Read(name)
	return objectstore.Config{Endpoint: endpoint, Region: "us-east-1", Bucket: "gostream-test-" + hex.EncodeToString(name),
		AccessKey: os.Getenv("GOSTREAM_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("GOSTREAM_TEST_S3_SECRET_KEY")}
}

// Open returns a store on a new, empty bucket. The server is disposable, so the bucket stays behind.
func Open(t *testing.T) *objectstore.Store {
	t.Helper()
	store, err := objectstore.New(Config(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	return store
}

// Put sends body to a signed part address the way the page does and returns the status code.
func Put(t *testing.T, endpoint string, part objectstore.SignedPart, body []byte) int {
	t.Helper()
	return PutWith(t, endpoint+part.URL, map[string]string{"Content-MD5": part.ContentMD5}, body)
}

// PutWith is Put with an address and headers of the test's own.
func PutWith(t *testing.T, address string, header map[string]string, body []byte) int {
	t.Helper()
	request, err := http.NewRequest(http.MethodPut, address, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.ContentLength = int64(len(body))
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	return response.StatusCode
}
