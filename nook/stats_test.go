package main

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"runtime"
	"testing"
)

func TestStatsReportsAvailableCPUCount(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Sampler{}).handle(rec, httptest.NewRequest("GET", "/api/stats", nil))

	var stats Stats
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.CPUCoresAvailable != runtime.NumCPU() {
		t.Fatalf("available CPU cores = %d, want %d", stats.CPUCoresAvailable, runtime.NumCPU())
	}
}

func TestParseCPUSamplesAndPerCorePercentages(t *testing.T) {
	previousAggregate, previousCores := parseCPUSamples([]byte(
		"cpu 100 0 50 800 10 0 0 0\n" +
			"cpu0 50 0 25 400 5 0 0 0\n" +
			"cpu1 50 0 25 400 5 0 0 0\n",
	))
	currentAggregate, currentCores := parseCPUSamples([]byte(
		"cpu 110 0 60 820 10 0 0 0\n" +
			"cpu0 60 0 30 405 5 0 0 0\n" +
			"cpu1 55 0 25 410 5 0 0 0\n",
	))

	if got, ok := cpuPercent(previousAggregate, currentAggregate); !ok || got != 50 {
		t.Fatalf("aggregate CPU usage = %v, %v; want 50%%, valid", got, ok)
	}
	got := cpuCorePercents(previousCores, currentCores)
	if len(got) != 2 || got[0].Core != 0 || got[0].Percent != 75 || got[1].Core != 1 || math.Abs(got[1].Percent-100.0/3) > 0.001 {
		t.Fatalf("per-core CPU usage = %#v", got)
	}
}

func TestParseMemInfoIncludesSwapUsage(t *testing.T) {
	total, used, swapTotal, swapUsed := parseMemInfo([]byte(
		"MemTotal:       1000 kB\n" +
			"MemAvailable:    250 kB\n" +
			"SwapTotal:       500 kB\n" +
			"SwapFree:        125 kB\n",
	))
	if total != 1000*1024 || used != 750*1024 || swapTotal != 500*1024 || swapUsed != 375*1024 {
		t.Fatalf("memory stats = total %d, used %d, swap total %d, swap used %d", total, used, swapTotal, swapUsed)
	}
}
