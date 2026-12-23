package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const header = "# pxname,svname,econ,eresp,status,hrsp_1xx,hrsp_2xx,hrsp_3xx,hrsp_4xx,hrsp_5xx,addr,\n"

const status = header +
	"web,FRONTEND,,,OPEN,0,9,0,0,9,,\n" +
	"api,api1,1,2,UP,0,100,10,5,4,172.20.0.7:8080,\n" +
	"api,api2,0,0,NOLB,0,50,0,0,0,172.20.0.8:8080,\n" +
	"api,api3,,,MAINT,,,,,,,\n" +
	"api,BACKEND,1,2,UP,0,150,10,5,4,,\n" +
	"stream,api1,0,0,UP,0,7,0,0,7,172.20.0.7:8080,\n"

var parsed = []Server{{"172.20.0.7:8080", "UP", 122, 7}, {"172.20.0.8:8080", "NOLB", 50, 0}, {"", "MAINT", 0, 0}}

func TestParse(t *testing.T) {
	servers, err := Parse(strings.NewReader(status))
	if err != nil || !slices.Equal(servers, parsed) {
		t.Fatalf("got %+v, %v", servers, err)
	}
	for _, body := range []string{"", "<html>", "# pxname,svname,status,addr\napi,api1,UP,172.20.0.7:8080\n"} {
		if _, err := Parse(strings.NewReader(body)); err == nil {
			t.Fatalf("%q must be an error, not an empty list", body)
		}
	}
}

func TestSplit(t *testing.T) {
	own, rest := Split(parsed, "172.20.0.8")
	if own != parsed[1] || rest.Total != 122 || rest.Bad != 7 {
		t.Fatalf("own %+v, rest %+v", own, rest)
	}
	// Another instance's address may begin with the same digits, and a container that is gone has none.
	for _, ip := range []string{"172.20.0.", "172.20.0", ""} {
		if own, rest := Split(parsed, ip); own != (Server{}) || rest.Total != 172 {
			t.Fatalf("%q: own %+v, rest %+v", ip, own, rest)
		}
	}
	if got := parsed[0].Since(Server{Total: 100, Bad: 7}); got.Total != 22 || got.Bad != 0 || got.Status != "UP" {
		t.Fatalf("got %+v", got)
	}
	// A gateway that was restarted counts from zero again.
	if got := parsed[1].Since(Server{Total: 100, Bad: 7}); got.Total != 0 || got.Bad != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestUp(t *testing.T) {
	for status, want := range map[string]bool{"UP": true, "UP 1/2": true, "DOWN": false, "DOWN 1/2": false, "NOLB": false, "MAINT": false, "": false} {
		if got := (Server{Status: status}).Up(); got != want {
			t.Errorf("%q: %v", status, got)
		}
	}
}

func TestRead(t *testing.T) {
	code := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/;csv" {
			t.Errorf("asked for %s", r.URL)
		}
		w.WriteHeader(code)
		w.Write([]byte(status))
	}))
	address := strings.TrimPrefix(server.URL, "http://")
	client := &http.Client{Timeout: 5 * time.Second}
	if servers, err := Read(context.Background(), client, address); err != nil || !slices.Equal(servers, parsed) {
		t.Fatalf("got %+v, %v", servers, err)
	}
	code = http.StatusServiceUnavailable
	if _, err := Read(context.Background(), client, address); err == nil {
		t.Fatal("an error page is not a status")
	}
	server.Close()
	if _, err := Read(context.Background(), client, address); err == nil {
		t.Fatal("no gateway is an error")
	}
}
