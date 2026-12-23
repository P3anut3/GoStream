package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// requestTimeout is how long a request of the drills waits for its answer, unless a drill says
// otherwise: long enough for every timeout of the API (Redis waits at most about a second), short
// enough to show a request that hangs.
const requestTimeout = 5 * time.Second

// apiClient sends the drills' requests to the API. Every request has a timeout of its own, carried
// by its context; the client has none, so that notification streams can stay open.
type apiClient struct {
	base    string
	client  *http.Client
	timeout time.Duration // of a request that does not bring its own
}

func newAPIClient(base string) *apiClient {
	transport := &http.Transport{
		Proxy:               nil, // straight to the published port, whatever HTTP_PROXY says
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     30 * time.Second,
		// Opening a notification stream has no deadline of its own until the headers arrive; this bounds
		// it. It must be longer than every request timeout of the drills (30 seconds at most).
		ResponseHeaderTimeout: 35 * time.Second,
	}
	return &apiClient{base: strings.TrimRight(base, "/"), client: &http.Client{Transport: transport}, timeout: requestTimeout}
}

// freshConnections returns a client that opens a new connection for every request. When a connection that was used
// before is cut, net/http repeats a GET by itself, and a request that the gateway lost would look like a good one.
func (a *apiClient) freshConnections(timeout time.Duration) *apiClient {
	transport := a.client.Transport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	return &apiClient{base: a.base, client: &http.Client{Transport: transport}, timeout: timeout}
}

// call is one request.
type call struct {
	method  string
	path    string
	token   string
	body    any // sent as JSON; a []byte is sent as it is
	out     any // gets a 2xx answer, decoded from JSON; a *[]byte gets it as it is
	header  http.Header
	timeout time.Duration
}

// do sends c and returns the status code. The body is read to the end so that the connection can
// carry the next request; an error means that no complete answer came.
func (a *apiClient) do(ctx context.Context, c call) (int, error) {
	if c.timeout <= 0 {
		c.timeout = a.timeout
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var body io.Reader
	data, raw := c.body.([]byte)
	if c.body != nil {
		if !raw {
			var err error
			if data, err = json.Marshal(c.body); err != nil {
				return 0, err
			}
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, c.method, a.base+c.path, body)
	if err != nil {
		return 0, err
	}
	if c.body != nil && !raw {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
	for name, values := range c.header {
		request.Header[name] = values
	}
	response, err := a.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if c.out != nil && response.StatusCode/100 == 2 {
		if file, ok := c.out.(*[]byte); ok {
			*file, err = io.ReadAll(response.Body)
		} else if err = json.NewDecoder(response.Body).Decode(c.out); err != nil {
			err = fmt.Errorf("%s %s: decode the answer: %w", c.method, c.path, err)
		}
		if err != nil {
			return response.StatusCode, err
		}
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		return response.StatusCode, err
	}
	return response.StatusCode, nil
}

// get sends a GET with the given timeout, 0 meaning the client's own; token may be empty.
func (a *apiClient) get(ctx context.Context, path, token string, timeout time.Duration) (int, error) {
	return a.do(ctx, call{method: http.MethodGet, path: path, token: token, timeout: timeout})
}

// stream is an open notification stream (GET /notifications/stream). It notes when every
// "event: notification" arrives and when the server ended the stream.
type stream struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	events  []time.Time
	closing bool      // close was called: the end is ours, not the server's
	endedAt time.Time // when the server ended the stream; zero while it is open
	endedBy string    // how it ended
}

// connectTimeout is how long openStream waits for the ": connected" line (a variable for the tests).
var connectTimeout = 5 * time.Second

// openStream opens token's notification stream and waits for its ": connected" line. With a status
// other than 200 it returns that status and no stream.
func (a *apiClient) openStream(token string) (*stream, int, error) {
	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+"/notifications/stream", nil)
	if err != nil {
		cancel()
		return nil, 0, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "text/event-stream")
	response, err := a.client.Do(request)
	if err != nil {
		cancel()
		return nil, 0, err
	}
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		cancel()
		return nil, response.StatusCode, nil
	}
	s := &stream{cancel: cancel, done: make(chan struct{})}
	ready := make(chan error, 1)
	go s.read(response.Body, ready)
	timer := time.NewTimer(connectTimeout)
	defer timer.Stop()
	select {
	case err := <-ready:
		if err != nil {
			s.close()
			return nil, http.StatusOK, fmt.Errorf("stream ended before \": connected\": %w", err)
		}
	case <-timer.C:
		s.close()
		return nil, http.StatusOK, fmt.Errorf("no \": connected\" within %s", connectTimeout)
	}
	return s, http.StatusOK, nil
}

// read reads the stream until it ends. It sends nil to ready at ": connected", or the error when the
// stream ends before.
func (s *stream) read(body io.ReadCloser, ready chan<- error) {
	defer close(s.done)
	defer body.Close()
	reader := bufio.NewReader(body)
	connected := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if !connected {
				ready <- err
			}
			s.mu.Lock()
			if !s.closing {
				s.endedAt, s.endedBy = time.Now(), errorKind(err)
			}
			s.mu.Unlock()
			return
		}
		switch strings.TrimRight(line, "\r\n") {
		case ": connected":
			if !connected {
				connected = true
				ready <- nil
			}
		case "event: notification":
			s.mu.Lock()
			s.events = append(s.events, time.Now())
			s.mu.Unlock()
		}
	}
}

// close ends the stream from this side and waits for its reader.
func (s *stream) close() {
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	s.cancel()
	<-s.done
}

// eventsBetween counts the events that arrived in [from, to).
func (s *stream) eventsBetween(from, to time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, at := range s.events {
		if !at.Before(from) && at.Before(to) {
			n++
		}
	}
	return n
}

// firstEventAfter returns when the first event at or after t arrived, or zero.
func (s *stream) firstEventAfter(t time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, at := range s.events {
		if !at.Before(t) {
			return at
		}
	}
	return time.Time{}
}

// ended says when and how the server ended the stream; the time is zero while it is open.
func (s *stream) ended() (time.Time, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.endedAt, s.endedBy
}

// errNoPairs means that every fan already liked every video: the drills' likes are used up.
var errNoPairs = errors.New("every fan already liked every video")
