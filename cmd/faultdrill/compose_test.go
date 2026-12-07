package main

import (
	"reflect"
	"testing"
)

func TestComposeArgs(t *testing.T) {
	c := composeCLI{project: "gostream-drill-ab12", envFile: "drill-results/.work/compose.env", files: []string{"compose.yaml", "compose.extra.yaml"}}
	got := c.args("kill", "--signal", "SIGKILL", "worker")
	want := []string{"compose", "--project-name", "gostream-drill-ab12", "--env-file", "drill-results/.work/compose.env",
		"-f", "compose.yaml", "-f", "compose.extra.yaml", "kill", "--signal", "SIGKILL", "worker"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("args = %q\nwant  %q", got, want)
	}
}

func TestParseQueues(t *testing.T) {
	out := "name\tmessages_ready\tmessages_unacknowledged\ngostream.notifications\t3\t10\r\ngostream.notifications.dead\t0\t0\nTimeout: 60.0 seconds\n"
	want := map[string]queueDepth{
		"gostream.notifications":      {ready: 3, unacked: 10},
		"gostream.notifications.dead": {ready: 0, unacked: 0},
	}
	if got := parseQueues(out); !reflect.DeepEqual(got, want) {
		t.Errorf("parseQueues = %+v", got)
	}
}

func TestParsePS(t *testing.T) {
	lines := `{"Service":"worker","State":"exited","Health":"","ExitCode":137}` + "\n" +
		`{"Service":"redis","State":"running","Health":"healthy","ExitCode":0}` + "\n"
	want := []serviceState{{Service: "worker", State: "exited", ExitCode: 137}, {Service: "redis", State: "running", Health: "healthy"}}
	got, err := parsePS(lines)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("lines: %+v, %v", got, err)
	}
	array := `[{"Service":"worker","State":"exited","Health":"","ExitCode":137},{"Service":"redis","State":"running","Health":"healthy","ExitCode":0}]`
	got, err = parsePS(array)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("array: %+v, %v", got, err)
	}
	if got, err := parsePS("  \n"); err != nil || got != nil {
		t.Errorf("empty: %+v, %v", got, err)
	}
	if _, err := parsePS("not json"); err == nil {
		t.Error("no error for a broken line")
	}
}

func TestLastLine(t *testing.T) {
	if got := lastLine("warning: x\nError: no such service: wroker\n\n"); got != "Error: no such service: wroker" {
		t.Errorf("lastLine = %q", got)
	}
	if got := lastLine(""); got != "" {
		t.Errorf("empty = %q", got)
	}
}
