package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// logEntry is one line of a container's log.
type logEntry struct {
	at      time.Time // when Docker received it, on this machine's clock
	level   string    // INFO, WARN or ERROR for the JSON lines of slog; empty for other lines
	msg     string
	err     string // the "error" attribute
	request string // method, route and status of an access log line ("request")
	text    string // a line that is not JSON, without the date and time it starts with
}

// parseLogLine reads a line of docker compose logs --timestamps. skew is how far Docker's clock is
// ahead of this machine's.
func parseLogLine(line string, skew time.Duration) (logEntry, bool) {
	stamp, rest, ok := strings.Cut(line, " ")
	if !ok {
		return logEntry{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return logEntry{}, false
	}
	e := logEntry{at: at.Add(-skew)}
	if strings.HasPrefix(rest, "{") {
		var fields map[string]any
		if json.Unmarshal([]byte(rest), &fields) == nil {
			e.level, _ = fields["level"].(string)
			e.msg, _ = fields["msg"].(string)
			e.err, _ = fields["error"].(string)
			if e.msg == "request" {
				status, _ := fields["status"].(float64)
				e.request = fmt.Sprintf("%v %v %.0f", fields["method"], fields["route"], status)
			}
			return e, true
		}
	}
	e.text = logDate.ReplaceAllString(rest, "$1")
	return e, true
}

// parseLog reads every line that parseLogLine understands.
func parseLog(lines []string, skew time.Duration) []logEntry {
	entries := make([]logEntry, 0, len(lines))
	for _, line := range lines {
		if e, ok := parseLogLine(line, skew); ok {
			entries = append(entries, e)
		}
	}
	return entries
}

var (
	// logDate is the date and time with which the standard log package starts a line, after an
	// optional prefix such as "[mysql] " (the MySQL driver) or "redis: " (go-redis).
	logDate = regexp.MustCompile(`^(\[\w+\] |\w+: )?\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(\.\d+)? `)
	// localPort is the client side of a TCP connection in an error, such as 172.18.0.5:41234->; the
	// port changes with every connection.
	localPort = regexp.MustCompile(`(\d+\.\d+\.\d+\.\d+):\d+->`)
	// credentials is the user and password of a URL, which a log line should never show.
	credentials = regexp.MustCompile(`://[^@/\s]+@`)
	// eventID is the ID of an outbox event in the worker's messages.
	eventID = regexp.MustCompile(`事件 \d+`)
	// resentLine is what the worker logs after a round that resent signals.
	resentLine = regexp.MustCompile(`^补发了 (\d+) 个新通知的提示$`)
)

// resentSignals adds up the worker's resend rounds logged in [from, to): how many rounds resent
// something, how many signals they resent, and when the first of them was logged.
func resentSignals(entries []logEntry, from, to time.Time) (rounds, signals int, first time.Time) {
	for _, e := range entries {
		if e.at.Before(from) || !e.at.Before(to) {
			continue
		}
		m := resentLine.FindStringSubmatch(e.msg)
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1]) // the pattern only matches digits
		if rounds == 0 {
			first = e.at
		}
		rounds++
		signals += n
	}
	return rounds, signals, first
}

// normalize makes lines that say the same thing equal: it hides the client port of a connection and
// an event's ID, and it hides credentials.
func normalize(s string) string {
	s = credentials.ReplaceAllString(s, "://***@")
	s = localPort.ReplaceAllString(s, "$1:*->")
	s = eventID.ReplaceAllString(s, "事件 N")
	return strings.ReplaceAll(s, "`", "'")
}

// describe is what a log line says, in one line: level, message and error, or the text of a line
// that is not JSON.
func (e logEntry) describe() string {
	if e.level == "" {
		return "非 JSON：" + normalize(e.text)
	}
	text := e.level + " " + e.msg
	if e.request != "" {
		text += "（" + e.request + "）"
	}
	if e.err != "" {
		text += "：" + e.err
	}
	return normalize(text)
}

// logGroup is a kind of log line and how often it appeared.
type logGroup struct {
	text  string
	count int
}

// problemGroups groups the WARN and ERROR lines, and the lines that are not JSON, written in
// [from, to): the most frequent first, at most limit groups.
func problemGroups(entries []logEntry, from, to time.Time, limit int) []logGroup {
	counts := make(map[string]int)
	for _, e := range entries {
		if e.at.Before(from) || !e.at.Before(to) {
			continue
		}
		if e.level != "" && e.level != "WARN" && e.level != "ERROR" {
			continue
		}
		counts[e.describe()]++
	}
	groups := make([]logGroup, 0, len(counts))
	for text, count := range counts {
		groups = append(groups, logGroup{text: text, count: count})
	}
	slices.SortFunc(groups, func(a, b logGroup) int {
		return cmp.Or(cmp.Compare(b.count, a.count), cmp.Compare(a.text, b.text))
	})
	if len(groups) > limit {
		groups = groups[:limit]
	}
	return groups
}

// timelineLines lists the lines written in [from, to), each with its time relative to origin. Lines
// that say the same thing one after another become one, with how often and until when. At most limit
// lines; the last says how many were left out.
func timelineLines(entries []logEntry, origin, from, to time.Time, limit int) []string {
	type run struct {
		text        string
		first, last time.Time
		count       int
	}
	var runs []run
	for _, e := range entries {
		if e.at.Before(from) || !e.at.Before(to) {
			continue
		}
		text := e.describe()
		if n := len(runs); n > 0 && runs[n-1].text == text {
			runs[n-1].last = e.at
			runs[n-1].count++
			continue
		}
		runs = append(runs, run{text: text, first: e.at, last: e.at, count: 1})
	}
	lines := make([]string, 0, min(len(runs), limit))
	for i, r := range runs {
		if i == limit {
			lines = append(lines, fmt.Sprintf("……后面还有 %d 条", len(runs)-limit))
			break
		}
		line := fmt.Sprintf("%s `%s`", offset(r.first, origin), r.text)
		if r.count > 1 {
			line += fmt.Sprintf("（连续 %d 次，到 %s）", r.count, offset(r.last, origin))
		}
		lines = append(lines, line)
	}
	return lines
}

// offset writes t relative to origin in seconds, with its sign: +1.5 s, -10.0 s.
func offset(t, origin time.Time) string {
	return fmt.Sprintf("%+.1f s", t.Sub(origin).Seconds())
}
