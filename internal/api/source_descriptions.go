package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	xhtml "golang.org/x/net/html"

	"github.com/nfmmu/uploader-archive/internal/gen/model"
	"github.com/nfmmu/uploader-archive/internal/hooks"
	"github.com/nfmmu/uploader-archive/internal/uploaderpage"
)

const (
	// sourceDescriptionBackfillInterval spaces uploader.jp requests out so a
	// backfill stays as polite as the node agent's own fetch pacing.
	sourceDescriptionBackfillInterval = 1500 * time.Millisecond
	sourceDescriptionBackfillTimeout  = 3 * time.Hour
	maxBackfillRecentErrors           = 10
)

var (
	errUploaderPagePasswordRequired = errors.New("パスワードが必要なページで、保存されたパスワードがありません")
	errUploaderPageNeedsManualAuth  = errors.New("追加認証（CAPTCHA等）が必要なページです")
)

const (
	backfillTargetAll          = "all"
	backfillTargetDescriptions = "descriptions"
	backfillTargetUploadedAt   = "uploaded_at"
)

// sourceDescriptionBackfillCounts is the running tally reported to the admin
// screen. "Would update" and "updated" share the same fields so a dry run reads
// the same way.
type sourceDescriptionBackfillCounts struct {
	ArtifactPages     int `json:"artifact_pages"`
	FilePages         int `json:"file_pages"`
	ArtifactsFilled   int `json:"artifacts_filled"`
	FilesFilled       int `json:"files_filled"`
	FilesDated        int `json:"files_dated"`
	SkippedPassword   int `json:"skipped_password"`
	SkippedManualAuth int `json:"skipped_manual_auth"`
	Failures          int `json:"failures"`
}

type sourceDescriptionBackfillState struct {
	Running      bool
	RunID        string
	Actor        string
	Target       string
	DryRun       bool
	Overwrite    bool
	Limit        int
	Total        int
	Processed    int
	Current      string
	StartedAt    time.Time
	FinishedAt   *time.Time
	Counts       sourceDescriptionBackfillCounts
	Error        string
	RecentErrors []string
}

