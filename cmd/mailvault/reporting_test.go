package main

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	syncengine "github.com/zekihan/mailvault/internal/sync"
)

func TestHumanStatsDistinguishDryRunWrites(t *testing.T) {
	oldJSON, oldDry := jsonOutput, dryRun
	t.Cleanup(func() { jsonOutput, dryRun = oldJSON, oldDry })
	jsonOutput, dryRun = false, true
	stats := &syncengine.SyncStats{
		TotalWritten: 1,
		Results:      []syncengine.SyncResult{{SourceName: "source", TargetName: "archive", MessagesWritten: 1}},
	}
	output, err := captureOutput(t, func() error { return printStats(stats) })
	if err != nil || !strings.Contains(output, "Dry run") || strings.Count(output, "1 would be written") != 2 {
		t.Fatalf("dry-run totals and pair output: %q, %v", output, err)
	}
	dryRun = false
	output, err = captureOutput(t, func() error { return printStats(stats) })
	if err != nil || !strings.Contains(output, "Sync completed") || strings.Count(output, "1 written") != 2 {
		t.Fatalf("sync totals and pair output: %q, %v", output, err)
	}
}

func TestHumanStatsReportOutputFailure(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "report")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	oldOutput, oldJSON := os.Stdout, jsonOutput
	defer func() { os.Stdout, jsonOutput = oldOutput, oldJSON }()
	os.Stdout, jsonOutput = file, false
	if err := printStats(&syncengine.SyncStats{}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("report write failure returned %v, want a closed output error", err)
	}
}

func TestJSONSyncFailureRetainsDetails(t *testing.T) {
	configureCLI(t)
	jsonOutput = true
	output, err := captureOutput(t, func() error { return runSync(nil, nil) })
	if err == nil {
		t.Fatal("failed sync returned success")
	}
	var doc struct {
		TotalErrors int `json:"TotalErrors"`
		Results     []struct {
			Errors []string `json:"Errors"`
		} `json:"Results"`
	}
	if err := json.Unmarshal([]byte(output), &doc); err != nil {
		t.Fatalf("invalid or uninformative JSON: %v", err)
	}
	if doc.TotalErrors != 1 || len(doc.Results) != 1 || len(doc.Results[0].Errors) != 1 || !strings.Contains(doc.Results[0].Errors[0], "connect") {
		t.Fatalf("missing source failure details: %s", output)
	}
}

func TestHumanStatsIncludeFinalizationErrors(t *testing.T) {
	configureCLI(t)
	jsonOutput = false
	var stats syncengine.SyncStats
	if err := json.Unmarshal([]byte(`{"TotalErrors":1,"FinalizationErrors":["closing target local: finalization fixture failure"]}`), &stats); err != nil {
		t.Fatal(err)
	}
	output, err := captureOutput(t, func() error { return printStats(&stats) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "finalization fixture failure") {
		t.Fatalf("missing finalization diagnostics: %s", output)
	}
}
