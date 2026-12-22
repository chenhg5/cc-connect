//go:build linux

package core

import (
	"strings"
	"testing"
)

func TestParseProcStatusAnonBytesPrefersRssAnonAndFallsBackToVmRSS(t *testing.T) {
	native := strings.Join([]string{
		"Name:\tagent",
		"VmSize:\t2458620 kB",
		"VmRSS:\t492328 kB",
		"RssAnon:\t310000 kB",
	}, "\n")
	if got := parseProcStatusAnonBytes(strings.NewReader(native)); got != 310000*1024 {
		t.Fatalf("native = %d, want %d", got, 310000*1024)
	}

	zeroAnon := "VmRSS:\t1234 kB\nRssAnon:\t0 kB\n"
	if got := parseProcStatusAnonBytes(strings.NewReader(zeroAnon)); got != 0 {
		t.Fatalf("zero RssAnon = %d, want 0", got)
	}

	noRssAnon := strings.Join([]string{
		"Name:\tagent",
		"VmSize:\t2458620 kB",
		"VmRSS:\t492328 kB",
		"VmData:\t306832 kB",
	}, "\n")
	if got := parseProcStatusAnonBytes(strings.NewReader(noRssAnon)); got != 492328*1024 {
		t.Fatalf("fallback = %d, want %d", got, 492328*1024)
	}
}