// backfillSourceDescriptions starts a one-shot pass over records, re-reading
// the uploader.jp pages they came from. It fills blank descriptions by default;
// the overwrite option replaces existing ones as well.
func (s *Server) backfillSourceDescriptions(c *gin.Context) {
	var req struct {
		DryRun     bool   `json:"dry_run"`
		Overwrite  bool   `json:"overwrite"`
		Limit      int    `json:"limit" binding:"omitempty,min=0,max=10000"`
		ArtifactID string `json:"artifact_id" binding:"omitempty,uuid"`
		Target     string `json:"target" binding:"omitempty,oneof=all descriptions uploaded_at"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid backfill request"})
		return
	}
	target := req.Target
	if target == "" {
		target = backfillTargetAll
	}
	actor, ok := hooks.CurrentUser(c)
	var actorRecord *model.User
	if ok {
		actorRecord = &actor
	}
	runID, started := s.startSourceDescriptionBackfill(actor.Email, req.DryRun, req.Overwrite, req.Limit, req.ArtifactID, target)
	if !started {
		c.JSON(http.StatusAccepted, gin.H{
			"run_id": runID,
			"status": "already_running",
			"target": s.sourceDescriptionSnapshot(runID)["target"],
		})
		return
	}
	go s.executeSourceDescriptionBackfill(runID, req.DryRun, req.Overwrite, req.Limit, req.ArtifactID, target, actorRecord)
	c.JSON(http.StatusAccepted, gin.H{"run_id": runID, "status": "running"})
}

func (s *Server) sourceDescriptionBackfillStatus(c *gin.Context) {
	c.JSON(http.StatusOK, s.sourceDescriptionSnapshot(c.Query("run_id")))
}

func (s *Server) startSourceDescriptionBackfill(actor string, dryRun, overwrite bool, limit int, artifactID, target string) (string, bool) {
	s.sourceDescMu.Lock()
	defer s.sourceDescMu.Unlock()
	if s.sourceDescState.Running {
		return s.sourceDescState.RunID, false
	}
	runID := uuid.NewString()
	s.sourceDescState = sourceDescriptionBackfillState{
		Running:   true,
		RunID:     runID,
		Actor:     actor,
		Target:    target,
		DryRun:    dryRun,
		Overwrite: overwrite,
		Limit:     limit,
		StartedAt: time.Now().UTC(),
	}
	return runID, true
}

func (s *Server) updateSourceDescriptionState(runID string, fn func(*sourceDescriptionBackfillState)) {
	s.sourceDescMu.Lock()
	defer s.sourceDescMu.Unlock()
	if s.sourceDescState.RunID != runID {
		return
	}
	fn(&s.sourceDescState)
}

func (s *Server) finishSourceDescriptionBackfill(runID string, counts sourceDescriptionBackfillCounts, runErr error) {
	finished := time.Now().UTC()
	s.updateSourceDescriptionState(runID, func(st *sourceDescriptionBackfillState) {
		st.Running = false
		st.FinishedAt = &finished
		st.Current = ""
		st.Counts = counts
		if runErr != nil {
			st.Error = runErr.Error()
		}
	})
}

func (s *Server) sourceDescriptionSnapshot(runID string) gin.H {
	s.sourceDescMu.Lock()
	st := s.sourceDescState
	s.sourceDescMu.Unlock()
	if runID != "" && st.RunID != runID {
		return gin.H{"status": "unknown", "run_id": runID}
	}
	status := "idle"
	switch {
	case st.Running:
		status = "running"
	case st.RunID != "" && st.Error != "":
		status = "failed"
	case st.RunID != "":
		status = "completed"
	}
	out := gin.H{
		"status":     status,
		"run_id":     st.RunID,
		"target":     st.Target,
		"dry_run":    st.DryRun,
		"overwrite":  st.Overwrite,
		"limit":      st.Limit,
		"total":      st.Total,
		"processed":  st.Processed,
		"current":    st.Current,
		"counts":     st.Counts,
		"started_at": st.StartedAt,
	}
	if st.FinishedAt != nil {
		out["finished_at"] = st.FinishedAt
		out["elapsed_seconds"] = st.FinishedAt.Sub(st.StartedAt).Seconds()
	} else if st.Running {
		out["elapsed_seconds"] = time.Since(st.StartedAt).Seconds()
	}
	if st.Error != "" {
		out["error"] = st.Error
	}
	if len(st.RecentErrors) > 0 {
		out["recent_errors"] = append([]string(nil), st.RecentErrors...)
	}
	return out
}

// executeSourceDescriptionBackfill reads the uploader.jp pages of artifacts and
// files and writes the requested fields. By default only blank fields are
// filled; overwrite replaces descriptions that already have a value.
func (s *Server) executeSourceDescriptionBackfill(runID string, dryRun, overwrite bool, limit int, artifactID, target string, actor *model.User) {
	ctx, cancel := context.WithTimeout(context.Background(), sourceDescriptionBackfillTimeout)
	defer cancel()

	counts := sourceDescriptionBackfillCounts{}
	recordFailure := func(message string) {
		counts.Failures++
		s.updateSourceDescriptionState(runID, func(st *sourceDescriptionBackfillState) {
			if len(st.RecentErrors) < maxBackfillRecentErrors {
				st.RecentErrors = append(st.RecentErrors, message)
			}
		})
	}

	wantsDescriptions := target != backfillTargetUploadedAt
	wantsUploadedAt := target != backfillTargetDescriptions

	var artifacts []model.Artifact
	if wantsDescriptions {
		artifactQuery := s.db.WithContext(ctx).
			Where("btrim(source_url) <> ''")
		if !overwrite {
			artifactQuery = artifactQuery.Where("(description IS NULL OR btrim(description) = '')")
		}
		if artifactID != "" {
			artifactQuery = artifactQuery.Where("id = ?", artifactID)
		}
		if err := artifactQuery.Order("created_at").Find(&artifacts).Error; err != nil {
			s.finalizeSourceDescriptionBackfill(runID, counts, errors.New("対象の作品を読み込めませんでした"), dryRun, overwrite, 0, target, actor)
			return
		}
	}
	var files []model.FileObject
	fileQuery := s.db.WithContext(ctx).
		Where("source_url IS NOT NULL AND btrim(source_url) <> ''").
		Where("deleted_at IS NULL AND deletion_requested_at IS NULL")
	switch {
	case target == backfillTargetUploadedAt:
		fileQuery = fileQuery.Where("uploaded_at IS NULL")
	case overwrite:
		// Every file is re-read for its description. The upload date still only
		// fills blanks, so no additional filter is needed here.
	case target == backfillTargetDescriptions:
		fileQuery = fileQuery.Where("(description IS NULL OR btrim(description) = '')")
	default:
		fileQuery = fileQuery.Where("(description IS NULL OR btrim(description) = '' OR uploaded_at IS NULL)")
	}
	if artifactID != "" {
		fileQuery = fileQuery.Where("artifact_id = ?", artifactID)
	}
	if err := fileQuery.Order("created_at").Find(&files).Error; err != nil {
		s.finalizeSourceDescriptionBackfill(runID, counts, errors.New("対象のファイルを読み込めませんでした"), dryRun, overwrite, 0, target, actor)
		return
	}

	blankArtifacts := map[string]bool{}
	if wantsDescriptions && !overwrite {
		var err error
		blankArtifacts, err = s.blankArtifactIDs(ctx)
		if err != nil {
			s.finalizeSourceDescriptionBackfill(runID, counts, errors.New("説明が空の作品を確認できませんでした"), dryRun, overwrite, 0, target, actor)
			return
		}
	}

	total := len(artifacts) + len(files)
	if limit > 0 && total > limit {
		total = limit
	}
	s.updateSourceDescriptionState(runID, func(st *sourceDescriptionBackfillState) {
		st.Total = total
	})

	processed := 0
	for i := range artifacts {
		if limit > 0 && processed >= limit {
			break
		}
		if !s.pauseForBackfill(ctx, processed) {
			break
		}
		artifact := artifacts[i]
		processed++
		label := "作品「" + artifact.Title + "」"
		s.updateSourceDescriptionState(runID, func(st *sourceDescriptionBackfillState) {
			st.Processed = processed
			st.Current = label
		})
		password := s.artifactSourcePassword(ctx, artifact.ID)
		// Always read the uploader's own page; a stored download-page URL is
		// collapsed to the uploader root first so the download instruction is
		// never stored as the artifact description.
		artifactPageURL := uploaderArtifactSourceURL(artifact.SourceURL)
		artifactDescription, _, _, err := s.fetchUploaderDescriptions(ctx, artifactPageURL, password)
		counts.ArtifactPages++
		switch {
		case errors.Is(err, errUploaderPageNeedsManualAuth):
			counts.SkippedManualAuth++
		case errors.Is(err, errUploaderPagePasswordRequired):
			counts.SkippedPassword++
		case err != nil:
			recordFailure(label + ": " + err.Error())
		case artifactDescription != "":
			if dryRun {
				if overwrite {
					if descriptionDiffers(artifact.Description, artifactDescription) {
						counts.ArtifactsFilled++
					}
				} else if blankArtifacts[artifact.ID] {
					counts.ArtifactsFilled++
					delete(blankArtifacts, artifact.ID)
				}
			} else {
				changed, updateErr := s.saveArtifactDescription(ctx, artifact.ID, artifactDescription, overwrite)
				if updateErr != nil {
					recordFailure(label + ": 説明を保存できませんでした")
				} else if changed {
					counts.ArtifactsFilled++
					delete(blankArtifacts, artifact.ID)
				}
			}
		}
		s.reportBackfillCounts(runID, counts)
	}

	for i := range files {
		if limit > 0 && processed >= limit {
			break
		}
		if !s.pauseForBackfill(ctx, processed) {
			break
		}
		file := files[i]
		processed++
		label := "ファイル「" + file.OriginalFilename + "」"
		s.updateSourceDescriptionState(runID, func(st *sourceDescriptionBackfillState) {
			st.Processed = processed
			st.Current = label
		})
		password, passwordErr := s.decryptSourcePassword(file.SourcePasswordEncrypted)
		if passwordErr != nil {
			password = ""
		}
		if file.SourceURL == nil {
			continue
		}
		// Only the file comment is taken from a download page: its ".lead" element
		// is the "…をダウンロードします" instruction, not the uploader description.
		_, fileDescription, uploadedAt, err := s.fetchUploaderDescriptions(ctx, *file.SourceURL, password)
		counts.FilePages++
		switch {
		case errors.Is(err, errUploaderPageNeedsManualAuth):
			counts.SkippedManualAuth++
		case errors.Is(err, errUploaderPagePasswordRequired):
			counts.SkippedPassword++
		case err != nil:
			recordFailure(label + ": " + err.Error())
		default:
			if wantsDescriptions && fileDescription != "" {
				if dryRun {
					if overwrite {
						if descriptionDiffers(file.Description, fileDescription) {
							counts.FilesFilled++
						}
					} else if file.Description == nil || strings.TrimSpace(*file.Description) == "" {
						// The blank-only run cannot touch a file that already has a
						// description, so it must not be previewed as filled.
						counts.FilesFilled++
					}
				} else {
					changed, updateErr := s.saveFileDescription(ctx, file.ID, fileDescription, overwrite)
					if updateErr != nil {
						recordFailure(label + ": コメントを保存できませんでした")
					} else if changed {
						counts.FilesFilled++
					}
				}
			}
			if wantsUploadedAt && uploadedAt != nil && file.UploadedAt == nil {
				if dryRun {
					counts.FilesDated++
				} else {
					changed, updateErr := s.fillBlankFileUploadedAt(ctx, file.ID, *uploadedAt)
					if updateErr != nil {
						recordFailure(label + ": 投稿日時を保存できませんでした")
					} else if changed {
						counts.FilesDated++
					}
				}
			}
		}
		s.reportBackfillCounts(runID, counts)
	}

	s.finalizeSourceDescriptionBackfill(runID, counts, ctx.Err(), dryRun, overwrite, processed, target, actor)
}

// finalizeSourceDescriptionBackfill records the terminal state and writes the
// audit entry. Every exit path of the run goes through it so a failure while
// loading targets still leaves a trace.
func (s *Server) finalizeSourceDescriptionBackfill(runID string, counts sourceDescriptionBackfillCounts, runErr error, dryRun, overwrite bool, processed int, target string, actor *model.User) {
	if target == "" {
		target = backfillTargetAll
	}
	s.finishSourceDescriptionBackfill(runID, counts, runErr)
	result := "success"
	if runErr != nil || counts.Failures > 0 {
		result = "partial"
	}
	reason := fmt.Sprintf("target=%s dry_run=%t overwrite=%t artifacts_filled=%d files_filled=%d files_dated=%d skipped_password=%d skipped_manual_auth=%d failures=%d processed=%d",
		target, dryRun, overwrite, counts.ArtifactsFilled, counts.FilesFilled, counts.FilesDated, counts.SkippedPassword, counts.SkippedManualAuth, counts.Failures, processed)
	s.audit(nil, actor, "system", runID, "source_description.backfill", result, &reason)
	if s.logger != nil {
		s.logger.Info("source_description_backfill_finished",
			"run_id", runID, "target", target, "dry_run", dryRun, "overwrite", overwrite, "artifacts_filled", counts.ArtifactsFilled,
			"files_filled", counts.FilesFilled, "files_dated", counts.FilesDated,
			"skipped_password", counts.SkippedPassword,
			"skipped_manual_auth", counts.SkippedManualAuth, "failures", counts.Failures)
	}
}

// pauseForBackfill keeps a minimum gap between uploader.jp requests. The first
// request of a run goes out immediately.
func (s *Server) pauseForBackfill(ctx context.Context, processed int) bool {
	if processed == 0 {
		return true
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(sourceDescriptionBackfillInterval):
		return true
	}
}

func (s *Server) reportBackfillCounts(runID string, counts sourceDescriptionBackfillCounts) {
	s.updateSourceDescriptionState(runID, func(st *sourceDescriptionBackfillState) {
		st.Counts = counts
	})
}

// saveArtifactDescription writes the artifact description. An overwrite run
// also replaces an existing value, but only when the text actually differs so a
// rerun does not report every page as changed.
func (s *Server) saveArtifactDescription(ctx context.Context, id, description string, overwrite bool) (bool, error) {
	if !overwrite {
		return s.fillBlankArtifactDescription(ctx, id, description)
	}
	result := s.db.WithContext(ctx).Model(&model.Artifact{}).
		Where("id = ? AND description IS DISTINCT FROM ?", id, description).
		Update("description", description)
	return result.RowsAffected > 0, result.Error
}

// saveFileDescription is saveArtifactDescription for a file's comment.
func (s *Server) saveFileDescription(ctx context.Context, id, description string, overwrite bool) (bool, error) {
	if !overwrite {
		return s.fillBlankFileDescription(ctx, id, description)
	}
	result := s.db.WithContext(ctx).Model(&model.FileObject{}).
		Where("id = ? AND description IS DISTINCT FROM ?", id, description).
		Update("description", description)
	return result.RowsAffected > 0, result.Error
}

// descriptionDiffers reports whether writing next would change the stored text.
// It compares exactly like the overwrite update's "IS DISTINCT FROM", so a dry
// run never reports zero changes while the real run would still rewrite a value
// that differs only in whitespace.
func descriptionDiffers(current *string, next string) bool {
	if current == nil {
		return next != ""
	}
	return *current != next
}

func (s *Server) fillBlankArtifactDescription(ctx context.Context, id, description string) (bool, error) {
	result := s.db.WithContext(ctx).Model(&model.Artifact{}).
		Where("id = ? AND (description IS NULL OR btrim(description) = '')", id).
		Update("description", description)
	return result.RowsAffected > 0, result.Error
}

func (s *Server) fillBlankFileDescription(ctx context.Context, id, description string) (bool, error) {
	result := s.db.WithContext(ctx).Model(&model.FileObject{}).
		Where("id = ? AND (description IS NULL OR btrim(description) = '')", id).
		Update("description", description)
	return result.RowsAffected > 0, result.Error
}

func (s *Server) fillBlankFileUploadedAt(ctx context.Context, id string, uploadedAt time.Time) (bool, error) {
	result := s.db.WithContext(ctx).Model(&model.FileObject{}).
		Where("id = ? AND uploaded_at IS NULL", id).
		Update("uploaded_at", uploadedAt)
	return result.RowsAffected > 0, result.Error
}

// artifactSourcePassword returns the first stored password for the artifact's
// files. Listing pages are usually protected with the same password as the
// files inside them.
func (s *Server) artifactSourcePassword(ctx context.Context, artifactID string) string {
	var files []model.FileObject
	if err := s.db.WithContext(ctx).Select("source_password_encrypted").
		Where("artifact_id = ? AND source_password_encrypted IS NOT NULL", artifactID).
		Limit(5).Find(&files).Error; err != nil {
		return ""
	}
	for _, file := range files {
		if password, err := s.decryptSourcePassword(file.SourcePasswordEncrypted); err == nil && password != "" {
			return password
		}
	}
	return ""
}

// fetchUploaderDescriptions loads one uploader page and returns the uploader
// and file descriptions it contains. Passwords are only sent to the page's own
// host through the same form handling used by listing discovery.
func (s *Server) fetchUploaderDescriptions(ctx context.Context, rawURL, password string) (artifactDescription, fileDescription string, uploadedAt *time.Time, err error) {
	validated, err := validateUploaderURL(uploaderSourceURLForAccess(strings.TrimSpace(rawURL)))
	if err != nil {
		return "", "", nil, errors.New("uploader.jp の URL ではありません")
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar:     jar,
		Timeout: 20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("リダイレクトが多すぎます")
			}
			if _, err := validateUploaderURL(req.URL.String()); err != nil {
				return errors.New("許可されていないホストへリダイレクトされました")
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, validated, nil)
	if err != nil {
		return "", "", nil, errors.New("ページを取得できませんでした")
	}
	req.Header.Set("User-Agent", "uploader-jp-archive/1.0 (description backfill)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", nil, errors.New("uploader.jp に接続できませんでした")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", nil, fmt.Errorf("uploader.jp が HTTP %d を返しました", resp.StatusCode)
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(contentType, "text/html") && !strings.Contains(contentType, "application/xhtml+xml") {
		return "", "", nil, errors.New("HTML のページではありません")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUploaderHTMLBytes+1))
	if err != nil || len(body) > maxUploaderHTMLBytes {
		return "", "", nil, errors.New("ページが大きすぎるか読み込めませんでした")
	}
	pageURL := resp.Request.URL
	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil {
		return "", "", nil, errors.New("ページを解析できませんでした")
	}
	if hasPasswordInput(doc) {
		if password == "" {
			return "", "", nil, errUploaderPagePasswordRequired
		}
		// The password POST must never follow a redirect to another host, or the
		// body would be replayed there. Keep the shared client unchanged and use a
		// copy that allows same-host redirects only.
		submitClient := *client
		submitClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("リダイレクトが多すぎます")
			}
			// Each hop must pass the same allow-list rules as a normal fetch
			// (HTTPS on 443 only), and must stay on the page's host.
			if _, err := validateUploaderURL(req.URL.String()); err != nil {
				return errors.New("パスワード送信後のリダイレクト先が許可されていません")
			}
			if !strings.EqualFold(req.URL.Hostname(), pageURL.Hostname()) {
				return errors.New("パスワード送信後のリダイレクト先が元のホストではありません")
			}
			return nil
		}
		pageURL, body, err = submitUploaderListingPassword(ctx, &submitClient, pageURL, doc, password)
		if err != nil {
			return "", "", nil, err
		}
		doc, err = xhtml.Parse(bytes.NewReader(body))
		if err != nil {
			return "", "", nil, errors.New("パスワード送信後のページを解析できませんでした")
		}
		if hasPasswordInput(doc) {
			return "", "", nil, errUploaderPagePasswordRequired
		}
	}
	if hasCaptcha(doc, strings.ToLower(htmlText(doc))) {
		return "", "", nil, errUploaderPageNeedsManualAuth
	}
	artifactDescription, fileDescription = uploaderpage.ExtractDescriptions(doc, uploaderpage.IsFilePageURL(pageURL.String()))
	uploadedAt = uploaderpage.ExtractUploadedAt(doc)
	return artifactDescription, fileDescription, uploadedAt, nil
}

// blankArtifactIDs lists every artifact whose description is still empty. Dry
// runs use it to count what would be filled without writing anything.
func (s *Server) blankArtifactIDs(ctx context.Context) (map[string]bool, error) {
	var ids []string
	if err := s.db.WithContext(ctx).Model(&model.Artifact{}).
		Where("(description IS NULL OR btrim(description) = '')").
		Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	blank := make(map[string]bool, len(ids))
	for _, id := range ids {
		blank[id] = true
	}
	return blank, nil
}
