package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Uses a random project and credentials, ephemeral loopback ports, and project-
// owned volumes. It never reads .env or .env.compose and does not touch dev data.
func TestComposeEnvironmentIntegration(t *testing.T) {
	if os.Getenv("GOSTREAM_COMPOSE_TEST") != "1" {
		t.Skip("set GOSTREAM_COMPOSE_TEST=1; requires all Compose images locally")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	projectRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	randomHex := func() string {
		t.Helper()
		var b [32]byte
		if _, err := rand.Read(b[:]); err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(b[:])
	}
	project := "gostream-compose-test-" + randomHex()[:12]
	mqPassword := randomHex()
	envPath := filepath.Join(t.TempDir(), "compose.env")
	content := "COMPOSE_API_PORT=0\nCOMPOSE_API_DEBUG_PORT=0\nCOMPOSE_MYSQL_PORT=0\nCOMPOSE_REDIS_PORT=0\nCOMPOSE_AMQP_PORT=0\nCOMPOSE_RABBITMQ_UI_PORT=0\nCOMPOSE_RABBITMQ_USER=gostream\n"
	for key, value := range map[string]string{
		"COMPOSE_MYSQL_ROOT_PASSWORD": randomHex(), "COMPOSE_MYSQL_PASSWORD": randomHex(), "COMPOSE_REDIS_PASSWORD": randomHex(),
		"COMPOSE_RABBITMQ_PASSWORD": mqPassword, "JWT_SECRET": randomHex(), "GOSTREAM_FEED_CURSOR_SECRET": randomHex(),
	} {
		content += key + "=" + value + "\n"
	}
	if err := os.WriteFile(envPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	var childEnvironment []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		key = strings.ToUpper(key)
		if strings.HasPrefix(key, "COMPOSE_") || key == "JWT_SECRET" || key == "GOSTREAM_FEED_CURSOR_SECRET" {
			continue
		}
		childEnvironment = append(childEnvironment, entry)
	}
	baseArgs := []string{"compose", "--project-directory", projectRoot, "--env-file", envPath, "--project-name", project, "--file", filepath.Join(projectRoot, "compose.yaml")}
	run := func(compose bool, args ...string) string {
		t.Helper()
		if compose {
			args = append(append([]string{}, baseArgs...), args...)
		}
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Dir, cmd.Env = projectRoot, childEnvironment
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Docker test command failed: %v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	for _, image := range []string{"gostream-api:dev", "mysql:8.4.9", "redis:8-alpine", "rabbitmq:4.2-management"} {
		run(false, "image", "inspect", "--format", "{{.Id}}", image)
	}
	selector := "label=com.docker.compose.project=" + project
	if run(false, "ps", "-a", "--filter", selector, "--format", "{{.ID}}") != "" || run(false, "volume", "ls", "--filter", selector, "--format", "{{.Name}}") != "" {
		t.Fatal("random test project must not reuse existing resources")
	}
	run(true, "config", "--quiet")
	t.Cleanup(func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 90*time.Second)
		defer stop()
		args := append(append([]string{}, baseArgs...), "down", "--volumes", "--remove-orphans", "--timeout", "10")
		cmd := exec.CommandContext(cleanupCtx, "docker", args...)
		cmd.Dir, cmd.Env = projectRoot, childEnvironment
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("test project cleanup failed: %v\n%s", err, out)
		}
	})
	up := func() {
		t.Helper()
		run(true, "up", "--detach", "--wait", "--wait-timeout", "180", "--no-build", "--pull", "never")
	}
	endpoint := func(service, port string) string {
		t.Helper()
		address := run(true, "port", service, port)
		if !strings.HasPrefix(address, "127.0.0.1:") || strings.Contains(address, "\n") {
			t.Fatal("test port must use loopback only")
		}
		return "http://" + address
	}
	t.Log("starting isolated Compose project and waiting for four healthy services")
	up()
	for _, service := range []string{"api", "mysql", "redis", "rabbitmq"} {
		id := run(true, "ps", "-q", service)
		if run(false, "inspect", "--format", "{{.State.Health.Status}}", id) != "healthy" {
			t.Fatalf("%s is not healthy", service)
		}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	apiBase, mqBase := endpoint("api", "8080"), endpoint("rabbitmq", "15672")
	if os.Getenv("GOSTREAM_COMPOSE_BROWSER_TEST") == "1" {
		// Browser tests target only this disposable project, never the dev stack.
		cmd := exec.CommandContext(ctx, "node", "node_modules/@playwright/test/cli.js", "test")
		cmd.Dir = filepath.Join(projectRoot, "frontend")
		cmd.Env = append(childEnvironment, "E2E_BASE_URL="+apiBase, "GOSTREAM_ISOLATED_BROWSER=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("isolated Vue browser acceptance failed: %v\n%s", err, out)
		}
		t.Logf("isolated Vue browser acceptance passed:\n%s", out)
	}
	request := func(base, method, path, token string, body io.Reader, contentType string, want int, mq bool) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, base+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if mq {
			req.SetBasicAuth("gostream", mqPassword)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("test HTTP request %s %s failed", method, path)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s expected %d, got %d", method, path, want, resp.StatusCode)
		}
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	jsonRequest := func(base, method, path, token string, body any, want int, mq bool) []byte {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return request(base, method, path, token, bytes.NewReader(data), "application/json", want, mq)
	}
	request(apiBase, "GET", "/healthz", "", nil, "", 200, false)
	request(apiBase, "GET", "/readyz", "", nil, "", 200, false)
	if !strings.Contains(string(request(apiBase, "GET", "/", "", nil, "", 200, false)), "GoStream") {
		t.Fatal("frontend asset missing")
	}
	credentials := map[string]string{"username": "compose_test", "password": randomHex()[:32]}
	jsonRequest(apiBase, "POST", "/users", "", credentials, 201, false)
	var login struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(jsonRequest(apiBase, "POST", "/login", "", credentials, 200, false), &login); err != nil || login.Token == "" {
		t.Fatal("Compose login failed")
	}
	mp4 := []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0, 'm', 'p', '4', '2', 'i', 's', 'o', 'm'}
	var multipartBody bytes.Buffer
	writer := multipart.NewWriter(&multipartBody)
	part, err := writer.CreateFormFile("file", "compose.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(mp4); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var upload struct {
		PlayURL string `json:"play_url"`
	}
	if err := json.Unmarshal(request(apiBase, "POST", "/uploads/videos", login.Token, &multipartBody, writer.FormDataContentType(), 200, false), &upload); err != nil || !strings.HasPrefix(upload.PlayURL, "/media/videos/") {
		t.Fatal("Compose upload failed")
	}
	var published struct {
		ID uint64 `json:"id"`
	}
	if err := json.Unmarshal(jsonRequest(apiBase, "POST", "/videos", login.Token, map[string]string{"title": "Compose persistence", "play_url": upload.PlayURL, "cover_url": "/cover.svg"}, 201, false), &published); err != nil || published.ID == 0 {
		t.Fatal("Compose publish failed")
	}
	if !bytes.Equal(request(apiBase, "GET", upload.PlayURL, "", nil, "", 200, false), mp4) {
		t.Fatal("uploaded bytes changed")
	}
	redis := func(command string) string {
		t.Helper()
		return run(true, "exec", "-T", "redis", "sh", "-c", `REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli `+command)
	}
	if redis("PING") != "PONG" || redis("SET compose:fixture persistent") != "OK" {
		t.Fatal("Redis auth or write check failed")
	}
	if !strings.Contains(run(true, "exec", "-T", "redis", "redis-cli", "PING"), "NOAUTH") {
		t.Fatal("Redis must reject unauthenticated access")
	}
	jsonRequest(mqBase, "PUT", "/api/exchanges/%2F/compose-fixture", "", map[string]any{"type": "direct", "durable": true, "auto_delete": false, "internal": false, "arguments": map[string]any{}}, 201, true)
	jsonRequest(mqBase, "PUT", "/api/queues/%2F/compose-fixture", "", map[string]any{"durable": true, "auto_delete": false, "arguments": map[string]any{}}, 201, true)
	jsonRequest(mqBase, "POST", "/api/bindings/%2F/e/compose-fixture/q/compose-fixture", "", map[string]any{"routing_key": "fixture", "arguments": map[string]any{}}, 201, true)
	// Management HTTP is used only for this disposable infrastructure check;
	// future production consumers will use the AMQP client.
	var routed struct {
		Routed bool `json:"routed"`
	}
	if err := json.Unmarshal(jsonRequest(mqBase, "POST", "/api/exchanges/%2F/compose-fixture/publish", "", map[string]any{"properties": map[string]any{"delivery_mode": 2}, "routing_key": "fixture", "payload": "persistent-message", "payload_encoding": "string"}, 200, true), &routed); err != nil || !routed.Routed {
		t.Fatal("RabbitMQ test message was not routed")
	}
	t.Log("four services healthy; non-root upload, publish, Redis auth/write and durable RabbitMQ message verified")

	// The worker turns outbox events into notifications: another account likes the video, and
	// the author gets a like notification while the notifications queue drains.
	workerID := run(true, "ps", "-q", "worker")
	if run(false, "inspect", "--format", "{{.State.Status}}", workerID) != "running" {
		t.Fatal("the worker must be running")
	}
	var author, fan struct {
		ID uint64 `json:"id"`
	}
	if err := json.Unmarshal(request(apiBase, "GET", "/me", login.Token, nil, "", 200, false), &author); err != nil || author.ID == 0 {
		t.Fatal("Compose current user failed")
	}
	fanCredentials := map[string]string{"username": "compose_fan", "password": randomHex()[:32]}
	if err := json.Unmarshal(jsonRequest(apiBase, "POST", "/users", "", fanCredentials, 201, false), &fan); err != nil || fan.ID == 0 {
		t.Fatal("Compose second account failed")
	}
	var fanLogin struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(jsonRequest(apiBase, "POST", "/login", "", fanCredentials, 200, false), &fanLogin); err != nil || fanLogin.Token == "" {
		t.Fatal("Compose second login failed")
	}
	// The API does not wait for RabbitMQ to start, so its connection may come a few seconds later. From then
	// on a like goes into RabbitMQ, and the worker writes it to MySQL.
	likesAccepted := func(path string) int {
		t.Helper()
		metrics := string(request(endpoint("api", "6060"), "GET", "/metrics", "", nil, "", 200, false))
		if !strings.Contains(metrics, "\ngostream_like_queue_connected 1\n") {
			return -1
		}
		_, value, _ := strings.Cut(metrics, "\ngostream_likes_accepted_total{path=\""+path+"\"} ")
		value, _, _ = strings.Cut(value, "\n")
		n, err := strconv.Atoi(value)
		if err != nil {
			t.Fatalf("the debug port's /metrics must count the likes accepted by %s: %v", path, err)
		}
		return n
	}
	for deadline := time.Now().Add(30 * time.Second); likesAccepted("queue") < 0; time.Sleep(250 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the API did not connect to RabbitMQ")
		}
	}
	queuedBefore, directBefore := likesAccepted("queue"), likesAccepted("direct")
	// The author keeps a notification stream open, as the page does: the worker's signal for the
	// fan's like must arrive on it within seconds, long before the page's 60-second poll.
	hints, _ := notificationHints(ctx, t, apiBase, login.Token)
	request(apiBase, "PUT", fmt.Sprintf("/videos/%d/like", published.ID), fanLogin.Token, nil, "", 204, false)
	select {
	case <-hints:
		t.Log("the fan's like reached the author's notification stream through the worker and Redis")
	case <-time.After(20 * time.Second):
		t.Fatal("the author's notification stream must hear about the fan's like")
	}
	if queued, direct := likesAccepted("queue")-queuedBefore, likesAccepted("direct")-directBefore; queued != 1 || direct != 0 {
		t.Fatalf("the fan's like must go through RabbitMQ: %d queued, %d written directly", queued, direct)
	}
	t.Log("the API put the fan's like into RabbitMQ and the worker wrote it to MySQL")
	// A stream is authenticated only when it opens, so each heartbeat checks its session again: once
	// the session is deleted (a logout elsewhere, a stolen refresh token), the stream ends within 25 s.
	var fanAgain struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(jsonRequest(apiBase, "POST", "/login", "", fanCredentials, 200, false), &fanAgain); err != nil || fanAgain.Token == "" {
		t.Fatal("Compose second fan login failed")
	}
	_, fanStreamEnded := notificationHints(ctx, t, apiBase, fanAgain.Token)
	if redis("DEL gostream:auth:v1:session:"+tokenSession(t, fanAgain.Token)) != "1" {
		t.Fatal("the fan's second session must be in Redis")
	}
	select {
	case <-fanStreamEnded:
		t.Log("deleting a session ended its notification stream at the next heartbeat")
	case <-time.After(40 * time.Second):
		t.Fatal("a stream whose session is deleted must end at its next heartbeat")
	}
	// mysqlValue runs one query as the application user inside the MySQL container.
	mysqlValue := func(query string) string {
		t.Helper()
		return run(true, "exec", "-T", "mysql", "sh", "-c", `MYSQL_PWD="$MYSQL_PASSWORD" mysql -u"$MYSQL_USER" "$MYSQL_DATABASE" -N -e "`+query+`"`)
	}
	// MySQL converts TIMESTAMPs with compose.yaml's fixed +08:00, not with its default SYSTEM, which asks
	// the C library for every conversion and takes a lock of the whole process (the following feed
	// collapsed under it). Both are the same clock here: the same local time is the same instant.
	if zone := mysqlValue("SELECT CONCAT(@@global.time_zone, ' ', @@session.time_zone)"); zone != "+08:00 +08:00" {
		t.Fatalf("MySQL's time zone must be +08:00, got %q", zone)
	}
	instants := strings.Fields(mysqlValue("SELECT UNIX_TIMESTAMP('2026-12-16 12:00:00'); SET time_zone = 'SYSTEM'; SELECT UNIX_TIMESTAMP('2026-12-16 12:00:00')"))
	if len(instants) != 2 || instants[0] != instants[1] {
		t.Fatalf("+08:00 and the system's time zone must be the same clock, got %q", instants)
	}
	t.Log("MySQL converts TIMESTAMPs with +08:00, the same clock as the system's time zone")
	pendingEvents := func() string {
		t.Helper()
		return mysqlValue("SELECT COUNT(*) FROM outbox_events WHERE published_at IS NULL")
	}
	// notified counts the author's notifications of the given type about the fan and the video.
	notified := func(eventType string) string {
		t.Helper()
		return mysqlValue(fmt.Sprintf("SELECT COUNT(*) FROM notifications WHERE recipient_id = %d AND actor_id = %d AND video_id = %d AND event_type = '%s'",
			author.ID, fan.ID, published.ID, eventType))
	}
	// queued counts a queue's messages, unacknowledged ones included, without touching them.
	queued := func(queue string) string {
		t.Helper()
		for _, line := range strings.Split(run(true, "exec", "-T", "rabbitmq", "rabbitmqctl", "list_queues", "--quiet", "--no-table-headers", "name", "messages"), "\n") {
			if fields := strings.Fields(line); len(fields) == 2 && fields[0] == queue {
				return fields[1]
			}
		}
		t.Fatalf("queue %s not found", queue)
		return ""
	}
	waitFor := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(250 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting until %s", what)
			}
		}
	}
	// Every request gets an ID, sent back in X-Request-ID, and the API logs the request as one JSON
	// line with it. The Compose health check polls /readyz every few seconds; healthy probes are not
	// logged.
	requestID := "compose-" + randomHex()[:16]
	idRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/videos?page=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	idRequest.Header.Set("X-Request-ID", requestID)
	idResponse, err := client.Do(idRequest)
	if err != nil {
		t.Fatal(err)
	}
	idResponse.Body.Close()
	if idResponse.StatusCode != 200 || idResponse.Header.Get("X-Request-ID") != requestID {
		t.Fatalf("the API must answer with the request's own ID, got %d %q", idResponse.StatusCode, idResponse.Header.Get("X-Request-ID"))
	}
	var accessLine string
	waitFor("the request's access line reaches the API's log", func() bool {
		for _, line := range strings.Split(run(true, "logs", "--no-log-prefix", "api"), "\n") {
			if strings.Contains(line, requestID) {
				accessLine = line
				return true
			}
		}
		return false
	})
	var access map[string]any
	if err := json.Unmarshal([]byte(accessLine), &access); err != nil || access["msg"] != "request" || access["route"] != "/videos" ||
		access["status"] != float64(200) || access["request_id"] != requestID || access["level"] != "INFO" {
		t.Fatalf("the access line must be JSON with the request's fields, got %q", accessLine)
	}
	if strings.Contains(run(true, "logs", "--no-log-prefix", "api"), `"path":"/readyz"`) {
		t.Fatal("healthy probes must not be logged")
	}
	t.Log("the request's ID came back in X-Request-ID and its access line is JSON in the API's log; healthy probes are not logged")
	// The debug port serves /metrics and pprof and is published on the host's loopback only (endpoint
	// checks that); the public port serves neither. The request above is counted under its route
	// template, and the Go runtime's and the process's metrics are there too.
	debugBase := endpoint("api", "6060")
	metricsText := string(request(debugBase, "GET", "/metrics", "", nil, "", 200, false))
	for _, line := range []string{
		`gostream_http_requests_total{method="GET",route="/videos",status="200"} `,
		`gostream_http_request_duration_seconds_bucket{method="GET",route="/videos",le="0.0005"} `,
		"gostream_http_requests_in_flight ", "go_goroutines ", "process_resident_memory_bytes ",
	} {
		if !strings.Contains(metricsText, "\n"+line) {
			t.Fatalf("the debug port's /metrics must show %q", line)
		}
	}
	// The API opened its pool with config.yaml's limit of 50 connections and exports its statistics.
	if !strings.Contains(metricsText, "\ngo_sql_max_open_connections{db_name=\"gostream\"} 50\n") ||
		!strings.Contains(metricsText, "\ngo_sql_max_idle_closed_total{db_name=\"gostream\"} ") {
		t.Fatal("the debug port's /metrics must show the API's connection pool, limited to 50 by config.yaml")
	}
	// The API's Redis client has the breaker, and with Redis up it is closed and has rejected nothing.
	if !strings.Contains(metricsText, "\ngostream_redis_breaker_state{state=\"closed\"} 1\n") ||
		!strings.Contains(metricsText, "\ngostream_redis_breaker_rejected_total 0\n") {
		t.Fatal("the debug port's /metrics must show the API's Redis breaker, closed")
	}
	if heap := request(debugBase, "GET", "/debug/pprof/heap", "", nil, "", 200, false); len(heap) < 2 || heap[0] != 0x1f || heap[1] != 0x8b {
		t.Fatal("the debug port must serve a gzipped heap profile")
	}
	request(apiBase, "GET", "/metrics", "", nil, "", 404, false)
	request(apiBase, "GET", "/debug/pprof/", "", nil, "", 404, false)
	t.Log("the debug port on the host's loopback serves /metrics with the API's requests and a heap profile; the public port serves neither")
	// Every outbox event is sent and every queued message handled, the browser test's included,
	// and none of them ends up in the dead-letter queue.
	waitFor("the fan's like becomes a notification", func() bool { return notified("like.created") == "1" })
	waitFor("the outbox and the worker's queues are empty", func() bool {
		return pendingEvents() == "0" && queued("gostream.likes") == "0" && queued("gostream.notifications") == "0" && queued("gostream.like-counts") == "0"
	})
	// The worker counts the likes too, about a second after they arrive; the latest feed shows its count.
	waitFor("the fan's like is counted in the feed", func() bool {
		var page struct {
			Videos []struct {
				ID        uint64 `json:"id"`
				LikeCount int    `json:"like_count"`
			} `json:"videos"`
		}
		if err := json.Unmarshal(request(apiBase, "GET", "/feed", "", nil, "", 200, false), &page); err != nil {
			t.Fatal("cannot read the latest feed")
		}
		for _, v := range page.Videos {
			if v.ID == published.ID {
				return v.LikeCount == 1
			}
		}
		return false
	})
	if queued("gostream.notifications.dead") != "0" {
		t.Fatal("no event may end up in the dead-letter queue")
	}
	// fanNotifications reads the author's notifications from the fan through the API, and the
	// unread count next to them.
	fanNotifications := func(base string) (map[string]int, int) {
		t.Helper()
		var page struct {
			Notifications []struct {
				Type      string `json:"type"`
				ActorName string `json:"actor_name"`
				VideoID   uint64 `json:"video_id"`
				Read      bool   `json:"read"`
			} `json:"notifications"`
		}
		if err := json.Unmarshal(request(base, "GET", "/notifications", login.Token, nil, "", 200, false), &page); err != nil {
			t.Fatal("cannot read the author's notifications")
		}
		unread := map[string]int{}
		for _, n := range page.Notifications {
			if n.ActorName == "compose_fan" && n.VideoID == published.ID && !n.Read {
				unread[n.Type]++
			}
		}
		var count struct {
			Count int `json:"count"`
		}
		if err := json.Unmarshal(request(base, "GET", "/notifications/unread-count", login.Token, nil, "", 200, false), &count); err != nil {
			t.Fatal("cannot read the author's unread count")
		}
		return unread, count.Count
	}
	if unread, count := fanNotifications(apiBase); unread["like.created"] != 1 || count != 1 {
		t.Fatalf("the author's notification list must show the fan's like as unread, got %v and count %d", unread, count)
	}
	t.Log("worker turned the fan's like into a notification the author reads through the API")

	// Somebody who follows more than 100 authors reads the following feed from an inbox in Redis. The worker pushes
	// new videos into it, and heartbeats, which go the same way as the videos, say that the inbox has them all.
	mysqlValue("INSERT INTO users (username, password_hash) WITH RECURSIVE n AS (SELECT 1 AS i UNION ALL SELECT i + 1 FROM n WHERE i < 101) SELECT CONCAT('compose_other', i), '!' FROM n")
	mysqlValue(fmt.Sprintf("INSERT INTO follows (follower_id, followee_id) SELECT %d, id FROM users WHERE username LIKE 'compose_other%%'", fan.ID))
	request(apiBase, "PUT", fmt.Sprintf("/users/%d/follow", author.ID), fanLogin.Token, nil, "", 204, false)
	pagesFromInbox := func() string {
		t.Helper()
		_, value, _ := strings.Cut(string(request(debugBase, "GET", "/metrics", "", nil, "", 200, false)), "\ngostream_feed_following_pages_total{source=\"inbox\"} ")
		value, _, _ = strings.Cut(value, "\n")
		return value
	}
	// followingFromInbox waits until the fan's following feed is exactly the given videos and comes from the inbox.
	followingFromInbox := func(what string, want ...uint64) {
		t.Helper()
		waitFor(what, func() bool {
			var page struct {
				Videos []struct {
					ID uint64 `json:"id"`
				} `json:"videos"`
			}
			before := pagesFromInbox()
			if err := json.Unmarshal(request(apiBase, "GET", "/feed/following", fanLogin.Token, nil, "", 200, false), &page); err != nil {
				t.Fatal("cannot read the fan's following feed")
			}
			var got []uint64
			for _, v := range page.Videos {
				got = append(got, v.ID)
			}
			return before != "" && pagesFromInbox() != before && slices.Equal(got, want)
		})
	}
	followingFromInbox("the fan's following feed comes from an inbox", published.ID)
	var pushed struct {
		ID uint64 `json:"id"`
	}
	if err := json.Unmarshal(jsonRequest(apiBase, "POST", "/videos", login.Token, map[string]string{"title": "Compose push", "play_url": upload.PlayURL, "cover_url": "/cover.svg"}, 201, false), &pushed); err != nil || pushed.ID == 0 {
		t.Fatal("Compose second publish failed")
	}
	followingFromInbox("the worker has pushed the new video into the fan's inbox", pushed.ID, published.ID)
	request(apiBase, "DELETE", fmt.Sprintf("/videos/%d", pushed.ID), login.Token, nil, "", 204, false)
	followingFromInbox("the deleted video is gone from the fan's following feed", published.ID)
	t.Log("the fan's following feed comes from an inbox in Redis, into which the worker pushed a new video")

	// Chunked uploads keep their sessions in Redis, so the script that checks the per-user limit and
	// creates a session runs on real Redis here, not only on miniredis: three unfinished uploads are
	// allowed and a fourth is refused, a session is visible to its creator only and expires in 24 hours.
	type chunkSession struct {
		SessionID string `json:"session_id"`
		Chunks    int    `json:"chunks"`
		Received  []int  `json:"received"`
		State     string `json:"state"`
	}
	startChunkUpload := func(name string, want int) []byte {
		t.Helper()
		return jsonRequest(apiBase, "POST", "/uploads/sessions", login.Token, map[string]any{"filename": name, "size": 12 << 20, "md5": strings.Repeat("0123456789abcdef", 2)}, want, false)
	}
	var chunked chunkSession
	if err := json.Unmarshal(startChunkUpload("compose-1.mp4", 201), &chunked); err != nil || len(chunked.SessionID) != 32 || chunked.Chunks != 3 {
		t.Fatal("Compose chunked upload session failed")
	}
	var second chunkSession
	if err := json.Unmarshal(startChunkUpload("compose-2.mp4", 201), &second); err != nil || len(second.SessionID) != 32 {
		t.Fatal("Compose second chunked upload session failed")
	}
	var third chunkSession
	if err := json.Unmarshal(startChunkUpload("compose-3.mp4", 201), &third); err != nil || len(third.SessionID) != 32 {
		t.Fatal("Compose third chunked upload session failed")
	}
	startChunkUpload("compose-4.mp4", 429)
	var progress chunkSession
	if err := json.Unmarshal(request(apiBase, "GET", "/uploads/sessions/"+chunked.SessionID, login.Token, nil, "", 200, false), &progress); err != nil ||
		progress.SessionID != chunked.SessionID || progress.Received == nil || len(progress.Received) != 0 || progress.State != "uploading" {
		t.Fatal("Compose chunked upload progress failed")
	}
	request(apiBase, "GET", "/uploads/sessions/"+chunked.SessionID, fanLogin.Token, nil, "", 404, false)
	if ttl, err := strconv.Atoi(redis("TTL gostream:upload:v1:session:" + chunked.SessionID)); err != nil || ttl < 86000 || ttl > 86400 {
		t.Fatalf("the chunked upload session must expire in Redis within 24 hours, TTL %d (%v)", ttl, err)
	}
	if redis(fmt.Sprintf("ZCARD gostream:upload:v1:user:%d:sessions", author.ID)) != "3" {
		t.Fatal("the author's three unfinished uploads must be counted in Redis")
	}
	t.Log("three chunked upload sessions created in Redis, the fourth refused; another user cannot see them")

	// The chunks go into the uploads volume, written by the API's non-root user: the last chunk of the
	// 12 MiB upload (2 MiB) is stored and marked, one that does not match its digest is refused, and
	// cancelling the second upload frees its slot and removes its chunks.
	putChunk := func(id string, index int, body []byte, digest string, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, fmt.Sprintf("%s/uploads/sessions/%s/chunks/%d", apiBase, id, index), bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+login.Token)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Chunk-MD5", digest)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("test HTTP request PUT chunk %d failed", index)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("PUT chunk %d expected %d, got %d", index, want, resp.StatusCode)
		}
	}
	lastChunk := bytes.Repeat([]byte("c"), 2<<20)
	lastSum := md5.Sum(lastChunk)
	putChunk(chunked.SessionID, 2, lastChunk, hex.EncodeToString(lastSum[:]), 204)
	putChunk(chunked.SessionID, 2, lastChunk, strings.Repeat("0", 32), 400)
	putChunk(second.SessionID, 0, lastChunk, hex.EncodeToString(lastSum[:]), 400)
	receivedChunks := func() []int {
		t.Helper()
		var progress chunkSession
		if err := json.Unmarshal(request(apiBase, "GET", "/uploads/sessions/"+chunked.SessionID, login.Token, nil, "", 200, false), &progress); err != nil {
			t.Fatal("Compose chunked upload progress failed")
		}
		return progress.Received
	}
	if received := receivedChunks(); len(received) != 1 || received[0] != 2 {
		t.Fatalf("the stored chunk must be marked, received %v", received)
	}
	if run(true, "exec", "-T", "api", "ls", "/app/uploads/chunks/"+chunked.SessionID) != "2.part" {
		t.Fatal("the chunk must be in the uploads volume, without a temporary file")
	}
	request(apiBase, "DELETE", "/uploads/sessions/"+second.SessionID, fanLogin.Token, nil, "", 404, false)
	request(apiBase, "DELETE", "/uploads/sessions/"+second.SessionID, login.Token, nil, "", 204, false)
	request(apiBase, "GET", "/uploads/sessions/"+second.SessionID, login.Token, nil, "", 404, false)
	startChunkUpload("compose-4.mp4", 201)
	t.Log("a chunk stored in the uploads volume and marked in Redis, a wrong one refused; cancelling freed a slot")

	// While the worker is stopped, a new comment waits in the outbox.
	run(true, "stop", "--timeout", "8", "worker")
	if run(false, "inspect", "--format", "{{.State.ExitCode}}", workerID) != "0" {
		t.Fatal("the worker must exit cleanly on SIGTERM")
	}
	jsonRequest(apiBase, "POST", fmt.Sprintf("/videos/%d/comments", published.ID), fanLogin.Token, map[string]string{"content": "compose comment"}, 201, false)
	if pendingEvents() != "1" || notified("comment.created") != "0" {
		t.Fatal("while the worker is stopped the comment event must wait in the outbox")
	}

	apiID := run(true, "ps", "-q", "api")
	run(true, "stop", "--timeout", "8", "api")
	if run(false, "inspect", "--format", "{{.State.ExitCode}}", apiID) != "0" {
		t.Fatal("Compose default SIGTERM shutdown failed")
	}
	volumesBefore := strings.Fields(run(false, "volume", "ls", "--filter", selector, "--format", "{{.Name}}"))
	if len(volumesBefore) != 4 {
		t.Fatal("expected four project-owned named volumes")
	}
	sort.Strings(volumesBefore)
	run(true, "down", "--timeout", "10")
	volumesAfter := strings.Fields(run(false, "volume", "ls", "--filter", selector, "--format", "{{.Name}}"))
	sort.Strings(volumesAfter)
	if strings.Join(volumesBefore, "|") != strings.Join(volumesAfter, "|") {
		t.Fatal("down without -v must preserve named volumes")
	}
	t.Log("containers removed without -v; recreating against retained named volumes")
	up()
	apiBase, mqBase = endpoint("api", "8080"), endpoint("rabbitmq", "15672")
	if run(true, "ps", "-q", "api") == apiID {
		t.Fatal("persistence test must recreate the API container")
	}
	request(apiBase, "GET", "/me", login.Token, nil, "", 200, false)
	request(apiBase, "GET", fmt.Sprintf("/videos/%d", published.ID), "", nil, "", 200, false)
	// An unfinished chunked upload outlives the API container: its session is in Redis and its chunks
	// in the uploads volume, so it can go on where it stopped. Cancelling it then removes its chunks.
	if received := receivedChunks(); len(received) != 1 || received[0] != 2 {
		t.Fatalf("after recreation the stored chunk must still be marked, received %v", received)
	}
	if run(true, "exec", "-T", "api", "ls", "/app/uploads/chunks/"+chunked.SessionID) != "2.part" {
		t.Fatal("the chunk must still be in the uploads volume")
	}
	request(apiBase, "DELETE", "/uploads/sessions/"+chunked.SessionID, login.Token, nil, "", 204, false)
	run(true, "exec", "-T", "api", "sh", "-c", "test ! -e /app/uploads/chunks/"+chunked.SessionID)
	// A whole chunked upload merged on the real volume: the video lands in the video directory next to
	// the plain uploads (the chunks are renamed across directories of one volume), is served and
	// published like them, its chunks are removed and its slot in Redis is free. A file whose MD5 does
	// not match is refused, and its upload deleted.
	whole := make([]byte, 5<<20+1000)
	for i := range whole {
		whole[i] = byte(i % 251)
	}
	copy(whole, mp4)
	wholeSum := md5.Sum(whole)
	var merging chunkSession
	if err := json.Unmarshal(jsonRequest(apiBase, "POST", "/uploads/sessions", login.Token, map[string]any{"filename": "compose-merge.mp4", "size": len(whole), "md5": hex.EncodeToString(wholeSum[:])}, 201, false), &merging); err != nil || merging.Chunks != 2 {
		t.Fatal("Compose chunked upload session for merging failed")
	}
	for index, chunk := range [][]byte{whole[:5<<20], whole[5<<20:]} {
		sum := md5.Sum(chunk)
		putChunk(merging.SessionID, index, chunk, hex.EncodeToString(sum[:]), 204)
	}
	var merged struct {
		SavedName string `json:"saved_name"`
		PlayURL   string `json:"play_url"`
	}
	if err := json.Unmarshal(request(apiBase, "POST", "/uploads/sessions/"+merging.SessionID+"/complete", login.Token, nil, "", 200, false), &merged); err != nil || merged.SavedName != merging.SessionID+".mp4" {
		t.Fatal("Compose merging a chunked upload failed")
	}
	run(true, "exec", "-T", "api", "sh", "-c", "test -f /app/uploads/videos/"+merged.SavedName+" && test ! -e /app/uploads/chunks/"+merging.SessionID)
	if !bytes.Equal(request(apiBase, "GET", merged.PlayURL, "", nil, "", 200, false), whole) {
		t.Fatal("the merged video must be served as it was uploaded")
	}
	if redis("HGET gostream:upload:v1:session:"+merging.SessionID+" state") != "completed" || redis(fmt.Sprintf("ZSCORE gostream:upload:v1:user:%d:sessions %s", author.ID, merging.SessionID)) != "" {
		t.Fatal("the merged upload must be completed in Redis and give up its slot")
	}
	jsonRequest(apiBase, "POST", "/videos", login.Token, map[string]string{"title": "Compose chunked upload", "play_url": merged.PlayURL, "cover_url": "/cover.svg"}, 201, false)
	var wrong chunkSession
	if err := json.Unmarshal(jsonRequest(apiBase, "POST", "/uploads/sessions", login.Token, map[string]any{"filename": "compose-wrong.mp4", "size": 1000, "md5": strings.Repeat("0", 32)}, 201, false), &wrong); err != nil || len(wrong.SessionID) != 32 {
		t.Fatal("Compose chunked upload session with a wrong MD5 failed")
	}
	headSum := md5.Sum(whole[:1000])
	putChunk(wrong.SessionID, 0, whole[:1000], hex.EncodeToString(headSum[:]), 204)
	request(apiBase, "POST", "/uploads/sessions/"+wrong.SessionID+"/complete", login.Token, nil, "", 400, false)
	request(apiBase, "GET", "/uploads/sessions/"+wrong.SessionID, login.Token, nil, "", 404, false)
	run(true, "exec", "-T", "api", "sh", "-c", "test ! -e /app/uploads/chunks/"+wrong.SessionID+" && test ! -e /app/uploads/videos/"+wrong.SessionID+".mp4")
	t.Log("a chunked upload merged on the uploads volume, served and published; a wrong MD5 refused and its upload deleted")
	// Leftover chunk directories are removed by the cleanup command, run in the API container with
	// the API's configuration and volume. Older than the grace period: a live upload's directory
	// (the third upload gets a chunk), a merged upload's whose removal failed (made again here) and
	// an expired upload's (its keys deleted, as Redis does when they expire). Not counted: a
	// directory without a session that changed just now, and one that is not a session's.
	putChunk(third.SessionID, 2, lastChunk, hex.EncodeToString(lastSum[:]), 204)
	var expired chunkSession
	if err := json.Unmarshal(startChunkUpload("compose-expired.mp4", 201), &expired); err != nil || len(expired.SessionID) != 32 {
		t.Fatal("Compose chunked upload session to expire failed")
	}
	putChunk(expired.SessionID, 2, lastChunk, hex.EncodeToString(lastSum[:]), 204)
	if redis("DEL gostream:upload:v1:session:"+expired.SessionID+" gostream:upload:v1:session:"+expired.SessionID+":chunks") != "2" {
		t.Fatal("the upload to expire must have a session and a bitmap in Redis")
	}
	chunkRoot, fresh := "/app/uploads/chunks/", randomHex()[:32]
	run(true, "exec", "-T", "api", "sh", "-c", "mkdir "+chunkRoot+merging.SessionID+" "+chunkRoot+fresh+" "+chunkRoot+"notes"+
		" && touch "+chunkRoot+merging.SessionID+"/0.part "+chunkRoot+fresh+"/0.part "+chunkRoot+"notes/0.part"+
		" && touch -d '1 hour ago' "+chunkRoot+third.SessionID+" "+chunkRoot+merging.SessionID+" "+chunkRoot+expired.SessionID+" "+chunkRoot+"notes")
	cleanupCommand := func(args ...string) string {
		t.Helper()
		return run(true, append([]string{"exec", "-T", "api", "/app/gostream-cleanup-uploads"}, args...)...)
	}
	preview := cleanupCommand()
	for _, want := range []string{"预览模式", "残留分片目录（10 分钟内有改动的不算）：2 个", "会话=" + merging.SessionID + " 原因=已经合并好", "会话=" + expired.SessionID + " 原因=过期或已取消"} {
		if !strings.Contains(preview, want) {
			t.Fatalf("the cleanup preview must show %q:\n%s", want, preview)
		}
	}
	if strings.Contains(preview, third.SessionID) || strings.Contains(preview, fresh) {
		t.Fatalf("a live upload and a directory changed just now are not leftovers:\n%s", preview)
	}
	run(true, "exec", "-T", "api", "sh", "-c", "test -d "+chunkRoot+merging.SessionID+" && test -d "+chunkRoot+expired.SessionID)
	if executed := cleanupCommand("--execute"); !strings.Contains(executed, "分片目录：删除=2 失败=0") {
		t.Fatalf("the cleanup must remove the two leftovers:\n%s", executed)
	}
	run(true, "exec", "-T", "api", "sh", "-c", "test ! -e "+chunkRoot+merging.SessionID+" && test ! -e "+chunkRoot+expired.SessionID+
		" && test -f "+chunkRoot+third.SessionID+"/2.part && test -f "+chunkRoot+fresh+"/0.part && test -f "+chunkRoot+"notes/0.part")
	var thirdProgress chunkSession
	if err := json.Unmarshal(request(apiBase, "GET", "/uploads/sessions/"+third.SessionID, login.Token, nil, "", 200, false), &thirdProgress); err != nil ||
		len(thirdProgress.Received) != 1 || thirdProgress.Received[0] != 2 {
		t.Fatal("the live upload must go on where it stopped after the cleanup")
	}
	t.Log("the cleanup command in the API container removed a merged and an expired upload's chunks, and kept a live upload's, a fresh directory and a foreign one")
	if !bytes.Equal(request(apiBase, "GET", upload.PlayURL, "", nil, "", 200, false), mp4) {
		t.Fatal("media missing after container recreation")
	}
	if redis("GET compose:fixture") != "persistent" {
		t.Fatal("Redis data missing after container recreation")
	}
	var messages []struct {
		Payload string `json:"payload"`
	}
	if err := json.Unmarshal(jsonRequest(mqBase, "POST", "/api/queues/%2F/compose-fixture/get", "", map[string]any{"count": 1, "ackmode": "ack_requeue_false", "encoding": "auto", "truncate": 50000}, 200, true), &messages); err != nil || len(messages) != 1 || messages[0].Payload != "persistent-message" {
		t.Fatal("durable RabbitMQ message missing after container recreation")
	}
	// The recreated worker sends the waiting comment and turns it into a notification; the like
	// notification is still there, once.
	waitFor("the waiting comment becomes a notification", func() bool { return notified("comment.created") == "1" })
	if notified("like.created") != "1" || pendingEvents() != "0" || queued("gostream.notifications.dead") != "0" {
		t.Fatal("after recreation the like notification must be kept once and nothing may be left over")
	}
	if unread, count := fanNotifications(apiBase); unread["like.created"] != 1 || unread["comment.created"] != 1 || count != 2 {
		t.Fatalf("after recreation the author must read both notifications as unread, got %v and count %d", unread, count)
	}
	t.Log("after down/up: account/JWT, video record, chunked upload session, uploaded file, Redis value, RabbitMQ message and notification retained; the waiting comment became a notification")
}

