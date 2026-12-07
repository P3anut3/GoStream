package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// composeCLI runs docker compose for the drill's project. It only stops, starts, pauses and kills
// services and reads their state and logs; it never runs "config", whose output would contain the
// passwords of the env file.
type composeCLI struct {
	project string
	envFile string
	files   []string
}

// args puts the project, the env file and the Compose files in front of a docker compose command.
func (c composeCLI) args(command ...string) []string {
	full := []string{"compose", "--project-name", c.project, "--env-file", c.envFile}
	for _, file := range c.files {
		full = append(full, "-f", file)
	}
	return append(full, command...)
}

// run runs one docker compose command and returns its standard output. An error carries the last
// line of standard error, which says what went wrong.
func (c composeCLI) run(ctx context.Context, command ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", c.args(command...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("docker compose %s: %w: %s", strings.Join(command, " "), err, lastLine(stderr.String()))
	}
	return stdout.String(), nil
}

// timed runs a docker compose command and says how long it took.
func (c composeCLI) timed(ctx context.Context, command ...string) (time.Duration, error) {
	start := time.Now()
	_, err := c.run(ctx, command...)
	return time.Since(start), err
}

// redisPing says whether Redis answers PING. The password comes from the container's environment and
// never passes through this program.
func (c composeCLI) redisPing(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := c.run(ctx, "exec", "-T", "redis", "sh", "-c", `REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli ping`)
	return err == nil && strings.TrimSpace(out) == "PONG"
}

// rabbitReady says whether RabbitMQ accepts connections on its listeners (AMQP among them).
func (c composeCLI) rabbitReady(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err := c.run(ctx, "exec", "-T", "rabbitmq", "rabbitmq-diagnostics", "-q", "check_port_connectivity")
	return err == nil
}

// queueDepth is how many messages of a queue wait for a consumer and how many a consumer holds without
// having acknowledged them yet.
type queueDepth struct {
	ready   int
	unacked int
}

// queues reads the depth of every queue with rabbitmqctl, inside the RabbitMQ container.
func (c composeCLI) queues(ctx context.Context) (map[string]queueDepth, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := c.run(ctx, "exec", "-T", "rabbitmq", "rabbitmqctl", "-q", "list_queues", "name", "messages_ready", "messages_unacknowledged")
	if err != nil {
		return nil, err
	}
	return parseQueues(out), nil
}

// parseQueues reads the lines "name ready unacked" of rabbitmqctl list_queues and skips the others,
// such as the header.
func parseQueues(out string) map[string]queueDepth {
	depths := make(map[string]queueDepth)
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		ready, err1 := strconv.Atoi(fields[1])
		unacked, err2 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil {
			continue
		}
		depths[fields[0]] = queueDepth{ready: ready, unacked: unacked}
	}
	return depths
}

// serviceState is a container of the project as docker compose ps describes it.
type serviceState struct {
	Service  string `json:"Service"`
	State    string `json:"State"`  // running, exited, paused…
	Health   string `json:"Health"` // healthy, unhealthy, starting, or empty without a health check
	ExitCode int    `json:"ExitCode"`
}

// state reads the state of service's container, also when it is not running.
func (c composeCLI) state(ctx context.Context, service string) (serviceState, error) {
	out, err := c.run(ctx, "ps", "--all", "--format", "json", service)
	if err != nil {
		return serviceState{}, err
	}
	states, err := parsePS(out)
	if err != nil {
		return serviceState{}, err
	}
	for _, s := range states {
		if s.Service == service {
			return s, nil
		}
	}
	return serviceState{}, fmt.Errorf("no container for %s", service)
}

// parsePS reads docker compose ps --format json: one object per line, or a single array from older
// versions of Compose.
func parsePS(out string) ([]serviceState, error) {
	out = strings.TrimSpace(out)
	if out == "" {
		return nil, nil
	}
	var states []serviceState
	if strings.HasPrefix(out, "[") {
		err := json.Unmarshal([]byte(out), &states)
		return states, err
	}
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var s serviceState
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			return nil, fmt.Errorf("docker compose ps: %w", err)
		}
		states = append(states, s)
	}
	return states, nil
}

// logs reads all of service's log, every line led by the time at which Docker received it.
func (c composeCLI) logs(ctx context.Context, service string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := c.run(ctx, "logs", "--no-log-prefix", "--timestamps", service)
	if err != nil {
		return nil, err
	}
	var lines []string
	for line := range strings.Lines(out) {
		if line = strings.TrimRight(line, "\r\n"); line != "" {
			lines = append(lines, line)
		}
	}
	return lines, nil
}

// lastLine returns the last line of text that is not blank.
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
