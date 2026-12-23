package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gostream/internal/gateway"
)

const tag, previous, running = "gostream-api:dev", "gostream-api:previous", "gostream-api:running"

// How long things take in the fake cluster.
const (
	startTime   = 2 * time.Second // from "up" until the instance is healthy
	gatewayTime = 3 * time.Second // and from then until the gateway sends it requests
	perSecond   = 50              // requests a second to every instance that takes them
)

// fakeCluster is Docker, Compose and the gateway as far as a release can see them. It runs in a synctest
// bubble, so time passes only while the release waits.
//
// An image exists only as long as a tag points to it, as in Docker with the containerd image store: a build that
// takes over the last tag deletes the image that had it, and the containers that run on it do not prevent that.
type fakeCluster struct {
	t          *testing.T
	tags       map[string]string // tag → image ID
	hashes     map[string]string // service → digest of its settings in compose.yaml
	replicas   int
	containers map[string][]*fakeContainer
	number     int
	broken     map[string]string // image ID or digest → what is wrong with it
	commands   []string          // what the release changed, in order
	said       []string
	leastReady int // the smallest number of instances that took requests at any time
	onCommand  func(command string)
}

type fakeContainer struct {
	container
	service string
	fault   string
	ready   time.Time // when it takes requests; zero: never
}

func newFakeCluster(t *testing.T, replicas int) *fakeCluster {
	f := &fakeCluster{t: t, replicas: replicas, tags: map[string]string{tag: "sha256:old"}, hashes: map[string]string{"api": "h1", "worker": "w1"},
		containers: map[string][]*fakeContainer{}, broken: map[string]string{}}
	f.start("worker")
	for range replicas {
		f.start("api")
	}
	for _, c := range f.containers["api"] {
		c.health, c.ready = "healthy", time.Now().Add(-time.Hour)
	}
	f.leastReady = replicas
	f.commands = nil
	return f
}

func (f *fakeCluster) start(service string) *fakeContainer {
	f.number++
	c := &fakeContainer{service: service, container: container{version: version{image: f.tags[tag], hash: f.hashes[service]}, id: fmt.Sprintf("id%d", f.number),
		name: fmt.Sprintf("test-%s-%d", service, f.number), number: f.number, status: "running", address: fmt.Sprintf("172.20.0.%d", f.number)}}
	if service == "api" {
		c.health = "starting"
	}
	c.fault = f.broken[c.image]
	if fault, ok := f.broken[c.hash]; ok {
		c.fault = fault
	}
	if service == "api" && c.fault != "crash" && c.fault != "never_ready" {
		c.ready = time.Now().Add(startTime + gatewayTime)
	}
	f.containers[service] = append(f.containers[service], c)
	return c
}

// refresh brings the containers up to the present moment and notes how many take requests.
func (f *fakeCluster) refresh() {
	taking := 0
	for _, c := range f.containers["api"] {
		since := time.Since(c.ready)
		if c.status == "running" && !c.ready.IsZero() && since >= -gatewayTime {
			c.health = "healthy"
		}
		if c.fault == "crash" {
			c.status, c.restarts = "restarting", 1
		}
		if c.fault == "dies_later" && !c.ready.IsZero() && since > 2*time.Second {
			c.status, c.exitCode = "exited", 2
		}
		if f.takes(c) {
			taking++
		}
	}
	f.leastReady = min(f.leastReady, taking)
}

func (f *fakeCluster) takes(c *fakeContainer) bool {
	return c.status == "running" && !c.ready.IsZero() && time.Since(c.ready) >= 0
}

func (f *fakeCluster) find(id string) *fakeContainer {
	for _, containers := range f.containers {
		for _, c := range containers {
			if c.id == id {
				return c
			}
		}
	}
	f.t.Fatalf("no container %s", id)
	return nil
}