// notificationHints opens a notification stream with the token, as the page does. The first
// channel gets a value for every hint on the stream, the second closes when the stream ends; the
// stream is closed when the test ends.
func notificationHints(ctx context.Context, t *testing.T, base, token string) (<-chan struct{}, <-chan struct{}) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/notifications/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := (&http.Client{}).Do(request) // no timeout: the response never ends by itself
	if err != nil {
		t.Fatal("cannot open the notification stream")
	}
	t.Cleanup(func() { response.Body.Close() })
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("the notification stream answered %d %q", response.StatusCode, response.Header.Get("Content-Type"))
	}
	hints, ended := make(chan struct{}, 16), make(chan struct{})
	go func() {
		defer close(ended)
		scanner := bufio.NewScanner(response.Body)
		for scanner.Scan() {
			if scanner.Text() == "event: notification" {
				select {
				case hints <- struct{}{}:
				default:
				}
			}
		}
	}()
	return hints, ended
}

// tokenSession reads the session ID from an access token, without checking the signature.
func tokenSession(t *testing.T, token string) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatal("malformed access token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		SessionID string `json:"sid"`
	}
	if err != nil || json.Unmarshal(payload, &claims) != nil || claims.SessionID == "" {
		t.Fatal("the access token carries no session")
	}
	return claims.SessionID
}
