package main

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
)

// TestDeploymentNumbersFitTogether compares numbers of compose.yaml, gateway/haproxy.cfg and this program that only
// work together. Whoever changes one of them alone sees nothing go wrong until MySQL is slow, an instance is
// replaced under load, or a release needs one instance more.
func TestDeploymentNumbersFitTogether(t *testing.T) {
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(data), "\r\n", "\n")
	}
	// Without a .env.compose the numbers after ":-" count.
	composeFile := regexp.MustCompile(`\$\{[A-Z_]+:-([^}]*)\}`).ReplaceAllString(read("../../compose.yaml"), "$1")
	var compose struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
			Deploy      struct {
				Replicas int `yaml:"replicas"`
			} `yaml:"deploy"`
			StopGracePeriod time.Duration `yaml:"stop_grace_period"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeFile), &compose); err != nil {
		t.Fatal(err)
	}
	api := compose.Services["api"]
	setting := func(name string) time.Duration {
		t.Helper()
		d, err := time.ParseDuration(api.Environment[name])
		if err != nil {
			t.Fatalf("%s in compose.yaml: %v", name, err)
		}
		return d
	}
	config := read("../../gateway/haproxy.cfg")
	defaults, _, _ := strings.Cut(config, "\nfrontend ")
	inGateway := func(pattern string) time.Duration {
		t.Helper()
		found := regexp.MustCompile(`(?m)^\s*` + pattern + `\s+(\d+(?:ms|s|m))\b`).FindStringSubmatch(defaults)
		if found == nil {
			t.Fatalf("gateway/haproxy.cfg has no %q among its defaults", pattern)
		}
		d, err := time.ParseDuration(found[1])
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	if wait := inGateway("timeout server"); wait <= requestTimeout {
		t.Errorf("the gateway waits %v for an answer and the API may take %v: when MySQL is slow, the gateway gives up first and has every request done once more", wait, requestTimeout)
	}
	drain, shutdown, asks := setting("GOSTREAM_DRAIN_DELAY"), setting("GOSTREAM_SHUTDOWN_TIMEOUT"), inGateway("default-server check inter")
	if drain < 2*asks {
		t.Errorf("an instance that stops closes its port after %v, but the gateway asks only every %v", drain, asks)
	}
	if api.StopGracePeriod <= drain+shutdown {
		t.Errorf("Docker kills an instance after %v, while it may take %v to finish its requests", api.StopGracePeriod, drain+shutdown)
	}
	if gateway := compose.Services["gateway"]; gateway.StopGracePeriod <= inGateway("hard-stop-after") {
		t.Errorf("Docker kills the gateway after %v, before it has let go of its last connections (%v)", gateway.StopGracePeriod, inGateway("hard-stop-after"))
	}
	// 151 is MySQL's default for max_connections. A release adds one instance; the worker has a pool of 10 (cmd/worker).
	pool, err := strconv.Atoi(api.Environment["GOSTREAM_DB_MAX_OPEN_CONNS"])
	if err != nil || api.Deploy.Replicas < 2 {
		t.Fatalf("pool %d (%v), %d instances", pool, err, api.Deploy.Replicas)
	}
	if most := (api.Deploy.Replicas+1)*pool + 10; most > 151 {
		t.Errorf("during a release up to %d connections to MySQL, which takes 151", most)
	}
	bucket := api.Environment["GOSTREAM_S3_BUCKET"]
	if bucket == "" || !strings.Contains(config, "acl part path_reg ^/"+bucket+"/videos/") || !strings.Contains(config, " /"+bucket+`/\1 if METH_GET media`) {
		t.Errorf("the gateway reads or writes another bucket than the API's %q", bucket)
	}
}