func (f *fakeCluster) docker(ctx context.Context, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f.refresh()
	defer f.refresh()
	if len(args) > 3 && args[0] == "compose" {
		if args[1] != "--env-file" || args[2] != "test.env" {
			f.t.Fatalf("every compose command needs the env file: %v", args)
		}
		args = append([]string{"compose"}, args[3:]...)
	}
	command := strings.Join(args, " ")
	if len(f.commands) > 100 {
		f.t.Fatal("the release does not come to an end")
	}
	if f.onCommand != nil {
		f.onCommand(command)
	}
	switch {
	case command == "compose config --format json":
		return fmt.Sprintf(`{"services":{"api":{"image":%q,"deploy":{"replicas":%d},"environment":{"JWT_SECRET":"private-marker"}},"mysql":{"image":"mysql"}}}`, tag, f.replicas), nil
	case strings.HasPrefix(command, "compose config --hash "):
		return args[3] + " " + f.hashes[args[3]], nil
	case strings.HasPrefix(command, "compose ps --all --quiet "):
		var ids []string
		for _, c := range slices.Backward(f.containers[args[4]]) { // Compose promises no order
			ids = append(ids, c.id)
		}
		return strings.Join(ids, "\n"), nil
	case strings.HasPrefix(command, "compose up --detach --no-deps --no-build "):
		f.commands = append(f.commands, "up "+strings.Join(args[5:], " "))
		if args[5] == "worker" {
			f.containers["worker"] = nil
			switch c := f.start("worker"); c.fault {
			case "worker_crash":
				c.status, c.restarts = "restarting", 1
			case "worker_flaps": // Docker has started it again already
				c.restarts = 1
			}
			return "", nil
		}
		if args[5] != "--no-recreate" || args[6] != "--scale" {
			f.t.Fatalf("this recreates every instance at once: %s", command)
		}
		scale, err := strconv.Atoi(strings.TrimPrefix(args[7], "api="))
		if err != nil || scale < len(f.containers["api"]) {
			f.t.Fatalf("Compose would remove instances by itself: %s", command)
		}
		for len(f.containers["api"]) < scale {
			f.start("api")
		}
		return "", nil
	case strings.HasPrefix(command, "inspect --format "):
		if args[2] != inspectFormat {
			f.t.Fatal("inspect must ask for the needed fields only: the rest holds passwords")
		}
		var lines []string
		for _, id := range args[3:] {
			c := f.find(id)
			lines = append(lines, fmt.Sprintf("%s|/%s|%s|%s|%d|%s|%s|%d|%d|%s", c.id, c.name, c.image, c.hash, c.number, c.status, c.health, c.restarts, c.exitCode, c.address))
		}
		return strings.Join(lines, "\n"), nil
	case strings.HasPrefix(command, "image inspect --format {{.Id}} "):
		if id, ok := f.tags[args[4]]; ok {
			return id, nil
		}
		return "", errors.New("no such image")
	case args[0] == "tag":
		if !slices.Contains(slices.Collect(maps.Values(f.tags)), args[1]) {
			return "", errors.New("no such image")
		}
		if args[2] != running { // which changes nothing that runs, and is always moved first
			f.commands = append(f.commands, "tag "+strings.TrimPrefix(args[1], "sha256:")+" "+strings.TrimPrefix(args[2], "gostream-api:"))
		}
		f.tags[args[2]] = args[1]
		return "", nil
	case args[0] == "exec":
		c, path := f.find(args[1]), strings.TrimPrefix(args[len(args)-1], "http://127.0.0.1:8080")
		if c.health != "healthy" {
			f.t.Fatal("the smoke test must wait until the instance is ready")
		}
		if c.fault == "smoke" && path == "/feed?limit=1" {
			return "500", nil
		}
		return "200", nil
	case args[0] == "stop":
		c := f.find(args[1])
		f.commands = append(f.commands, "stop "+c.name)
		time.Sleep(3 * time.Second) // the drain
		c.status = "exited"
		if c.fault == "stuck" {
			c.exitCode = 137
		}
		return "", nil
	case args[0] == "rm":
		c := f.find(args[1])
		if c.status == "running" {
			f.t.Fatal("a running instance must be stopped first")
		}
		f.containers[c.service] = slices.DeleteFunc(f.containers[c.service], func(other *fakeContainer) bool { return other == c })
		return "", nil
	case args[0] == "logs":
		return "the last lines of " + f.find(args[len(args)-1]).name, nil
	}
	f.t.Fatalf("unexpected command: docker %s", command)
	return "", nil
}

