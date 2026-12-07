package main

import (
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestParseOptions(t *testing.T) {
	base := []string{"-project", "gostream-drill-ab12", "-env-file", "e.env", "-api", "http://127.0.0.1:1", "-metrics", "http://127.0.0.1:2/metrics"}
	o, err := parseOptions(base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.drills) != len(drills) || o.d != normalDurations || !reflect.DeepEqual(o.compose.files, []string{"compose.yaml"}) {
		t.Errorf("defaults: %d drills, %+v, files %q", len(o.drills), o.d, o.compose.files)
	}
	o, err = parseOptions(append(base, "-quick", "-drills", "mysql-lock, redis-stop", "-compose-files", "compose.yaml,compose.extra.yaml"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range o.drills {
		names = append(names, d.name)
	}
	if o.d != quickDurations || !reflect.DeepEqual(names, []string{"redis-stop", "mysql-lock"}) || len(o.compose.files) != 2 {
		t.Errorf("quick, two drills in the program's order, two files: %+v %q %q", o.d, names, o.compose.files)
	}

	refused := map[string][]string{
		"the dev stack":    {"-project", "gostream-dev", "-env-file", "e", "-api", "a", "-metrics", "m"},
		"another project":  {"-project", "shop-drill-1", "-env-file", "e", "-api", "a", "-metrics", "m"},
		"no env file":      {"-project", "gostream-drill-1", "-api", "a", "-metrics", "m"},
		"no metrics":       {"-project", "gostream-drill-1", "-env-file", "e", "-api", "a"},
		"an unknown drill": append(append([]string{}, base...), "-drills", "redis-stop,disk-full"),
		"stray argument":   append(append([]string{}, base...), "extra"),
		"an unknown flag":  append(append([]string{}, base...), "-force"),
	}
	for name, args := range refused {
		if _, err := parseOptions(args, io.Discard); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := parseOptions([]string{"-project", "gostream-dev", "-env-file", "e", "-api", "a", "-metrics", "m"}, io.Discard); err == nil || !strings.Contains(err.Error(), projectPrefix) {
		t.Errorf("the refusal should name the prefix: %v", err)
	}
}
