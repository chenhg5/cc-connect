package antigravity

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"
)

func TestGetUsageReadsNativeQuotaGroups(t *testing.T) {
	if workDir := os.Getenv("CC_AGY_USAGE_TEST_DIR"); workDir != "" {
		if !slices.Equal(os.Args[3:], []string{"--output-format=json", "-p", "/usage"}) {
			os.Exit(2)
		}
		if current, err := os.Getwd(); err != nil || !sameDirectory(current, workDir) {
			os.Exit(3)
		}
		resetAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		fmt.Printf(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
			{"name":"Gemini Models","buckets":[
				{"window":"weekly","remaining_fraction":0.8,"reset_time":%q},
				{"window":"5h","remaining_fraction":0},
				{"window":"5h","remaining_fraction":null}
			]},
			{"name":"Claude and GPT models","buckets":[
				{"window":"5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}
			]}
		]}}}`, resetAt)
		os.Exit(0)
	}

	dir := t.TempDir()
	a := &Agent{
		cmd:          os.Args[0],
		cliExtraArgs: []string{"-test.run=^TestGetUsageReadsNativeQuotaGroups$", "--"},
		workDir:      dir,
		configEnv:    []string{"CC_AGY_USAGE_TEST_DIR=" + dir},
		activeIdx:    -1,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	report, err := a.GetUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !report.ShowAllBuckets || len(report.Buckets) != 2 {
		t.Fatalf("expected two quota groups, got %+v", report)
	}
	gemini, others := report.Buckets[0], report.Buckets[1]
	if gemini.Name != "Gemini Models" || gemini.Allowed || !gemini.LimitReached || len(gemini.Windows) != 2 ||
		gemini.Windows[0].WindowSeconds != 604800 || gemini.Windows[0].UsedPercent != 20 ||
		gemini.Windows[0].ResetAtUnix == 0 || gemini.Windows[0].ResetAfterSeconds < 3500 ||
		gemini.Windows[1].WindowSeconds != 18000 || gemini.Windows[1].UsedPercent != 100 {
		t.Fatalf("unexpected Gemini quota: %+v", gemini)
	}
	if others.Name != "Claude and GPT models" || !others.Allowed || len(others.Windows) != 1 ||
		others.Windows[0].UsedPercent != 0 || others.Windows[0].ResetAtUnix != 0 {
		t.Fatalf("unexpected Claude and GPT quota: %+v", others)
	}
}

func sameDirectory(a, b string) bool {
	aInfo, aErr := os.Stat(a)
	bInfo, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && os.SameFile(aInfo, bInfo)
}