func (f *fakeCluster) servers(ctx context.Context) ([]gateway.Server, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.refresh()
	servers := []gateway.Server{{Status: "MAINT"}} // a slot nobody uses
	for _, c := range f.containers["api"] {
		s := gateway.Server{Address: c.address + ":8080", Status: "DOWN"}
		if f.takes(c) {
			s.Status = "UP"
			s.Total = 1000 + int(time.Since(c.ready).Seconds()*perSecond)
			s.Bad = 7 // from before, on this slot
			switch c.fault {
			case "errors":
				s.Bad += (s.Total - 1000) / 10
			case "one_error":
				s.Bad += min(1, (s.Total-1000)/10)
			}
		}
		servers = append(servers, s)
	}
	return servers, nil
}

func (f *fakeCluster) release() *rollout {
	return &rollout{
		docker:  f.docker,
		servers: f.servers,
		say: func(format string, args ...any) {
			f.said = append(f.said, fmt.Sprintf(format, args...))
		},
		build:   func(context.Context) error { f.tags[tag] = "sha256:new"; return nil },
		compose: []string{"compose", "--env-file", "test.env"},
		ready:   time.Minute, observe: 10 * time.Second, maxBad: 0.01,
	}
}

// expect checks what is running after a release and what the tags point to.
func (f *fakeCluster) expect(image string, tags map[string]string) {
	f.t.Helper()
	if len(f.containers["api"]) != f.replicas || len(f.containers["worker"]) != 1 {
		f.t.Fatalf("%d instances and %d workers are running", len(f.containers["api"]), len(f.containers["worker"]))
	}
	for service, containers := range f.containers {
		for _, c := range containers {
			if c.image != "sha256:"+image || c.hash != f.hashes[service] || c.status != "running" {
				f.t.Fatalf("%s is %+v, want the image %s", c.name, c.container, image)
			}
		}
	}
	for name, want := range tags {
		if got := strings.TrimPrefix(f.tags[name], "sha256:"); got != want {
			f.t.Fatalf("%s points to %q, want %q", name, got, want)
		}
	}
	if f.leastReady < f.replicas {
		f.t.Fatalf("at some moment only %d of %d instances took requests:\n%s", f.leastReady, f.replicas, strings.Join(f.commands, "\n"))
	}
	if text := strings.Join(f.said, "\n"); strings.Contains(text, "private-marker") {
		f.t.Fatalf("a secret of the configuration was printed: %s", text)
	}
}

func TestReleaseReplacesOneInstanceAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCluster(t, 2)
		if err := f.release().run(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		f.expect("new", map[string]string{tag: "new", previous: "old", running: "new"})
		want := []string{"up worker", "up --no-recreate --scale api=3 api", "stop test-api-2", "up --no-recreate --scale api=3 api", "stop test-api-3", "tag old previous"}
		if !slices.Equal(f.commands, want) {
			t.Fatalf("the steps, in order:\n%s\nwant:\n%s", strings.Join(f.commands, "\n"), strings.Join(want, "\n"))
		}
		// Doing it again changes nothing, and the version to go back to stays the one before.
		f.commands = nil
		if err := f.release().run(t.Context(), false); err != nil || len(f.commands) != 0 {
			t.Fatalf("there is nothing to replace: %v, %v", err, f.commands)
		}
		f.expect("new", map[string]string{tag: "new", previous: "old"})
	})
}

