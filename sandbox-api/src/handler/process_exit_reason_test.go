package handler

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/blaxel-ai/sandbox-api/src/handler/process"
)

func TestProcessResponseExitDetails(t *testing.T) {
	raw, err := stdjson.Marshal(processResponse(process.ProcessSnapshot{
		Status: process.StatusKilled, ExitCode: 137, Signal: "SIGKILL", ExitReason: process.ExitReasonTimeout,
	}))
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]interface{}
	if err := stdjson.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body["exitCode"] != float64(137) || body["signal"] != "SIGKILL" || body["exitReason"] != "timeout" {
		t.Fatalf("wrong exit details: %s", raw)
	}

	// A running process has no reason or signal yet: both are omitted.
	raw, _ = stdjson.Marshal(processResponse(process.ProcessSnapshot{Status: process.StatusRunning}))
	body = map[string]interface{}{}
	if err := stdjson.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["signal"]; ok {
		t.Fatalf("signal set on a running process: %s", raw)
	}
	if _, ok := body["exitReason"]; ok {
		t.Fatalf("exitReason set on a running process: %s", raw)
	}
}

func TestProcessStartErrorStatus(t *testing.T) {
	if got := processStartErrorStatus(fmt.Errorf("start: %w", process.ErrNoSpace)); got != http.StatusInsufficientStorage {
		t.Fatalf("full disk: got %d, want 507", got)
	}
	if got := processStartErrorStatus(errors.New("bad command")); got != http.StatusUnprocessableEntity {
		t.Fatalf("other error: got %d, want 422", got)
	}
}
