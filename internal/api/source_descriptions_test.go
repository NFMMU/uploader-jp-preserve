package api

import "testing"

func TestSourceDescriptionBackfillIsSingleFlight(t *testing.T) {
	s := &Server{}
	runID, started := s.startSourceDescriptionBackfill("admin@example.com", true, false, 10, "", backfillTargetAll)
	if !started || runID == "" {
		t.Fatalf("first start: runID=%q started=%v", runID, started)
	}
	secondRunID, secondStarted := s.startSourceDescriptionBackfill("admin@example.com", false, false, 0, "", backfillTargetUploadedAt)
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

func TestSourceDescriptionBackfillSnapshotReportsTarget(t *testing.T) {
	s := &Server{}
	runID, started := s.startSourceDescriptionBackfill("admin@example.com", true, false, 0, "", backfillTargetUploadedAt)
	if !started {
		t.Fatal("backfill did not start")
	}
	if got := s.sourceDescriptionSnapshot(runID)["target"]; got != backfillTargetUploadedAt {
		t.Fatalf("target = %v, want %s", got, backfillTargetUploadedAt)
	}
}

func TestUploaderArtifactSourceURLCollapsesDownloadPages(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"stored download path", "/blazeraptor/download/9", "/blazeraptor"},
		{"stored uploader root", "/blazeraptor", "/blazeraptor"},
		{"absolute uu download", "https://uu.getuploader.com/blazeraptor/download/9", "https://uu.getuploader.com/blazeraptor"},
		{"absolute ux download with query", "https://ux.getuploader.com/blazeraptor/download/9?step=2", "https://ux.getuploader.com/blazeraptor"},
		{"absolute uploader.jp download", "https://uploader.jp/blazeraptor/download/9", "https://uploader.jp/blazeraptor"},
		{"absolute uploader.jp download with query", "https://uploader.jp/blazeraptor/download/9?x=1", "https://uploader.jp/blazeraptor"},
		{"absolute uploader.jp uploader page is untouched", "https://uploader.jp/blazeraptor", "https://uploader.jp/blazeraptor"},
		{"other host is untouched", "https://example.com/user/download/9", "https://example.com/user/download/9"},
	}
	for _, tc := range cases {
		if got := uploaderArtifactSourceURL(tc.in); got != tc.want {
			t.Errorf("%s: uploaderArtifactSourceURL(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestSourceDescriptionBackfillSnapshotReportsResult(t *testing.T) {
	s := &Server{}
	runID, _ := s.startSourceDescriptionBackfill("admin@example.com", false, false, 0, "", backfillTargetAll)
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

func TestSourceDescriptionBackfillSnapshotReportsOverwrite(t *testing.T) {
	s := &Server{}
	runID, started := s.startSourceDescriptionBackfill("admin@example.com", false, true, 0, "", backfillTargetAll)
	if !started {
		t.Fatal("backfill did not start")
	}
	if got := s.sourceDescriptionSnapshot(runID)["overwrite"]; got != true {
		t.Fatalf("overwrite = %v, want true", got)
	}
}

func TestDescriptionDiffers(t *testing.T) {
	empty := ""
	existing := "古い説明"
	cases := []struct {
		name    string
		current *string
		next    string
		want    bool
	}{
		{"nil to text", nil, "新しい説明", true},
		{"nil to spaces", nil, "   ", true},
		{"same text", &existing, "古い説明", false},
		{"different text", &existing, "新しい説明", true},
		{"blank to text", &empty, " 新しい説明 ", true},
		// The real update compares with IS DISTINCT FROM, so whitespace counts.
		{"whitespace-only difference", &existing, "古い説明 ", true},
	}
	for _, tc := range cases {
		if got := descriptionDiffers(tc.current, tc.next); got != tc.want {
			t.Errorf("%s: descriptionDiffers(%v, %q) = %v, want %v", tc.name, tc.current, tc.next, got, tc.want)
		}
	}
}