// A new version can be bad in many ways. In every one of them the old instances are never touched, the tag
// goes back (or the next "docker compose up" would bring the bad version), and the error says why.
func TestABadVersionIsTakenBack(t *testing.T) {
	for _, tc := range []struct{ fault, why string }{
		{"crash", "启动失败"},
		{"never_ready", "还没准备好"},
		{"smoke", "/feed?limit=1 应该是 200"},
		{"errors", "个出错"},
		{"dies_later", "又不行了"},
		{"worker_crash", "worker 启动以后退出了"},
		{"worker_flaps", "worker 启动以后退出了"},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeCluster(t, 2)
				f.tags[previous] = "sha256:older"
				f.broken["sha256:new"] = tc.fault
				old := slices.Clone(f.containers["api"])
				err := f.release().run(t.Context(), false)
				if err == nil || !strings.Contains(err.Error(), tc.why) || !strings.Contains(err.Error(), "已经退回") {
					t.Fatalf("the error must say what was wrong and that it was undone: %v", err)
				}
				f.expect("old", map[string]string{tag: "old", previous: "older", running: "old"})
				for i, c := range f.containers["api"] {
					if c != old[i] {
						t.Fatalf("the old instances must not be touched, now %s:\n%s", c.name, strings.Join(f.commands, "\n"))
					}
				}
			})
		})
	}
}

// The first new instance was fine and an old one is gone already when the second one fails: the new one
// has to be replaced too, again without a moment with fewer instances.
func TestFailingHalfwayGoesAllTheWayBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCluster(t, 3)
		stops := 0
		f.onCommand = func(command string) {
			if strings.HasPrefix(command, "stop ") {
				if stops++; stops == 1 {
					f.broken["sha256:new"] = "crash" // from now on
				}
			}
		}
		err := f.release().run(t.Context(), false)
		if err == nil || !strings.Contains(err.Error(), "启动失败") || !strings.Contains(err.Error(), "已经退回") {
			t.Fatalf("got %v", err)
		}
		f.expect("old", map[string]string{tag: "old"})
	})
}

func TestRollbackAndBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCluster(t, 2)
		if err := f.release().run(t.Context(), true); err == nil || len(f.commands) != 0 {
			t.Fatalf("there is no version to go back to: %v, %v", err, f.commands)
		}
		if err := f.release().run(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		f.commands = nil
		if err := f.release().run(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		f.expect("old", map[string]string{tag: "old", previous: "new", running: "old"})
		// The old worker may not understand what the new API writes, so it comes last.
		if f.commands[0] != "tag old dev" || f.commands[len(f.commands)-2] != "up worker" {
			t.Fatalf("going back, the worker is replaced last:\n%s", strings.Join(f.commands, "\n"))
		}
		if err := f.release().run(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		f.expect("new", map[string]string{tag: "new", previous: "old", running: "new"})
	})
}

// Every version is built under the same tag, by the release itself or before it, and so takes the tag away from the
// one that runs. Whichever it is, the last version must still be there to go back to.
func TestReleasesOneAfterTheOther(t *testing.T) {
	for _, builtBefore := range []bool{false, true} {
		t.Run(fmt.Sprintf("built_before_%v", builtBefore), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeCluster(t, 2)
				release := func(version string, rollback bool) error {
					r := f.release()
					build := func(context.Context) error { f.tags[tag] = "sha256:" + version; return nil }
					if r.build = build; builtBefore && !rollback {
						r.build = nil
						_ = build(t.Context())
					}
					return r.run(t.Context(), rollback)
				}
				if err := release("old", false); err != nil { // nothing to replace, but from now on it has a tag of its own
					t.Fatal(err)
				}
				before := "old"
				for _, version := range []string{"v1", "v2", "v3"} {
					if err := release(version, false); err != nil {
						t.Fatal(err)
					}
					f.expect(version, map[string]string{tag: version, previous: before, running: version})
					before = version
				}
				f.broken["sha256:v4"] = "crash"
				if err := release("v4", false); err == nil || !strings.Contains(err.Error(), "已经退回") {
					t.Fatalf("got %v", err)
				}
				f.expect("v3", map[string]string{tag: "v3", previous: "v2", running: "v3"})
				if err := release("", true); err != nil {
					t.Fatal(err)
				}
				f.expect("v2", map[string]string{tag: "v2", previous: "v3", running: "v2"})
			})
		})
	}
}

