package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"

	"github.com/nfmmu/uploader-archive/internal/gen/model"
	"github.com/nfmmu/uploader-archive/internal/hooks"
)

const (
	misskeyFieldLimit     = 120
	misskeyRequestTimeout = 15 * time.Second
)

// sanitizeMisskeyField collapses whitespace and drops control characters so a
// form value cannot inject extra lines into the announcement.
func sanitizeMisskeyField(value string) string {
	value = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, value)
	return strings.Join(strings.Fields(value), " ")
}

// sanitizeMisskeyTag returns a single hashtag body. Leading # is dropped and
// internal whitespace is removed because Misskey splits hashtags on spaces.
func sanitizeMisskeyTag(value string) string {
	value = sanitizeMisskeyField(value)
	value = strings.TrimLeft(value, "#＃")
	value = strings.ReplaceAll(value, " ", "")
	return value
}

func buildMisskeyAnnouncement(distributorName, genre, uploaderName, tag, link string) string {
	tagLine := "#uploaderjp"
	if tag != "" {
		tagLine = "#" + tag + " #uploaderjp"
	}
	return fmt.Sprintf(
		"【保全決定 🎉】\n#%s さんの(%s)アップローダー「%s」を保全・ミラーリングしました！\n\n%s\n%s",
		distributorName, genre, uploaderName, tagLine, link,
	)
}

func (s *Server) artifactHasPublicFile(ctx context.Context, artifactID string) (bool, error) {
	cutoff := time.Now().UTC().Add(-2 * time.Minute)
	var exists bool
	err := s.db.WithContext(ctx).Raw(`SELECT EXISTS (
		SELECT 1 FROM file_objects f
		WHERE f.artifact_id = ?
		  AND f.deleted_at IS NULL
		  AND f.public_download_enabled = TRUE
		  AND f.redistribution_policy = 'allowed'
		  AND f.preservation_status = 'verified'
		  AND f.sha256 ~ '^[0-9a-fA-F]{64}$'
		  AND f.size_bytes >= 0
		  AND EXISTS (
			SELECT 1 FROM placements p JOIN nodes n ON n.id = p.node_id
			WHERE p.file_object_id = f.id AND p.status = 'verified'
			  AND n.status = 'online' AND n.last_seen_at >= ?
		  )
	)`, artifactID, cutoff).Scan(&exists).Error
	return exists, err
}

type misskeyNote struct {
	ID string
}

func (s *Server) createMisskeyNote(ctx context.Context, text string) (*misskeyNote, error) {
	payload, err := json.Marshal(map[string]string{
		"i":          s.cfg.MisskeyToken,
		"visibility": "public",
		"text":       text,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		s.cfg.MisskeyBaseURL+"/api/notes/create",
		bytes.NewReader(payload),
	)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: misskeyRequestTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("misskey returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var result struct {
		CreatedNote struct {
			ID string `json:"id"`
		} `json:"createdNote"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, err
	}
	if result.CreatedNote.ID == "" {
		return nil, errors.New("misskey response did not include a note id")
	}
	return &misskeyNote{ID: result.CreatedNote.ID}, nil
}

// announcePublicRequest posts a preservation announcement to Misskey for a
// request whose artifact already has at least one public file.
func (s *Server) announcePublicRequest(c *gin.Context) {
	var req struct {
		DistributorName string `json:"distributor_name" binding:"required,max=120"`
		Genre           string `json:"genre" binding:"required,max=120"`
		UploaderName    string `json:"uploader_name" binding:"required,max=200"`
		Tag             string `json:"tag" binding:"omitempty,max=80"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "配布者名・ジャンル・アップローダー名を入力してください。"})
		return
	}
	if s.cfg.MisskeyBaseURL == "" || s.cfg.MisskeyToken == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Misskey 連携が設定されていません。"})
		return
	}

	db := s.db.WithContext(c.Request.Context())
	var publicRequest model.PublicRequest
	if err := db.First(&publicRequest, "id = ?", c.Param("id")).Error; err != nil {
		notFoundOrError(c, err, "public request")
		return
	}
	if publicRequest.RequestType != "preservation" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "保全リクエスト以外は告知できません。"})
		return
	}

	artifactID := ""
	if publicRequest.ArtifactID != nil {
		artifactID = *publicRequest.ArtifactID
	} else if publicRequest.FileObjectID != nil {
		var file model.FileObject
		if err := db.Select("id", "artifact_id").First(&file, "id = ?", *publicRequest.FileObjectID).Error; err != nil {
			notFoundOrError(c, err, "linked file")
			return
		}
		artifactID = file.ArtifactID
	}
	if artifactID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "公開済みの作品が紐付いていません。"})
		return
	}
	public, err := s.artifactHasPublicFile(c.Request.Context(), artifactID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "公開状態を確認できませんでした。"})
		return
	}
	if !public {
		c.JSON(http.StatusConflict, gin.H{"error": "公開ファイルがまだ無いため告知できません。"})
		return
	}

	distributor := sanitizeMisskeyField(req.DistributorName)
	genre := sanitizeMisskeyField(req.Genre)
	uploader := sanitizeMisskeyField(req.UploaderName)
	tag := sanitizeMisskeyTag(req.Tag)
	if distributor == "" || genre == "" || uploader == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "配布者名・ジャンル・アップローダー名を入力してください。"})
		return
	}
	for _, value := range []string{distributor, genre, uploader, tag} {
		if len([]rune(value)) > misskeyFieldLimit {
			c.JSON(http.StatusBadRequest, gin.H{"error": "入力が長すぎます。"})
			return
		}
	}

	link := fmt.Sprintf(
		"%s/artifacts/%s?utm_source=misskey&utm_medium=social&utm_campaign=preservation",
		s.cfg.FrontendURL, artifactID,
	)
	text := buildMisskeyAnnouncement(distributor, genre, uploader, tag, link)
	note, err := s.createMisskeyNote(c.Request.Context(), text)
	if err != nil {
		if s.logger != nil {
			s.logger.Error("misskey_note_create_failed", "error", err, "request_id", publicRequest.ID)
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": "Misskey への投稿に失敗しました。"})
		return
	}
	noteURL := s.cfg.MisskeyBaseURL + "/notes/" + note.ID
	actor, _ := hooks.CurrentUser(c)
	s.audit(c, &actor, "public_request", publicRequest.ID, "public_request.misskey_announce", "success", nil)
	c.JSON(http.StatusOK, gin.H{"note_id": note.ID, "note_url": noteURL, "text": text})
}
