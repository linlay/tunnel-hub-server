package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

const usage = `Tunnel Hub Auditor

  auditor list
  auditor run [-only ID,group,...]
  auditor inspect <report.json|->
  auditor serve [-port 5196]

run writes a JSON report to stdout. inspect reads JSON and prints a summary.
Both exit with status 1 if any selected case did not pass.`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code, err := execute(ctx, os.Args[1:], os.Stdin, os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "auditor:", err)
	}
	os.Exit(code)
}

func execute(ctx context.Context, args []string, in io.Reader, out io.Writer) (int, error) {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		return 0, printLine(out, usage)
	}
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return 2, errors.New("list does not accept arguments")
		}
		for _, c := range catalog {
			if _, err := fmt.Fprintf(out, "%s\t%s\t%s\n", c.ID, c.Group, c.Expected); err != nil {
				return 1, err
			}
		}
		return 0, nil
	case "run":
		flags := flag.NewFlagSet("run", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		only := flags.String("only", "", "comma-separated case IDs and groups")
		if err := flags.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0, printLine(out, usage)
			}
			return 2, err
		}
		if flags.NArg() != 0 {
			return 2, errors.New("run accepts only the -only option")
		}
		cases, err := selectCases(*only)
		if err != nil {
			return 2, err
		}
		report, runErr := runAudit(ctx, cases, nil)
		if report.Version == 0 {
			return 1, runErr
		}
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		if err := errors.Join(runErr, encoder.Encode(report)); err != nil {
			return 1, err
		}
		return report.exitCode(), nil
	case "inspect":
		if len(args) != 2 {
			return 2, errors.New("inspect requires one report path or - for stdin")
		}
		if args[1] != "-" {
			file, err := os.Open(args[1])
			if err != nil {
				return 1, err
			}
			defer file.Close()
			in = file
		}
		return inspect(in, out)
	case "serve":
		return serve(ctx, args[1:], out)
	default:
		return 2, fmt.Errorf("unknown command %q; see auditor help", args[0])
	}
}

func inspect(in io.Reader, out io.Writer) (int, error) {
	decoder := json.NewDecoder(in)
	var report auditReport
	if err := decoder.Decode(&report); err != nil {
		return 1, fmt.Errorf("read report: %w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return 1, errors.New("report must contain one JSON object")
	}
	if report.Version != reportVersion || report.Revision == "" || len(report.Results) == 0 {
		return 1, errors.New("invalid or unsupported audit report")
	}
	passed := 0
	for _, result := range report.Results {
		if result.ID == "" || result.Test == "" || result.Status != result.Evidence.verdict() {
			return 1, fmt.Errorf("result %q does not match its recorded evidence", result.ID)
		}
		if result.Status == "passed" {
			passed++
		}
	}
	if _, err := fmt.Fprintf(out, "%s (dirty=%t, %s, %s)  %d/%d passed\n", report.Revision, report.Dirty, report.Host, report.Database, passed, len(report.Results)); err != nil {
		return 1, err
	}
	for _, result := range report.Results {
		if _, err := fmt.Fprintf(out, "%s  %-21s %s (%d ms)\n", result.ID, result.Status, result.Expected, result.ElapsedMS); err != nil {
			return 1, err
		}
		if result.Diagnostic != "" {
			if err := printLine(out, result.Diagnostic); err != nil {
				return 1, err
			}
		}
	}
	return report.exitCode(), nil
}

func (report auditReport) exitCode() int {
	for _, result := range report.Results {
		if result.Status != "passed" {
			return 1
		}
	}
	return 0
}

func printLine(out io.Writer, line string) error {
	_, err := fmt.Fprintln(out, line)
	return err
}