// The first release after "docker compose build" by hand: the running version's image is gone already. The release
// says that there is no way back and works; a bad version leaves the old instances alone.
func TestTheRunningImageIsGone(t *testing.T) {
	for _, fault := range []string{"", "crash"} {
		t.Run("new_version_"+fault, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeCluster(t, 2)
				f.tags[tag] = "sha256:new"
				f.broken["sha256:new"] = fault
				old := slices.Clone(f.containers["api"])
				r := f.release()
				r.build = nil
				err := r.run(t.Context(), false)
				if text := strings.Join(f.said, "\n"); !strings.Contains(text, "没有退路") {
					t.Fatalf("the warning is missing:\n%s", text)
				}
				if fault == "" {
					if err != nil {
						t.Fatal(err)
					}
					f.expect("new", map[string]string{tag: "new", previous: "", running: "new"})
					return
				}
				if err == nil || !strings.Contains(err.Error(), "退不回去") || strings.Contains(err.Error(), "已经退回") {
					t.Fatalf("got %v", err)
				}
				if !slices.Equal(f.containers["api"], old) || f.leastReady < 2 {
					t.Fatalf("the old instances must stay: %v", f.commands)
				}
			})
		})
	}
}

// Everything is replaced and works; only the tags could not be moved. That is no reason to take it all back.
func TestTagsThatCannotBeMovedAreOnlyReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCluster(t, 2)
		r := f.release()
		docker := r.docker
		r.docker = func(ctx context.Context, args ...string) (string, error) {
			if args[0] == "tag" && args[2] == previous {
				return "", errors.New("the daemon is busy")
			}
			return docker(ctx, args...)
		}
		if err := r.run(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		f.expect("new", map[string]string{tag: "new"})
		if text := strings.Join(f.said, "\n"); !strings.Contains(text, "the daemon is busy") || !strings.Contains(text, "完成") {
			t.Fatalf("both must be said:\n%s", text)
		}
	})
}

// Ctrl+C in the middle leaves two versions running. The same command finishes the job, also a rollback.
func TestInterruptedReleaseIsContinued(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback_%v", rollback), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeCluster(t, 3)
				want := map[string]string{tag: "new", previous: "old"}
				image := "new"
				if rollback {
					f.tags[previous], image = "sha256:older", "older"
					want = map[string]string{tag: "older", previous: "old"}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ups := 0
				f.onCommand = func(command string) {
					if strings.Contains(command, "--scale") {
						if ups++; ups == 2 {
							time.AfterFunc(5*time.Second, cancel) // while the second new instance is being watched
						}
					}
				}
				err := f.release().run(ctx, rollback)
				if err == nil || !strings.Contains(err.Error(), "接着做") {
					t.Fatalf("got %v", err)
				}
				if len(f.containers["api"]) != 4 {
					t.Fatalf("an interruption leaves what is there: %d instances", len(f.containers["api"]))
				}
				f.onCommand = nil
				if err := f.release().run(t.Context(), rollback); err != nil {
					t.Fatal(err)
				}
				f.expect(image, want)
			})
		})
	}
}

// compose.yaml changed but not the image: the instances are replaced all the same. If the new settings are
// bad there is no image to go back to, so the rest stays as it is.
func TestChangedSettings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCluster(t, 2)
		release := func() error {
			r := f.release()
			r.build = nil
			return r.run(t.Context(), false)
		}
		f.hashes["api"] = "h2"
		if err := release(); err != nil {
			t.Fatal(err)
		}
		f.expect("old", map[string]string{tag: "old", previous: ""})
		f.hashes["api"], f.broken["h3"] = "h3", "crash"
		old := slices.Clone(f.containers["api"])
		if err := release(); err == nil || !strings.Contains(err.Error(), "compose.yaml") {
			t.Fatalf("got %v", err)
		}
		if !slices.Equal(f.containers["api"], old) || f.leastReady < 2 {
			t.Fatalf("the instances with the old settings must stay: %v", f.commands)
		}
	})
}

// The number of instances in compose.yaml is what counts, also when only that has changed.
func TestChangedNumberOfInstances(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCluster(t, 2)
		for _, replicas := range []int{4, 1} {
			f.replicas = replicas
			f.leastReady = min(2, replicas)
			r := f.release()
			r.build = nil
			if err := r.run(t.Context(), false); err != nil {
				t.Fatal(err)
			}
			if len(f.containers["api"]) != replicas {
				t.Fatalf("%d instances, want %d", len(f.containers["api"]), replicas)
			}
		}
	})
}

