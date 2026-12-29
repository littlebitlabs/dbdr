package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/report"
)

// resultVersion is the version of the --result-json layout.
const resultVersion = 1

// outcome is what the running command has told main about itself, for
// the JSON result (issue #31). A command fills in what it knows as it
// goes; whatever is there when it returns, with or without an error, is
// what gets written.
var outcome struct {
	command  string
	rep      *report.Run
	manifest string
	// rowsCounted is false for a command that does not count rows as it
	// loads them (a native restore): the result then leaves them out
	// rather than say 0.
	rowsCounted bool
	// checks are a --dry-run's findings.
	checks []resultCheck
	// resultToStdout is true when --result-json=- : what a command
	// would print to stdout then goes to stderr.
	resultToStdout bool
}

// resultCheck is one --dry-run finding; Scope is the database it is
// about, empty for the run as a whole.
type resultCheck struct {
	Scope string `json:"scope,omitempty"`
	dumper.Check
}

type resultError struct {
	Class   string `json:"class"`
	Message string `json:"message"`
}

type resultTable struct {
	Name       string `json:"name"`
	Rows       *int64 `json:"rows,omitempty"`
	RowsExact  *bool  `json:"rows_exact,omitempty"`
	Bytes      int64  `json:"bytes"`
	DurationMS int64  `json:"duration_ms"`
	Checksum   string `json:"checksum,omitempty"`
}

type resultDatabase struct {
	Name    string        `json:"name"`
	Tables  []resultTable `json:"tables"`
	LeftOut []string      `json:"left_out"`
	// LargeObjects are those the run wrote or loaded, or compared.
	LargeObjects *resultLarge `json:"large_objects,omitempty"`
}

type resultLarge struct {
	Count int64 `json:"count"`
	Bytes int64 `json:"bytes"`
}

type result struct {
	ResultVersion int              `json:"result_version"`
	Command       string           `json:"command"`
	Outcome       string           `json:"outcome"` // "ok" or "error"
	ExitCode      int              `json:"exit_code"`
	Error         *resultError     `json:"error,omitempty"`
	DbdrVersion   string           `json:"dbdr_version"`
	Engine        string           `json:"engine,omitempty"`
	ServerVersion string           `json:"server_version,omitempty"`
	Format        string           `json:"format,omitempty"`
	Started       time.Time        `json:"started"`
	Finished      time.Time        `json:"finished"`
	DurationMS    int64            `json:"duration_ms"`
	Databases     []resultDatabase `json:"databases"`
	Files         []report.File    `json:"files"`
	Manifest      string           `json:"manifest,omitempty"`
	DryRun        bool             `json:"dry_run,omitempty"`
	Checks        []resultCheck    `json:"checks,omitempty"`
}

// resultPathFromArgs finds --result-json on the command line without
// parsing the rest of it, so that a command line that cannot be parsed
// still gets its result written.
func resultPathFromArgs(args []string) string {
	for i, a := range args {
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "result-json" {
			continue
		}
		if hasValue {
			return value
		}
		if i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// commandFromArgs names the command for a run that failed before it
// could say so itself.
func commandFromArgs(args []string) string {
	if len(args) > 0 {
		switch args[0] {
		case "restore", "verify", "list-databases", "decrypt":
			return args[0]
		}
	}
	return "dump"
}

func buildResult(args []string, started, finished time.Time, err error) *result {
	class := exitcode.Of(err)
	res := &result{
		ResultVersion: resultVersion,
		Command:       outcome.command,
		Outcome:       "ok",
		ExitCode:      exitcode.Code(class),
		DbdrVersion:   buildVersion(),
		Started:       started.UTC(),
		Finished:      finished.UTC(),
		DurationMS:    finished.Sub(started).Milliseconds(),
		Databases:     []resultDatabase{},
		Files:         []report.File{},
		Manifest:      outcome.manifest,
		DryRun:        outcome.checks != nil,
		Checks:        outcome.checks,
	}
	if res.Command == "" {
		res.Command = commandFromArgs(args)
	}
	if err != nil {
		res.Outcome = "error"
		res.Error = &resultError{Class: string(class), Message: err.Error()}
	}
	if rep := outcome.rep; rep != nil {
		res.Engine, res.ServerVersion, res.Format = rep.Engine, rep.ServerVersion, rep.Format
		if rep.Files != nil {
			res.Files = rep.Files
		}
		for _, db := range rep.Databases {
			rd := resultDatabase{Name: db.Name, Tables: []resultTable{}, LeftOut: db.LeftOut}
			if rd.LeftOut == nil {
				rd.LeftOut = []string{}
			}
			if l := db.LargeObjects; l != nil {
				rd.LargeObjects = &resultLarge{Count: l.Count, Bytes: l.Bytes}
			}
			for _, t := range db.Tables {
				rt := resultTable{Name: t.Name, Bytes: t.Bytes, DurationMS: t.DurationMS, Checksum: t.Checksum}
				if rep.Encryption != nil {
					// The manifest does not show these either.
					rt.Checksum = ""
				}
				if outcome.rowsCounted {
					rows, exact := t.Rows, t.RowsExact
					rt.Rows, rt.RowsExact = &rows, &exact
				}
				rd.Tables = append(rd.Tables, rt)
			}
			res.Databases = append(res.Databases, rd)
		}
	}
	return res
}

// writeResult writes the result to path, or to stdout for "-".
func writeResult(path string, res *result) error {
	data, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if path == "-" {
		_, err = os.Stdout.Write(data)
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write --result-json: %w", err)
	}
	return nil
}
