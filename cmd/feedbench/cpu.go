package main

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// cpuSample is one reading of docker stats: when it was taken, which service, and how much CPU the
// service's container used, in percent of one CPU (350 is three and a half).
type cpuSample struct {
	at      time.Time
	service string
	percent float64
}

// replicaNumber matches the number at the end of a Compose container's name.
var replicaNumber = regexp.MustCompile(`-\d+$`)

// serviceOf names the service of a Compose container, which is called <project>-<service>-<n>: the part
// after the last hyphen once the number is gone. The services the benchmark reads have no hyphen.
func serviceOf(container string) string {
	name := replicaNumber.ReplaceAllString(container, "")
	return name[strings.LastIndex(name, "-")+1:]
}

// parseCPUSamples reads the lines scripts/hot-benchmark.sh writes, "<Unix seconds> <container> <CPU>%",
// and skips the ones it cannot read, such as "--" for a container that is still starting.
func parseCPUSamples(r io.Reader) ([]cpuSample, error) {
	var samples []cpuSample
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 3 || !strings.HasSuffix(fields[2], "%") {
			continue
		}
		seconds, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		percent, err := strconv.ParseFloat(strings.TrimSuffix(fields[2], "%"), 64)
		if err != nil {
			continue
		}
		samples = append(samples, cpuSample{at: time.Unix(seconds, 0), service: serviceOf(fields[1]), percent: percent})
	}
	return samples, scanner.Err()
}

// loadCPU reads the docker stats file at path; none at all ("" or a missing file) gives no readings.
func loadCPU(path string) ([]cpuSample, error) {
	if path == "" {
		return nil, nil
	}
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return parseCPUSamples(file)
}

// cpuStat is a service's CPU over a stretch of time, in percent of one CPU: the mean of the readings
// and the highest one.
type cpuStat struct {
	mean, peak float64
	readings   int
}

// readingMidpoint: the script notes the time before it runs docker stats, which then takes two
// samples about a second apart and reports the CPU between them. A reading stands for about the
// second after its time stamp, so it counts at its time stamp plus this.
const readingMidpoint = time.Second

// cpuBetween summarizes, by service, the readings whose middle falls from from to to. With a reading
// about every 2 seconds, a window shorter than that may have none.
func cpuBetween(samples []cpuSample, from, to time.Time) map[string]cpuStat {
	sums := map[string]cpuStat{}
	for _, s := range samples {
		middle := s.at.Add(readingMidpoint)
		if middle.Before(from) || middle.After(to) {
			continue
		}
		stat := sums[s.service]
		stat.mean += s.percent
		stat.peak = max(stat.peak, s.percent)
		stat.readings++
		sums[s.service] = stat
	}
	for service, stat := range sums {
		stat.mean /= float64(stat.readings)
		sums[service] = stat
	}
	return sums
}
