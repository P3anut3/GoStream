package main

import (
	"bufio"
	"bytes"
	"cmp"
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
	// GOSTREAM_DOCKER_IMAGE tests another image and leaves the development tag alone.
	apiImage := cmp.Or(os.Getenv("GOSTREAM_DOCKER_IMAGE"), "gostream-api:dev")
	content := "COMPOSE_API_IMAGE=" + apiImage + "\nCOMPOSE_API_PORT=0\nCOMPOSE_API_DEBUG_PORTS=0\nCOMPOSE_GATEWAY_ADMIN_PORT=0\nCOMPOSE_MYSQL_PORT=0\nCOMPOSE_REDIS_PORT=0\nCOMPOSE_AMQP_PORT=0\nCOMPOSE_RABBITMQ_UI_PORT=0\nCOMPOSE_RABBITMQ_USER=gostream\n"
	for key, value := range map[string]string{
		"COMPOSE_MYSQL_ROOT_PASSWORD": randomHex(), "COMPOSE_MYSQL_PASSWORD": randomHex(), "COMPOSE_REDIS_PASSWORD": randomHex(),
		"COMPOSE_STORAGE_SECRET_KEY": randomHex(), "COMPOSE_RABBITMQ_PASSWORD": mqPassword, "JWT_SECRET": randomHex(), "GOSTREAM_FEED_CURSOR_SECRET": randomHex(),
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
	for _, image := range []string{apiImage, "mysql:8.4.9", "redis:8-alpine", "rabbitmq:4.2-management", "haproxy:3.2-alpine", "chrislusf/seaweedfs:4.59"} {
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
	endpoint := func(service, port string, options ...string) string {
		t.Helper()
		address := run(true, append(append([]string{"port"}, options...), service, port)...)
		if !strings.HasPrefix(address, "127.0.0.1:") || strings.Contains(address, "\n") {
			t.Fatal("test port must use loopback only")
		}
		return "http://" + address
	}
	t.Log("starting isolated Compose project and waiting for six healthy services")
	up()
	for service, instances := range map[string]int{"gateway": 1, "api": 2, "storage": 1, "mysql": 1, "redis": 1, "rabbitmq": 1} {
		ids := strings.Fields(run(true, "ps", "-q", service))
		if len(ids) != instances {
			t.Fatalf("%s must run %d times, got %d", service, instances, len(ids))
		}
		for _, id := range ids {
			if run(false, "inspect", "--format", "{{.State.Health.Status}}", id) != "healthy" {
				t.Fatalf("%s is not healthy", service)
			}
		}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	// Everything a browser asks for goes to the gateway, which picks one of the two API instances.
	apiBase, mqBase := endpoint("gateway", "8080"), endpoint("rabbitmq", "15672")
	for _, id := range strings.Fields(run(true, "ps", "-q", "api", "storage")) {
		// Only the gateway leads in: the API trusts the client address that the gateway writes, and the storage
		// must not be asked for anything but single files.
		for _, port := range []string{"8080", "8333"} {
			if published := run(false, "inspect", "--format", `{{range index .NetworkSettings.Ports "`+port+`/tcp"}}{{.HostPort}}{{end}}`, id); published != "" {
				t.Fatalf("port %s must not be published, got %q", port, published)
			}
		}
	}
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
	request(apiBase, "GET", "/healthz/mysql", "", nil, "", 200, false)
	request(endpoint("gateway", "8404"), "GET", "/healthz", "", nil, "", 200, false)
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
	t.Log("all services healthy; upload, publish, Redis auth/write and durable RabbitMQ message verified")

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
	// Every instance counts for itself, on a debug port of its own.
	debugBases := []string{endpoint("api", "6060", "--index", "1"), endpoint("api", "6060", "--index", "2")}
	metricsOf := func(base string) string {
		t.Helper()
		return string(request(base, "GET", "/metrics", "", nil, "", 200, false))
	}
	metricValue := func(metrics, name string) (int, bool) {
		_, value, found := strings.Cut(metrics, "\n"+name+" ")
		value, _, _ = strings.Cut(value, "\n")
		n, err := strconv.Atoi(value)
		return n, found && err == nil
	}
	likesAccepted := func(path string) int {
		t.Helper()
		sum := 0
		for _, base := range debugBases {
			metrics := metricsOf(base)
			if !strings.Contains(metrics, "\ngostream_like_queue_connected 1\n") {
				return -1
			}
			n, ok := metricValue(metrics, "gostream_likes_accepted_total{path=\""+path+"\"}")
			if !ok {
				t.Fatalf("the debug port's /metrics must count the likes accepted by %s", path)
			}
			sum += n
		}
		return sum
	}
	for deadline := time.Now().Add(30 * time.Second); likesAccepted("queue") < 0; time.Sleep(250 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("both API instances must connect to RabbitMQ")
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
	// Someone who reloads the page closes one stream and opens the next. The gateway passes the end on, so an
	// instance drops the old stream at once and not at its next heartbeat; a user may hold five per instance. It
	// also passes on every piece as it comes: by default small ones wait 200 ms for more.
	fastest := time.Minute
	for n := range 12 {
		status, took := reopenStream(ctx, t, apiBase, fanLogin.Token)
		if status != http.StatusOK {
			t.Fatalf("notification stream %d, each opened after the one before was closed: status %d", n+1, status)
		}
		fastest = min(fastest, took)
	}
	if fastest > 150*time.Millisecond {
		t.Fatalf("the first line of a notification stream took at least %v through the gateway", fastest)
	}
	t.Logf("12 notification streams opened and closed in a row; the first line came after %v at best", fastest.Round(100*time.Microsecond))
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
	const pretended = "203.0.113.9"
	idRequest.Header.Set("X-Forwarded-For", pretended) // anybody can write this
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
	// The API sees who asked the gateway, not the gateway itself, and not what the client says about itself: rate
	// limits and logs are about clients.
	gatewayAddress := run(false, "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", run(true, "ps", "-q", "gateway"))
	if ip, _ := access["client_ip"].(string); ip == "" || ip == gatewayAddress || ip == pretended {
		t.Fatalf("the access line must have the client's real address, got %q (the gateway is %s, the client pretended to be %s)", access["client_ip"], gatewayAddress, pretended)
	}
	t.Log("the request's ID came back in X-Request-ID and its access line is JSON in the API's log, with the client's address; healthy probes are not logged")
	// The debug port serves /metrics and pprof and is published on the host's loopback only (endpoint
	// checks that); the public port serves neither. The request above is counted under its route
	// template, and the Go runtime's and the process's metrics are there too.
	// The gateway shares the requests out: both instances get some of twenty.
	for range 20 {
		request(apiBase, "GET", "/videos?page=1", "", nil, "", 200, false)
	}
	debugBase := debugBases[0]
	if other := metricsOf(debugBases[1]); !strings.Contains(other, "\n"+`gostream_http_requests_total{method="GET",route="/videos",status="200"} `) {
		t.Fatal("the second instance must get requests too")
	}
	metricsText := metricsOf(debugBase)
	for _, line := range []string{
		`gostream_http_requests_total{method="GET",route="/videos",status="200"} `,
		`gostream_http_request_duration_seconds_bucket{method="GET",route="/videos",le="0.0005"} `,
		"gostream_http_requests_in_flight ", "go_goroutines ", "process_resident_memory_bytes ",
	} {
		if !strings.Contains(metricsText, "\n"+line) {
			t.Fatalf("the debug port's /metrics must show %q", line)
		}
	}
	// The API opened its pool with compose.yaml's limit of 40 connections, so that three instances (two and one
	// more during a release) and the worker fit into MySQL's 151, and exports its statistics.
	if !strings.Contains(metricsText, "\ngo_sql_max_open_connections{db_name=\"gostream\"} 40\n") ||
		!strings.Contains(metricsText, "\ngo_sql_max_idle_closed_total{db_name=\"gostream\"} ") {
		t.Fatal("the debug port's /metrics must show the API's connection pool, limited to 40 by compose.yaml")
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
	pagesFromInbox := func() int {
		t.Helper()
		sum := 0
		for _, base := range debugBases {
			n, _ := metricValue(metricsOf(base), `gostream_feed_following_pages_total{source="inbox"}`)
			sum += n
		}
		return sum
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
			return pagesFromInbox() > before && slices.Equal(got, want)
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
	// Both instances keep the video in their memory for a few seconds. When one of them deletes it, the other
	// one hears of it through Redis and does not go on showing it.
	seen := func(want int) (all bool) {
		t.Helper()
		all = true
		for range 10 {
			response, err := client.Get(fmt.Sprintf("%s/videos/%d", apiBase, pushed.ID))
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			all = all && response.StatusCode == want
		}
		return all
	}
	if !seen(200) {
		t.Fatal("the new video must be readable on both instances")
	}
	request(apiBase, "DELETE", fmt.Sprintf("/videos/%d", pushed.ID), login.Token, nil, "", 204, false)
	time.Sleep(200 * time.Millisecond) // far less than the 5 seconds for which an instance keeps a video
	if !seen(404) {
		t.Fatal("a video that one instance deleted must be gone from the other one's memory too")
	}
	t.Log("a video deleted on one instance was gone from both within 200 ms")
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
		Direct    bool   `json:"direct"`
	}
	startUpload := func(name string, size int, want int) chunkSession {
		t.Helper()
		var session chunkSession
		data := jsonRequest(apiBase, "POST", "/uploads/sessions", login.Token, map[string]any{"filename": name, "size": size, "md5": strings.Repeat("0123456789abcdef", 2)}, want, false)
		if err := json.Unmarshal(data, &session); want == 201 && (err != nil || len(session.SessionID) != 32 || !session.Direct) {
			t.Fatalf("starting the upload %s failed: %s", name, data)
		}
		return session
	}
	progress := func(id string) chunkSession {
		t.Helper()
		var session chunkSession
		if err := json.Unmarshal(request(apiBase, "GET", "/uploads/sessions/"+id, login.Token, nil, "", 200, false), &session); err != nil || session.SessionID != id || session.Received == nil {
			t.Fatal("Compose chunked upload progress failed")
		}
		return session
	}
	unfinished := startUpload("compose-1.mp4", 12<<20, 201)
	second, third := startUpload("compose-2.mp4", 12<<20, 201), startUpload("compose-3.mp4", 12<<20, 201)
	startUpload("compose-4.mp4", 12<<20, 429)
	if session := progress(unfinished.SessionID); session.Chunks != 3 || len(session.Received) != 0 || session.State != "uploading" {
		t.Fatalf("a new upload has received nothing: %+v", session)
	}
	request(apiBase, "GET", "/uploads/sessions/"+unfinished.SessionID, fanLogin.Token, nil, "", 404, false)
	if ttl, err := strconv.Atoi(redis("TTL gostream:upload:v1:session:" + unfinished.SessionID)); err != nil || ttl < 86000 || ttl > 86400 {
		t.Fatalf("the chunked upload session must expire in Redis within 24 hours, TTL %d (%v)", ttl, err)
	}
	if redis(fmt.Sprintf("ZCARD gostream:upload:v1:user:%d:sessions", author.ID)) != "3" {
		t.Fatal("the author's three unfinished uploads must be counted in Redis")
	}
	t.Log("three chunked upload sessions created in Redis, the fourth refused; another user cannot see them")

	// The page asks the API for the address of a chunk and sends the chunk there: through the gateway into the
	// storage, past the API. The storage takes exactly the bytes that the address was signed for.
	sum := func(data []byte) string {
		digest := md5.Sum(data)
		return hex.EncodeToString(digest[:])
	}
	chunkAddress := func(id string, index int, digest string) (string, string) {
		t.Helper()
		var address struct {
			URL string `json:"url"`
			MD5 string `json:"content_md5"`
		}
		data := jsonRequest(apiBase, "POST", fmt.Sprintf("/uploads/sessions/%s/parts/%d", id, index), login.Token, map[string]string{"md5": digest}, 200, false)
		if err := json.Unmarshal(data, &address); err != nil || !strings.HasPrefix(address.URL, "/gostream-media/videos/"+id+".mp4?") || address.MD5 == "" {
			t.Fatalf("the address of chunk %d: %s", index, data)
		}
		return address.URL, address.MD5
	}
	// send is a request with headers of its own. It carries a login and a cookie, which the storage must not
	// get to see: it would take the login for a signature and refuse the request.
	patient := &http.Client{Timeout: time.Minute} // the first chunk after a restart of the storage waits for it
	send := func(method, path string, header map[string]string, body []byte) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, apiBase+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+login.Token)
		req.Header.Set("Cookie", "gostream_refresh=not-for-the-storage")
		for key, value := range header {
			req.Header.Set(key, value)
		}
		resp, err := patient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, strings.SplitN(path, "?", 2)[0], err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, data
	}
	putChunk := func(id string, index int, data []byte) {
		t.Helper()
		address, digest := chunkAddress(id, index, sum(data))
		if resp, body := send("PUT", address, map[string]string{"Content-MD5": digest}, data); resp.StatusCode != 200 {
			t.Fatalf("chunk %d: the storage answered %d %s", index, resp.StatusCode, body)
		}
	}
	lastChunk := bytes.Repeat([]byte("c"), 2<<20)
	putChunk(unfinished.SessionID, 2, lastChunk)
	putChunk(unfinished.SessionID, 2, lastChunk) // sending it again changes nothing
	address, digest := chunkAddress(unfinished.SessionID, 1, sum(bytes.Repeat([]byte("b"), 5<<20)))
	damaged := bytes.Repeat([]byte("b"), 5<<20)
	damaged[100] = 'x'
	object, signature, _ := strings.Cut(address, "?")
	otherObject := "/gostream-media/videos/" + second.SessionID + ".mp4"
	for _, refused := range []struct {
		what, method, path string
		header             map[string]string
		body               []byte
		want               int
	}{
		{"a byte changed on the way", "PUT", address, map[string]string{"Content-MD5": digest}, damaged, 400},
		{"a chunk of another length", "PUT", address, map[string]string{"Content-MD5": digest}, damaged[1:], 403},
		{"without the MD5 that was signed", "PUT", address, nil, damaged, 403},
		{"the address with another object's name", "PUT", otherObject + "?" + signature, map[string]string{"Content-MD5": digest}, damaged, 403},
		{"another part", "PUT", strings.Replace(address, "partNumber=2", "partNumber=3", 1), map[string]string{"Content-MD5": digest}, damaged, 403},
		// None of these reaches the storage: the gateway hands them to the API, which knows no such page.
		{"writing without a signature", "PUT", object, nil, damaged[:10], 404},
		{"deleting, with a signature", "DELETE", address, nil, nil, 404},
		{"posting, with a signature", "POST", address, nil, nil, 404},
		{"reading the bucket's own address", "GET", object, nil, nil, 404},
		{"listing the bucket", "GET", "/gostream-media/", nil, nil, 404},
		{"listing the uploads under way", "GET", "/gostream-media/?uploads=", nil, nil, 404},
		{"listing a directory", "GET", "/media/videos/", nil, nil, 404},
		{"leaving the directory", "GET", "/media/videos/..%2f..%2fgostream-media%2f", nil, nil, 404},
		{"a name that is not ours", "GET", "/media/videos/notes.txt", nil, nil, 404},
		{"overwriting a video", "PUT", upload.PlayURL, nil, damaged[:10], 404},
		{"deleting a video", "DELETE", upload.PlayURL, nil, nil, 404},
	} {
		if resp, body := send(refused.method, refused.path, refused.header, refused.body); resp.StatusCode != refused.want {
			t.Errorf("%s: %s answered %d, want %d: %.200s", refused.what, refused.method, resp.StatusCode, refused.want, body)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	// Watching: whole, in ranges, only the headers, and not again when the browser has it. What stands behind
	// the question mark means nothing here, although the storage would answer it.
	for _, read := range []struct {
		method, query string
		header        map[string]string
		want          int
		body          []byte
	}{
		{"GET", "", nil, 200, mp4},
		{"GET", "?acl", nil, 200, mp4},
		{"GET", "?uploads", nil, 200, mp4},
		{"GET", "", map[string]string{"Range": "bytes=4-7"}, 206, mp4[4:8]},
		{"HEAD", "", nil, 200, nil},
	} {
		resp, body := send(read.method, upload.PlayURL+read.query, read.header, nil)
		if resp.StatusCode != read.want || !bytes.Equal(body, read.body) || resp.Header.Get("Content-Type") != "video/mp4" ||
			resp.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
			t.Fatalf("%s %s %v: %d, %d bytes, %v", read.method, read.query, read.header, resp.StatusCode, len(body), resp.Header)
		}
		if again, _ := send("GET", upload.PlayURL, map[string]string{"If-None-Match": resp.Header.Get("ETag")}, nil); read.want == 200 && again.StatusCode != 304 {
			t.Fatalf("a video that has not changed: %d, want 304", again.StatusCode)
		}
	}
	if session := progress(unfinished.SessionID); !slices.Equal(session.Received, []int{2}) {
		t.Fatalf("only the good chunk counts, received %v", session.Received)
	}
	// Nothing of all this is on an instance's disk, so an instance can be replaced at any time.
	for _, instance := range []string{"1", "2"} {
		if files := run(true, "exec", "-T", "--index", instance, "api", "find", "/app/uploads", "-type", "f"); files != "" {
			t.Fatalf("instance %s wrote files: %s", instance, files)
		}
	}
	request(apiBase, "DELETE", "/uploads/sessions/"+second.SessionID, fanLogin.Token, nil, "", 404, false)
	request(apiBase, "DELETE", "/uploads/sessions/"+second.SessionID, login.Token, nil, "", 204, false)
	request(apiBase, "GET", "/uploads/sessions/"+second.SessionID, login.Token, nil, "", 404, false)
	startUpload("compose-4.mp4", 12<<20, 201)
	t.Log("chunks went through the gateway into the storage; damaged, foreign and unsigned ones were refused; cancelling freed a slot")

	// While the worker is stopped, a new comment waits in the outbox.
	run(true, "stop", "--timeout", "8", "worker")
	if run(false, "inspect", "--format", "{{.State.ExitCode}}", workerID) != "0" {
		t.Fatal("the worker must exit cleanly on SIGTERM")
	}
	jsonRequest(apiBase, "POST", fmt.Sprintf("/videos/%d/comments", published.ID), fanLogin.Token, map[string]string{"content": "compose comment"}, 201, false)
	if pendingEvents() != "1" || notified("comment.created") != "0" {
		t.Fatal("while the worker is stopped the comment event must wait in the outbox")
	}

	apiIDs := strings.Fields(run(true, "ps", "-q", "api"))
	stopping := time.Now()
	run(true, "stop", "--timeout", "15", "api")
	if exits := run(false, append([]string{"inspect", "--format", "{{.State.ExitCode}}"}, apiIDs...)...); exits != "0\n0" {
		t.Fatalf("both API instances must exit cleanly on SIGTERM, got %q", exits)
	}
	// Before they close their port they wait 3 seconds, for the gateway to notice that they are stopping.
	if took := time.Since(stopping); took < 3*time.Second {
		t.Fatalf("the API stopped after %v, before the gateway could notice", took)
	}
	volumesBefore := strings.Fields(run(false, "volume", "ls", "--filter", selector, "--format", "{{.Name}}"))
	if len(volumesBefore) != 5 {
		t.Fatalf("expected five project-owned named volumes, got %v", volumesBefore)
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
	apiBase, mqBase = endpoint("gateway", "8080"), endpoint("rabbitmq", "15672")
	for _, id := range strings.Fields(run(true, "ps", "-q", "api")) {
		if slices.Contains(apiIDs, id) {
			t.Fatal("persistence test must recreate the API containers")
		}
	}
	request(apiBase, "GET", "/me", login.Token, nil, "", 200, false)
	request(apiBase, "GET", fmt.Sprintf("/videos/%d", published.ID), "", nil, "", 200, false)
	// An unfinished chunked upload outlives the containers: its session is in Redis and its chunks in the
	// storage, so it can go on where it stopped.
	if session := progress(unfinished.SessionID); !slices.Equal(session.Received, []int{2}) {
		t.Fatalf("after recreation the stored chunk must still count, received %v", session.Received)
	}
	waited := time.Now()
	putChunk(unfinished.SessionID, 0, bytes.Repeat([]byte("a"), 5<<20))
	t.Logf("the first chunk after the restart took %v", time.Since(waited).Round(100*time.Millisecond))
	if session := progress(unfinished.SessionID); !slices.Equal(session.Received, []int{0, 2}) {
		t.Fatalf("the upload must go on after recreation, received %v", session.Received)
	}
	request(apiBase, "DELETE", "/uploads/sessions/"+unfinished.SessionID, login.Token, nil, "", 204, false)
	// A whole chunked upload: the storage puts the chunks together, the video is served and published like a
	// plain upload, and its slot in Redis is free. Something that is no video is refused and leaves nothing.
	whole := make([]byte, 5<<20+1000)
	for i := range whole {
		whole[i] = byte(i % 251)
	}
	copy(whole, mp4)
	merging := startUpload("compose-merge.mp4", len(whole), 201)
	putChunk(merging.SessionID, 0, whole[:5<<20])
	request(apiBase, "POST", "/uploads/sessions/"+merging.SessionID+"/complete", login.Token, nil, "", 409, false)
	putChunk(merging.SessionID, 1, whole[5<<20:])
	var merged struct {
		SavedName string `json:"saved_name"`
		PlayURL   string `json:"play_url"`
	}
	if err := json.Unmarshal(request(apiBase, "POST", "/uploads/sessions/"+merging.SessionID+"/complete", login.Token, nil, "", 200, false), &merged); err != nil || merged.SavedName != merging.SessionID+".mp4" {
		t.Fatal("Compose merging a chunked upload failed")
	}
	if !bytes.Equal(request(apiBase, "GET", merged.PlayURL, "", nil, "", 200, false), whole) {
		t.Fatal("the merged video must be served as it was uploaded")
	}
	if redis("HGET gostream:upload:v1:session:"+merging.SessionID+" state") != "completed" || redis(fmt.Sprintf("ZSCORE gostream:upload:v1:user:%d:sessions %s", author.ID, merging.SessionID)) != "" {
		t.Fatal("the merged upload must be completed in Redis and give up its slot")
	}
	jsonRequest(apiBase, "POST", "/videos", login.Token, map[string]string{"title": "Compose chunked upload", "play_url": merged.PlayURL, "cover_url": "/cover.svg"}, 201, false)
	text := startUpload("compose-text.mp4", 1000, 201)
	putChunk(text.SessionID, 0, bytes.Repeat([]byte("just text "), 100))
	request(apiBase, "POST", "/uploads/sessions/"+text.SessionID+"/complete", login.Token, nil, "", 415, false)
	request(apiBase, "GET", "/uploads/sessions/"+text.SessionID, login.Token, nil, "", 404, false)
	request(apiBase, "GET", "/media/videos/"+text.SessionID+".mp4", "", nil, "", 404, false)
	if mysqlValue("SELECT COUNT(*) FROM uploads WHERE saved_name = '"+text.SessionID+".mp4'") != "0" {
		t.Fatal("a file that is no video must not be recorded")
	}
	t.Log("a chunked upload put together by the storage, served and published; a text file refused and gone")
	// The cleanup command runs in an API container with the API's configuration. A video that was uploaded and
	// never published goes, from MySQL and from the storage; uploads that are under way stay.
	forgotten := startUpload("compose-forgotten.mp4", len(whole), 201)
	putChunk(forgotten.SessionID, 0, whole[:5<<20])
	putChunk(forgotten.SessionID, 1, whole[5<<20:])
	request(apiBase, "POST", "/uploads/sessions/"+forgotten.SessionID+"/complete", login.Token, nil, "", 200, false)
	putChunk(third.SessionID, 2, lastChunk)
	mysqlValue("UPDATE uploads SET created_at = NOW() - INTERVAL 2 DAY WHERE saved_name = '" + forgotten.SessionID + ".mp4'")
	inAPI := func(command string, args ...string) string {
		t.Helper()
		return run(true, append([]string{"exec", "-T", "--index", "1", "api", command}, args...)...)
	}
	if preview := inAPI("/app/gostream-cleanup-uploads"); !strings.Contains(preview, "预览模式") || !strings.Contains(preview, "过期上传候选：1 条") || !strings.Contains(preview, "残留分片上传（对象存储）（10 分钟内有改动的不算）：0 个") {
		t.Fatalf("the cleanup preview:\n%s", preview)
	}
	request(apiBase, "GET", "/media/videos/"+forgotten.SessionID+".mp4", "", nil, "", 200, false)
	if executed := inAPI("/app/gostream-cleanup-uploads", "--execute"); !strings.Contains(executed, "成功=1 跳过=0 失败=0") {
		t.Fatalf("the cleanup must remove the video that nobody published:\n%s", executed)
	}
	request(apiBase, "GET", "/media/videos/"+forgotten.SessionID+".mp4", "", nil, "", 404, false)
	if session := progress(third.SessionID); !slices.Equal(session.Received, []int{2}) {
		t.Fatalf("the live upload must go on where it stopped after the cleanup, received %v", session.Received)
	}
	t.Log("the cleanup command removed a video that was never published from the storage and kept an upload under way")
	// Files from before the storage are in the uploads volume. gostream-copy-media copies them, once.
	old := randomHex()[:32] + ".mp4"
	inAPI("sh", "-c", "mkdir -p /app/uploads/videos && printf 'an old video' > /app/uploads/videos/"+old)
	request(apiBase, "GET", "/media/videos/"+old, "", nil, "", 404, false)
	for _, step := range []struct {
		args []string
		want string
	}{{nil, "视频：要复制 1 个"}, {[]string{"--execute"}, "视频：复制了 1 个"}, {[]string{"--execute"}, "视频：复制了 0 个，已经有 1 个"}} {
		if output := inAPI("/app/gostream-copy-media", step.args...); !strings.Contains(output, step.want) {
			t.Fatalf("gostream-copy-media %v must say %q:\n%s", step.args, step.want, output)
		}
	}
	if string(request(apiBase, "GET", "/media/videos/"+old, "", nil, "", 200, false)) != "an old video" {
		t.Fatal("the old video must be readable from the storage")
	}
	t.Log("gostream-copy-media copied a file from the uploads volume into the storage")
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

// reopenStream opens a notification stream, waits for its first line and closes it again.
func reopenStream(ctx context.Context, t *testing.T, base, token string) (status int, firstLine time.Duration) {
	t.Helper()
	ctx, leave := context.WithCancel(ctx)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/notifications/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	began := time.Now()
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		leave()
		t.Fatalf("open a notification stream: %v", err)
	}
	defer func() {
		// In this order the connection closes at once, as a browser's does. Closing the body first makes Go's client
		// read on for 50 ms, in the hope that the response ends and the connection can be used again.
		leave()
		response.Body.Close()
	}()
	if response.StatusCode == http.StatusOK {
		if line, err := bufio.NewReader(response.Body).ReadString('\n'); err != nil || line != ": connected\n" {
			t.Fatalf("a notification stream begins with %q, %v", line, err)
		}
	}
	return response.StatusCode, time.Since(began)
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
