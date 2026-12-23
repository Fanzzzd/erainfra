package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

var cellSanitizer = strings.NewReplacer("\t", " ", "\n", " ")

// writeJSON prints a value indented, with a trailing newline, so `| jq` and a
// human both read it.
func writeJSON(w io.Writer, v any) error {
	bw := bufio.NewWriterSize(w, 64*1024)
	enc := json.NewEncoder(bw)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	return bw.Flush()
}

// writeRawJSON re-indents a body from the API without decoding it, so a field
// the server adds later reaches scripts without a CLI release.
func writeRawJSON(w io.Writer, body []byte) error {
	var out bytes.Buffer
	out.Grow(len(body) + len(body)/4 + 1)
	if err := json.Indent(&out, body, "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	_, err := w.Write(out.Bytes())
	return err
}

func newTable(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
}

func row(tw *tabwriter.Writer, cells ...string) {
	var stackBuf [256]byte
	line := stackBuf[:0]
	for i, cell := range cells {
		if i > 0 {
			line = append(line, '\t')
		}
		// A tab or newline inside a value would break the column layout.
		if strings.ContainsAny(cell, "\t\n") {
			cell = cellSanitizer.Replace(cell)
		}
		line = append(line, cell...)
	}
	line = append(line, '\n')
	_, _ = tw.Write(line)
}

func orDash(value *string) string {
	if value == nil || *value == "" {
		return "-"
	}
	return *value
}

// ago renders an RFC 3339 timestamp from the API relative to now.
func ago(timestamp *string, now time.Time) string {
	if timestamp == nil {
		return "-"
	}
	at, err := time.Parse(time.RFC3339Nano, *timestamp)
	if err != nil {
		return *timestamp
	}
	elapsed := now.Sub(at)
	switch {
	case elapsed < 5*time.Second:
		return "just now"
	case elapsed < time.Minute:
		return strconv.Itoa(int(elapsed.Seconds())) + "s ago"
	case elapsed < time.Hour:
		return strconv.Itoa(int(elapsed.Minutes())) + "m ago"
	case elapsed < 48*time.Hour:
		return strconv.Itoa(int(elapsed.Hours())) + "h ago"
	}
	return strconv.Itoa(int(elapsed.Hours()/24)) + "d ago"
}

// millis renders a duration the API reports in milliseconds.
func millis(ms *int64) string {
	if ms == nil {
		return "-"
	}
	d := time.Duration(*ms) * time.Millisecond
	switch {
	case d < time.Second:
		return strconv.FormatInt(*ms, 10) + "ms"
	case d < time.Minute:
		return strconv.Itoa(int(d.Seconds())) + "s"
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

func memory(mib int64) string {
	if mib%1024 == 0 {
		return strconv.FormatInt(mib/1024, 10) + " GiB"
	}
	return strconv.FormatInt(mib, 10) + " MiB"
}
