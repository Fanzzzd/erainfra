package admission

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Fanzzzd/erainfra/apps/runtime/internal/jobmetrics"
)

// HostPressure reads whole-host I/O pressure.
func HostPressure(procRoot string) Pressure {
	return FilePressure(filepath.Join(procRoot, "pressure", "io"))
}

// CgroupPressure reads the I/O pressure of the cgroups the processes pids run in. It fails when
// one of them has no readable io.pressure, as on a host without the unified hierarchy.
//
// Whole-host pressure also counts work on disks no guest uses. On ubuntu0, cron jobs reading the
// HDD caused most of the minutes over the limit, and each one held starts on an idle SSD.
//
// The readings are summed. Stalls that overlap count twice, so the sum errs towards holding.
func CgroupPressure(procRoot, cgroupRoot string, pids ...int) (Pressure, error) {
	var sources []Pressure
	seen := map[string]bool{}
	for _, pid := range pids {
		cgroup, err := jobmetrics.ResolveCgroup(procRoot, cgroupRoot, pid)
		if err != nil {
			return nil, err
		}
		if cgroup.V2 == "" {
			return nil, errors.New("pressure: the host uses cgroup v1 controllers")
		}
		path := filepath.Join(cgroup.V2, "io.pressure")
		if seen[path] {
			continue
		}
		seen[path] = true
		source := FilePressure(path)
		if _, err := source(); err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	if len(sources) == 0 {
		return nil, errors.New("pressure: no process to measure")
	}
	return func() (PSI, error) {
		var sum PSI
		for _, source := range sources {
			reading, err := source()
			if err != nil {
				return PSI{}, err
			}
			sum.Avg10 = min(100, sum.Avg10+reading.Avg10)
			sum.Total += reading.Total
		}
		return sum, nil
	}, nil
}

// FilePressure reads io "some" pressure from path on each call. The file is a few bytes and the
// kernel serves it from memory, so reading it once a second per waiting Attempt costs nothing.
func FilePressure(path string) Pressure {
	return func() (PSI, error) {
		content, err := os.ReadFile(path)
		if err != nil {
			return PSI{}, err
		}
		return ParseSome(string(content))
	}
}

// ParseSome returns the avg10 and total fields of the "some" line of a PSI file. total is in
// microseconds:
//
//	some avg10=4.03 avg60=6.77 avg300=10.64 total=5945908642
//	full avg10=4.02 avg60=6.71 avg300=10.18 total=5720730406
func ParseSome(content string) (PSI, error) {
	for line := range strings.SplitSeq(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "some" {
			continue
		}
		var reading PSI
		var haveAvg, haveTotal bool
		for _, field := range fields[1:] {
			if value, ok := strings.CutPrefix(field, "avg10="); ok {
				parsed, err := strconv.ParseFloat(value, 64)
				if err != nil || parsed < 0 || parsed > 100 {
					return PSI{}, fmt.Errorf("pressure: avg10 %q is not a percentage", value)
				}
				reading.Avg10, haveAvg = parsed, true
			}
			if value, ok := strings.CutPrefix(field, "total="); ok {
				parsed, err := strconv.ParseUint(value, 10, 63)
				if err != nil {
					return PSI{}, fmt.Errorf("pressure: total %q is not a count of microseconds", value)
				}
				reading.Total, haveTotal = time.Duration(parsed)*time.Microsecond, true
			}
		}
		if !haveAvg || !haveTotal {
			return PSI{}, fmt.Errorf("pressure: some line lacks avg10 or total: %q", line)
		}
		return reading, nil
	}
	return PSI{}, fmt.Errorf("pressure: no some line in %q", content)
}
