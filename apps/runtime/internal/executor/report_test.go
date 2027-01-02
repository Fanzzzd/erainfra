package executor

import (
	"errors"
	"strings"
	"testing"
)

func TestReportIsReadyOnlyWhenEveryCheckPassed(t *testing.T) {
	var report Report
	if report.Ready() {
		t.Fatal("a Worker that ran no checks must not be advertised as ready")
	}

	report.Pass(CheckKVM, "/dev/kvm")
	report.Pass(CheckNetPolicy, "denied")
	if !report.Ready() {
		t.Fatal("a report whose checks all passed must be ready")
	}

	report.Fail(CheckStorage, errors.New("thin-pool is full"))
	if report.Ready() {
		t.Fatal("one failed check must withdraw readiness entirely")
	}
}

func TestFailureSummaryNamesEveryBrokenPrerequisite(t *testing.T) {
	var report Report
	report.Pass(CheckKVM, "/dev/kvm")
	report.Fail(CheckCNIPlugins, errors.New("tc-redirect-tap missing"))
	report.Fail(CheckNetPolicy, errors.New("east-west drop removed"))

	summary := report.FailureSummary()
	for _, expected := range []string{
		CheckCNIPlugins,
		"tc-redirect-tap missing",
		CheckNetPolicy,
		"east-west drop removed",
	} {
		if !strings.Contains(summary, expected) {
			t.Fatalf("summary %q does not mention %q", summary, expected)
		}
	}
	if strings.Contains(summary, CheckKVM) {
		t.Fatalf("summary %q should not mention a check that passed", summary)
	}
	if new(Report).FailureSummary() != "" {
		t.Fatal("a report with no failures must summarize to nothing")
	}
}
