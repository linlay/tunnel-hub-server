package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const reportVersion = 1

type auditReport struct {
	Version    int          `json:"version"`
	Revision   string       `json:"revision"`
	Dirty      bool         `json:"dirty"`
	Host       string       `json:"host"`
	Database   string       `json:"database"`
	StartedAt  time.Time    `json:"startedAt"`
	FinishedAt time.Time    `json:"finishedAt"`
	Results    []caseResult `json:"results"`
}

type caseResult struct {
	auditCase
	Status       string       `json:"status"`
	SourceSHA256 string       `json:"sourceSHA256,omitempty"`
	ElapsedMS    int64        `json:"elapsedMs"`
	Evidence     *observation `json:"evidence,omitempty"`
	Diagnostic   string       `json:"diagnostic,omitempty"`
}

type observation struct {
	Started       bool   `json:"started"`
	TestAction    string `json:"testAction,omitempty"`
	PackageAction string `json:"packageAction,omitempty"`
	ExitCode      int    `json:"exitCode"`
	InvalidOutput bool   `json:"invalidOutput,omitempty"`
}

func (e *observation) verdict() string {
	switch {
	case e == nil:
		return "not_run"
	case !e.Started || e.InvalidOutput:
		return "insufficient_evidence"
	case e.TestAction == "pass" && e.PackageAction == "pass" && e.ExitCode == 0:
		return "passed"
	case e.TestAction == "fail" && e.PackageAction == "fail" && e.ExitCode == 1:
		return "failed"
	case e.TestAction == "skip" && e.PackageAction == "pass" && e.ExitCode == 0:
		return "skipped"
	default:
		return "insufficient_evidence"
	}
}

func runAudit(ctx context.Context, cases []auditCase, progress func(string, []caseResult)) (report auditReport, err error) {
	root, err := gitOutput(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return report, fmt.Errorf("run from the tunnel-hub-server checkout: %w", err)
	}
	if _, err := os.Stat(filepath.Join(root, "cmd", "relay", "main.go")); err != nil {
		return report, errors.New("run from the tunnel-hub-server checkout")
	}
	revision, err := gitOutput(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return report, err
	}
	changes, err := gitOutput(ctx, root, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return report, err
	}
	scratch, err := os.MkdirTemp("", "tunnel-hub-auditor-")
	if err != nil {
		return report, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()

	report = auditReport{
		Version: reportVersion, Revision: revision, Dirty: changes != "", Database: "sqlite",
		Host: runtime.GOOS + "/" + runtime.GOARCH, StartedAt: time.Now().UTC(),
		Results: make([]caseResult, 0, len(cases)),
	}
	for _, c := range cases {
		// Finish the active case so Go integration fixtures can clean up.
		if ctx.Err() != nil {
			report.Results = append(report.Results, caseResult{auditCase: c, Status: "not_run", Diagnostic: "audit interrupted before case started"})
			continue
		}
		if progress != nil {
			progress(c.ID, report.Results)
		}
		report.Results = append(report.Results, runCase(root, scratch, c))
	}
	report.FinishedAt = time.Now().UTC()
	return report, nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GIT_OPTIONAL_LOCKS=0")
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimRight(string(output), "\r\n"), nil
}

func runCase(root, scratch string, c auditCase) caseResult {
	result := caseResult{auditCase: c, Status: "insufficient_evidence", Evidence: &observation{ExitCode: -1}}
	source, err := os.ReadFile(filepath.Join(root, c.Source))
	if err != nil {
		result.Diagnostic = err.Error()
		return result
	}
	result.SourceSHA256 = fmt.Sprintf("%x", sha256.Sum256(source))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-mod=readonly", "-json", "-count=1", "-timeout=45s",
		"-run", "^"+regexp.QuoteMeta(c.Test)+"$", "./"+filepath.ToSlash(filepath.Dir(c.Source)))
	cmd.Dir = root
	cmd.Env = append(cmd.Environ(), "GOTOOLCHAIN=local", "GOWORK=off", "GOFLAGS=", "TEST_DATABASE_TYPE=sqlite",
		"GOTMPDIR="+scratch, "TMPDIR="+scratch, "TMP="+scratch, "TEMP="+scratch)
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	started := time.Now()
	runErr := cmd.Run()
	result.ElapsedMS = time.Since(started).Milliseconds()
	var exitErr *exec.ExitError
	switch {
	case runErr == nil:
		result.Evidence.ExitCode = 0
	case errors.As(runErr, &exitErr) && ctx.Err() == nil:
		result.Evidence.ExitCode = exitErr.ExitCode()
	}
	log, decodeErr := result.Evidence.readEvents(&stdout, c.Test)
	result.Evidence.InvalidOutput = decodeErr != nil
	result.Status = result.Evidence.verdict()
	if result.Status != "passed" {
		diagnostic := strings.TrimSpace(log + "\n" + stderr.String())
		if len(diagnostic) > 4096 {
			diagnostic = diagnostic[len(diagnostic)-4096:]
		}
		if err := errors.Join(ctx.Err(), runErr, decodeErr); err != nil {
			diagnostic = strings.TrimSpace(err.Error() + "\n" + diagnostic)
		}
		if diagnostic == "" {
			diagnostic = "missing the expected Go test events"
		}
		result.Diagnostic = diagnostic
	}
	return result
}

func (e *observation) readEvents(r io.Reader, test string) (string, error) {
	decoder := json.NewDecoder(r)
	var log strings.Builder
	for {
		var event struct{ Action, Test, Output string }
		err := decoder.Decode(&event)
		if errors.Is(err, io.EOF) {
			return log.String(), nil
		}
		if err != nil {
			return log.String(), fmt.Errorf("decode Go test event: %w", err)
		}
		log.WriteString(event.Output)
		switch event.Test {
		case test:
			switch event.Action {
			case "run":
				e.Started = true
			case "pass", "fail", "skip":
				e.TestAction = event.Action
			}
		case "":
			switch event.Action {
			case "pass", "fail", "skip":
				e.PackageAction = event.Action
			}
		}
	}
}
