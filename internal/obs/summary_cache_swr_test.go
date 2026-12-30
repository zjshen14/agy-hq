package obs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadSummaryCacheStaleMatchesSameDayAndTimezone(t *testing.T) {
	vaultDir := t.TempDir()
	now := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
	brainDir := resolveBrainDir(vaultDir)
	_, tzName, _ := ActiveLocation(vaultDir, now)
	activeNow := now.In(func() *time.Location { l, _, _ := ActiveLocation(vaultDir, now); return l }())

	rec := summaryCacheRecord{
		Version:              currentObsIndexVersion,
		Date:                 activeNow.Format("2006-01-02"),
		ActiveTimezone:       tzName,
		WrittenAt:            activeNow.Add(-2 * time.Hour).Format(time.RFC3339Nano),
		BrainDir:             brainDir,
		FrontDeskFileSize:    999,
		FrontDeskModTimeNano: 123,
		Summary: DashboardSummary{
			TodayUncachedTokens: 42000,
			ActiveTimezone:      tzName,
		},
	}
	p := obsSummaryCacheFilePath(vaultDir)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Strict cache rejects because WrittenAt is 2h old & FD stamp mismatches.
	if _, ok := loadSummaryCache(vaultDir, brainDir, now, 5*time.Minute); ok {
		t.Fatalf("expected strict loadSummaryCache to miss on stale record")
	}
	// Stale-while-revalidate accepts same-day/same-TZ record immediately.
	sum, ok := loadSummaryCacheStale(vaultDir, brainDir, now)
	if !ok || sum.TodayUncachedTokens != 42000 {
		t.Fatalf("expected loadSummaryCacheStale hit with 42000 tokens, got ok=%v sum=%+v", ok, sum)
	}
	// Different day must miss.
	if _, ok := loadSummaryCacheStale(vaultDir, brainDir, now.Add(24*time.Hour)); ok {
		t.Fatalf("expected loadSummaryCacheStale to miss on next day")
	}
}