// One failed request can be chance and must not stop a release.
func TestOneErrorIsNotEnough(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCluster(t, 2)
		f.broken["sha256:new"] = "one_error"
		if err := f.release().run(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		f.expect("new", nil)
	})
}

// When everything fails, the numbers of the old instances show that the new version is not the reason.
func TestTheOldInstancesErrorsAreShownToo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCluster(t, 2)
		f.broken["sha256:new"] = "errors"
		for _, c := range f.containers["api"] {
			c.fault = "errors"
		}
		err := f.release().run(t.Context(), false)
		if err == nil || !strings.Contains(err.Error(), "旧实例") || strings.Contains(err.Error(), "旧实例 0 个里 0 个") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestAnInstanceThatHadToBeKilledIsReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCluster(t, 1)
		f.containers["api"][0].fault = "stuck"
		if err := f.release().run(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		if text := strings.Join(f.said, "\n"); !strings.Contains(text, "退出码 137") {
			t.Fatalf("requests may have been cut off, and the release must say so:\n%s", text)
		}
	})
}

// Someone builds yet another version while the release is under way. Its instances would never be what the release
// waits for, and it would go on replacing them for ever.
func TestAnotherBuildDuringTheRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCluster(t, 2)
		f.onCommand = func(command string) {
			if strings.HasPrefix(command, "stop ") {
				f.onCommand = nil
				f.tags[tag] = "sha256:yet-another"
			}
		}
		err := f.release().run(t.Context(), false)
		if err == nil || !strings.Contains(err.Error(), "不是这次要发布的版本") || !strings.Contains(err.Error(), "已经退回") {
			t.Fatalf("got %v", err)
		}
		f.expect("old", map[string]string{tag: "old", running: "old"})
	})
}

// Nothing may be changed when the release cannot work at all.
func TestReleaseRefusesToStart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fakeCluster, *rollout)
		why    string
	}{
		{"no_gateway", func(_ *fakeCluster, r *rollout) {
			r.servers = func(context.Context) ([]gateway.Server, error) { return nil, errors.New("网关没有在运行") }
		}, "网关没有在运行"},
		{"no_instances", func(f *fakeCluster, _ *rollout) { f.containers["api"] = nil }, "API 没有在运行"},
		{"build_fails", func(_ *fakeCluster, r *rollout) {
			r.build = func(context.Context) error { return errors.New("构建镜像失败") }
		}, "构建镜像失败"},
		{"strange_configuration", func(f *fakeCluster, r *rollout) {
			r.docker = func(context.Context, ...string) (string, error) { return `JWT_SECRET: private-marker`, nil }
		}, "看不懂 docker compose config"},
		{"no_replicas", func(f *fakeCluster, _ *rollout) { f.replicas = 0 }, "实例数"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeCluster(t, 2)
				r := f.release()
				tc.change(f, r)
				err := r.run(t.Context(), false)
				if err == nil || !strings.Contains(err.Error(), tc.why) || strings.Contains(err.Error(), "private-marker") {
					t.Fatalf("got %v", err)
				}
				if len(f.commands) != 0 {
					t.Fatalf("something was changed: %v", f.commands)
				}
			})
		})
	}
}

func TestSiblingTag(t *testing.T) {
	for image, want := range map[string]string{
		"gostream-api:dev":              "gostream-api:previous",
		"gostream-api":                  "gostream-api:previous",
		"localhost:5000/gostream-api":   "localhost:5000/gostream-api:previous",
		"localhost:5000/gostream-api:1": "localhost:5000/gostream-api:previous",
	} {
		if got := siblingTag(image, "previous"); got != want {
			t.Errorf("%s: %s, want %s", image, got, want)
		}
	}
}

func TestCommandNamesNoArguments(t *testing.T) {
	if got := command([]string{"compose", "--env-file", "private-marker", "config", "--format", "json"}); got != "config" {
		t.Fatalf("got %q", got)
	}
}
