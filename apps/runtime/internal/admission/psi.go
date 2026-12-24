package admission

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Fanzzzd/erainfra/apps/runtime/internal/jobmetrics"
)

// IOPressureFile is the file whose I/O pressure says how much this runtime's own guests stall:
// io.pressure of the cgroup the runtime runs in, which its Firecracker children share. Whole-host
// pressure also counts work on disks no guest uses. On ubuntu0, cron jobs reading the HDD caused
// most of the minutes over the limit, and each one held starts on an idle SSD. Without a unified
// cgroup hierarchy the kernel keeps no such file, and whole-host pressure is the closest reading.
func IOPressureFile(procRoot, cgroupRoot string) string {
	host := filepath.Join(procRoot, "pressure", "io")
	source, err := jobmetrics.ResolveCgroup(procRoot, cgroupRoot, os.Getpid())
	if err != nil || source.V2 == "" {
		return host
	}
	own := filepath.Join(source.V2, "io.pressure")
	if _, err := FilePressure(own)(); err != nil {
		return host
	}
	return own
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
