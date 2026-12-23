// Command faultdrill runs failure drills against a disposable Compose project of GoStream. While it
// keeps requests going, it stops, pauses or kills one service at a time with docker compose, locks
// tables, opens notification streams, and replaces the API's instances one by one, and it checks what the
// API and the worker do during each failure and after it. It prints a Markdown report and exits with status 1 when a check failed.
//
// scripts/fault-drill.sh starts the project, runs this program on the host and removes everything
// afterwards. The program refuses any project whose name does not start with gostream-drill-: it
// registers users, writes videos and likes, stops services and locks tables, which must never happen
// to the dev stack.
//
//	faultdrill -project gostream-drill-… -env-file FILE -api http://127.0.0.1:PORT -metrics http://127.0.0.1:PORT/metrics
//	           [-drills redis-stop,mysql-lock] [-quick]
//
// The MySQL root DSN comes from the environment (FAULTDRILL_MYSQL_DSN), never from a flag.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"time"
)

// drill is one failure drill: its name for -drills and the method that runs it.
type drill struct {
	name string
	run  func(*drillEnv, context.Context) drillResult
}

// drills are all drills, in the order they run.
var drills = []drill{
	{"redis-stop", (*drillEnv).redisStop},
	{"redis-pause", (*drillEnv).redisPause},
	{"rabbitmq-stop", (*drillEnv).rabbitStop},
	{"rabbitmq-pause", (*drillEnv).rabbitPause},
	{"worker-kill", (*drillEnv).workerKill},
	{"mysql-pause", (*drillEnv).mysqlPause},
	{"mysql-lock", (*drillEnv).mysqlLock},
	{"sse-cleanup", (*drillEnv).sseCleanup},
	{"storage-stop", (*drillEnv).storageStop},
	// From here on there are two instances.
	{"api-kill", (*drillEnv).apiKill},
	{"api-pause", (*drillEnv).apiPause},
	{"api-release", (*drillEnv).apiRelease},
	{"api-bad-release", (*drillEnv).apiBadRelease},
}

// projectPrefix is what the name of every project this program drills starts with.
const projectPrefix = "gostream-drill-"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	failed, err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "faultdrill:", err)
		os.Exit(2)
	}
	if failed {
		os.Exit(1)
	}
}

// options are the command line.
type options struct {
	compose composeCLI
	api     string
	metrics string
	rollout string
	drills  []drill
	d       durations
}

func parseOptions(args []string, stderr io.Writer) (options, error) {
	flags := flag.NewFlagSet("faultdrill", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var o options
	var files, only string
	var quick bool
	flags.StringVar(&o.compose.project, "project", "", "the Compose project to drill; its name must start with "+projectPrefix)
	flags.StringVar(&o.compose.envFile, "env-file", "", "the project's env file")
	flags.StringVar(&files, "compose-files", "compose.yaml", "the project's Compose files, comma-separated")
	flags.StringVar(&o.api, "api", "", "base URL of the gateway")
	flags.StringVar(&o.metrics, "metrics", "", "URL of the API's /metrics on its debug port")
	flags.StringVar(&o.rollout, "rollout", "", "the compiled cmd/rollout (default: go run ./cmd/rollout)")
	flags.StringVar(&only, "drills", "", "drills to run, comma-separated (default all): "+drillNames())
	flags.BoolVar(&quick, "quick", false, "shorter failures, to try the program")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if flags.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	if o.compose.project == "" || o.compose.envFile == "" || o.api == "" || o.metrics == "" {
		return o, errors.New("-project, -env-file, -api and -metrics are required")
	}
	if !strings.HasPrefix(o.compose.project, projectPrefix) {
		return o, fmt.Errorf("refusing to drill %q: only projects named %s… (scripts/fault-drill.sh makes them)", o.compose.project, projectPrefix)
	}
	for file := range strings.SplitSeq(files, ",") {
		if file = strings.TrimSpace(file); file != "" {
			o.compose.files = append(o.compose.files, file)
		}
	}
	o.d = normalDurations
	if quick {
		o.d = quickDurations
	}
	var err error
	o.drills, err = selectDrills(only)
	return o, err
}

func drillNames() string {
	names := make([]string, 0, len(drills))
	for _, d := range drills {
		names = append(names, d.name)
	}
	return strings.Join(names, ",")
}

// selectDrills picks the drills named in only, keeping their order; an empty list means all.
func selectDrills(only string) ([]drill, error) {
	if strings.TrimSpace(only) == "" {
		return drills, nil
	}
	var wanted []string
	for name := range strings.SplitSeq(only, ",") {
		name = strings.TrimSpace(name)
		if !slices.ContainsFunc(drills, func(d drill) bool { return d.name == name }) {
			return nil, fmt.Errorf("unknown drill %q; the drills are %s", name, drillNames())
		}
		wanted = append(wanted, name)
	}
	var selected []drill
	for _, d := range drills {
		if slices.Contains(wanted, d.name) {
			selected = append(selected, d)
		}
	}
	return selected, nil
}

// run prepares the project, runs the drills and writes the report. failed is true when a drill did
// not run to the end or a check did not hold; err is for what prevented the drills.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) (failed bool, err error) {
	o, err := parseOptions(args, stderr)
	if err != nil {
		return false, err
	}
	db, err := openStore()
	if err != nil {
		return false, err
	}
	defer db.db.Close()
	e := &drillEnv{
		api:      newAPIClient(o.api),
		metrics:  &metricsClient{url: o.metrics, client: &http.Client{Timeout: 10 * time.Second}},
		compose:  o.compose,
		store:    db,
		d:        o.d,
		progress: stderr,

		rolloutPath: o.rollout,
	}
	e.say("准备：注册用户、写入视频")
	info, err := e.setup(ctx)
	if err != nil {
		return false, fmt.Errorf("setup: %w", err)
	}
	var results []drillResult
	for i, d := range o.drills {
		e.say("演练 %d/%d：%s", i+1, len(o.drills), d.name)
		result := d.run(e, ctx)
		results = append(results, result)
		status := "通过"
		if result.failed() {
			status = "有问题"
		}
		e.say("演练 %d/%d 结束：%s", i+1, len(o.drills), status)
		if ctx.Err() != nil {
			break
		}
	}
	writeReport(stdout, info, results)
	for _, r := range results {
		if r.failed() {
			return true, nil
		}
	}
	return len(results) < len(o.drills), nil
}
