package api

import "testing"

func TestSourceDescriptionBackfillIsSingleFlight(t *testing.T) {
	s := &Server{}
	runID, started := s.startSourceDescriptionBackfill("admin@example.com", true, 10, "")
	if !started || runID == "" {
		t.Fatalf("first start: runID=%q started=%v", runID, started)
	}
	secondRunID, secondStarted := s.startSourceDescriptionBackfill("admin@example.com", false, 0, "")
	if secondStarted {
		t.Fatal("a second backfill started while the first is running")
	}
	if secondRunID != runID {
		t.Fatalf("second start returned run %q, want the running run %q", secondRunID, runID)
	}
	if got := s.sourceDescriptionSnapshot(runID)["status"]; got != "running" {
		t.Fatalf("status = %v, want running", got)
	}
	if got := s.sourceDescriptionSnapshot("another-run")["status"]; got != "unknown" {
		t.Fatalf("status for an unknown run = %v, want unknown", got)
	}
}

func TestSourceDescriptionBackfillSnapshotReportsResult(t *testing.T) {
	s := &Server{}
	runID, _ := s.startSourceDescriptionBackfill("admin@example.com", false, 0, "")
	s.finishSourceDescriptionBackfill(runID, sourceDescriptionBackfillCounts{ArtifactsFilled: 3, FilesFilled: 5}, nil)
	snapshot := s.sourceDescriptionSnapshot(runID)
	if got := snapshot["status"]; got != "completed" {
		t.Fatalf("status = %v, want completed", got)
	}
	counts, ok := snapshot["counts"].(sourceDescriptionBackfillCounts)
	if !ok {
		t.Fatalf("counts has type %T", snapshot["counts"])
	}
	if counts.ArtifactsFilled != 3 || counts.FilesFilled != 5 {
		t.Fatalf("counts = %+v", counts)
	}
	if _, ok := snapshot["finished_at"]; !ok {
		t.Fatal("finished_at is missing")
	}
}
