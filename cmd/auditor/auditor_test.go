package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestSelectCases(t *testing.T) {
	cases, err := selectCases("t01, webapp, W02")
	if err != nil || len(cases) != 3 || cases[0].ID != "T01" || cases[1].ID != "W01" || cases[2].ID != "W02" {
		t.Fatalf("unexpected selection: %+v, %v", cases, err)
	}
	if _, err := selectCases("tunnel,missing"); err == nil {
		t.Fatal("accepted an unknown selector")
	}
}

func TestEvidenceRequiresExactCompletedTest(t *testing.T) {
	for _, tc := range []struct {
		name, events, want string
		exit               int
	}{
		{"pass", `{"Action":"run","Test":"TestRoute"} {"Action":"pass","Test":"TestRoute"} {"Action":"pass"}`, "passed", 0},
		{"assertion", `{"Action":"run","Test":"TestRoute"} {"Action":"fail","Test":"TestRoute"} {"Action":"fail"}`, "failed", 1},
		{"skip", `{"Action":"run","Test":"TestRoute"} {"Action":"skip","Test":"TestRoute"} {"Action":"pass"}`, "skipped", 0},
		{"missing test", `{"Action":"pass"}`, "insufficient_evidence", 0},
		{"other test", `{"Action":"run","Test":"TestOther"} {"Action":"pass","Test":"TestOther"} {"Action":"pass"}`, "insufficient_evidence", 0},
		{"unfinished package", `{"Action":"run","Test":"TestRoute"} {"Action":"pass","Test":"TestRoute"}`, "insufficient_evidence", 1},
		{"damaged events", `{"Action":"run","Test":"TestRoute"} {"Action":"pass","Test":"TestRoute"} {"Action":"pass"} {`, "insufficient_evidence", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := observation{ExitCode: tc.exit}
			_, err := e.readEvents(strings.NewReader(tc.events), "TestRoute")
			e.InvalidOutput = err != nil
			if got := e.verdict(); got != tc.want {
				t.Fatalf("verdict = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestInspectChecksRecordedVerdict(t *testing.T) {
	report := auditReport{Version: reportVersion, Revision: "test-revision", Results: []caseResult{
		{auditCase: catalog[0], Status: "skipped", Evidence: &observation{Started: true, TestAction: "skip", PackageAction: "pass"}},
	}}
	var input, output bytes.Buffer
	if err := json.NewEncoder(&input).Encode(report); err != nil {
		t.Fatal(err)
	}
	if code, err := inspect(&input, &output); code != 1 || err != nil || !strings.Contains(output.String(), "0/1 passed") {
		t.Fatalf("code=%d err=%v output=%q", code, err, output.String())
	}
	report.Results[0].Status = "passed"
	input.Reset()
	if err := json.NewEncoder(&input).Encode(report); err != nil {
		t.Fatal(err)
	}
	if code, err := inspect(&input, &output); code != 1 || err == nil {
		t.Fatalf("inconsistent report accepted: code=%d err=%v", code, err)
	}
}
