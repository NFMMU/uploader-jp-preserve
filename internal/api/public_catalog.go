package api

import (
	"database/sql"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/nfmmu/uploader-archive/internal/gen/model"
)

type publicCatalogFile struct {
	ID               string     `json:"id"`
	OriginalFilename string     `json:"original_filename"`
	SizeBytes        int64      `json:"size_bytes"`
	MediaType        *string    `json:"media_type,omitempty"`
	Description      *string    `json:"description,omitempty"`
	UploadedAt       *time.Time `json:"uploaded_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

type publicCatalogArtifact struct {
	ID          string              `json:"id"`
	Title       string              `json:"title"`
	CreatorName *string             `json:"creator_name,omitempty"`
	SourceURL   string              `json:"source_url"`
	Description *string             `json:"description,omitempty"`
	UploadedAt  *time.Time          `json:"uploaded_at,omitempty"`
	CreatedAt   time.Time           `json:"created_at"`
	Files       []publicCatalogFile `json:"files"`
}

// artifactUploadedAtExpression sorts artifacts by the earliest upload date
// recorded for any of their files, falling back to the archive creation date.
const artifactUploadedAtExpression = `COALESCE((SELECT MIN(f.uploaded_at) FROM file_objects f WHERE f.artifact_id = artifacts.id AND f.deleted_at IS NULL), artifacts.created_at)`

// publicFileSearchClause returns an optional SQL fragment and its arguments that
// filters public files by filename or comment.
func publicFileSearchClause(q string) (string, []any) {
	q = strings.TrimSpace(q)
	if q == "" {
		return "", nil
	}
	like := "%" + q + "%"
	return ` AND (f.original_filename COLLATE public."case_insensitive" LIKE ? OR COALESCE(f.description, '') COLLATE public."case_insensitive" LIKE ?)`, []any{like, like}
}

// publicArtifactUploadedAt returns the earliest upload date across all of the
// artifact's non-deleted files, or nil when no upload date is known.
func (s *Server) publicArtifactUploadedAt(c *gin.Context, artifactID string) *time.Time {
	var value sql.NullTime
	if err := s.db.WithContext(c.Request.Context()).Raw(
		`SELECT MIN(uploaded_at) FROM file_objects WHERE artifact_id = ? AND deleted_at IS NULL`,
		artifactID,
	).Scan(&value).Error; err != nil || !value.Valid {
		return nil
	}
	uploadedAt := value.Time
	return &uploadedAt
}

// listPublicArtifacts only returns artifacts that currently have at least one
// verified, explicitly-public file on a healthy node.
func (s *Server) listPublicArtifacts(c *gin.Context) {
	page, limit, isAll := pagination(c)
	if isAll {
		c.JSON(http.StatusBadRequest, gin.H{"error": "公開作品一覧の全件取得はできません。"})
		return
	}
	cutoff := time.Now().UTC().Add(-2 * time.Minute)
	query := s.db.WithContext(c.Request.Context()).Model(&model.Artifact{}).Where(`EXISTS (
		SELECT 1 FROM file_objects f
		WHERE f.artifact_id = artifacts.id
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
	)`, cutoff)
	if q := strings.TrimSpace(c.Query("q")); q != "" {
		searchTerm, hostOnly := uploaderSourceSearchTerms(q)
		pattern, sourceURLPattern := "%"+searchTerm+"%", "%"+searchTerm+"%"
		if hostOnly {
			pattern, sourceURLPattern = "%"+q+"%", "/%"
		}
		_, artifactSourceURL := uploaderArtifactSearchKeys(q)
		query = query.Where(`(
			artifacts.title COLLATE public."case_insensitive" LIKE ? OR COALESCE(artifacts.creator_name, '') COLLATE public."case_insensitive" LIKE ?
			OR COALESCE(artifacts.description, '') COLLATE public."case_insensitive" LIKE ? OR artifacts.source_url COLLATE public."case_insensitive" LIKE ?
			OR (? <> '' AND artifacts.source_url = ?)
			OR EXISTS (
				SELECT 1 FROM file_objects f
				WHERE f.artifact_id = artifacts.id AND f.original_filename COLLATE public."case_insensitive" LIKE ?
				  AND f.deleted_at IS NULL
				  AND f.public_download_enabled = TRUE AND f.redistribution_policy = 'allowed'
				  AND f.preservation_status = 'verified' AND f.sha256 ~ '^[0-9a-fA-F]{64}$'
				  AND f.size_bytes >= 0
				  AND EXISTS (
					SELECT 1 FROM placements p JOIN nodes n ON n.id = p.node_id
					WHERE p.file_object_id = f.id AND p.status = 'verified'
					  AND n.status = 'online' AND n.last_seen_at >= ?
				  )
			)
		)`, pattern, pattern, pattern, sourceURLPattern, artifactSourceURL, artifactSourceURL, pattern, cutoff)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "公開カタログを検索できませんでした。"})
		return
	}
	var order string
	switch strings.TrimSpace(c.Query("sort")) {
	case "date_asc":
		order = artifactUploadedAtExpression + " ASC, artifacts.id ASC"
	case "title_asc":
		order = "artifacts.title ASC, artifacts.id ASC"
	case "title_desc":
		order = "artifacts.title DESC, artifacts.id ASC"
	default:
		order = artifactUploadedAtExpression + " DESC, artifacts.id ASC"
	}
	var artifacts []model.Artifact
	artifactQuery := query.Order(order).Offset((page - 1) * limit).Limit(limit)
	if err := artifactQuery.Find(&artifacts).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "公開カタログを検索できませんでした。"})
		return
	}
	uploadedAtByArtifact, err := s.publicArtifactUploadedAtByID(c, artifacts)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "公開カタログを検索できませんでした。"})
		return
	}
	items := make([]publicCatalogArtifact, 0, len(artifacts))
	for _, artifact := range artifacts {
		files, err := s.publicCatalogFilesAll(c, artifact.ID, "")
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "公開ファイル一覧を取得できませんでした。"})
			return
		}
		if len(files) == 0 {
			continue
		}
		items = append(items, publicCatalogArtifact{
			ID: artifact.ID, Title: artifact.Title, CreatorName: artifact.CreatorName,
			SourceURL: uploaderSourceURLForAccess(artifact.SourceURL), Description: artifact.Description,
			UploadedAt: uploadedAtByArtifact[artifact.ID], CreatedAt: artifact.CreatedAt, Files: files,
		})
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "page": page, "limit": limit, "total": total})
}

func (s *Server) publicArtifactUploadedAtByID(c *gin.Context, artifacts []model.Artifact) (map[string]*time.Time, error) {
	result := make(map[string]*time.Time, len(artifacts))
	if len(artifacts) == 0 {
		return result, nil
	}
	ids := make([]string, 0, len(artifacts))
	for _, artifact := range artifacts {
		ids = append(ids, artifact.ID)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	var rows []struct {
		ArtifactID string     `gorm:"column:artifact_id"`
		UploadedAt *time.Time `gorm:"column:uploaded_at"`
	}
	if err := s.db.WithContext(c.Request.Context()).Raw(
		`SELECT artifact_id, MIN(uploaded_at) AS uploaded_at FROM file_objects WHERE artifact_id IN (`+placeholders+`) AND deleted_at IS NULL GROUP BY artifact_id`,
		args...,
	).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.UploadedAt != nil {
			result[row.ArtifactID] = row.UploadedAt
		}
	}
	return result, nil
}

func (s *Server) getPublicArtifact(c *gin.Context) {
	if _, err := uuid.Parse(c.Param("id")); err != nil {
		c.JSON(http.StatusNotFound, gin.H{
			"error": "public artifact not found",
		})
		return
	}

	page, limit, isAll := pagination(c)
	if !isAll {
		if page < 1 {
			page = 1
		}
		if limit < 1 {
			limit = 20
		}
		if limit > 100 {
			limit = 100
		}
	}

	var artifact model.Artifact
	if err := s.db.WithContext(c.Request.Context()).First(
		&artifact, "id = ?", c.Param("id"),
	).Error; err != nil {
		notFoundOrError(c, err, "public artifact")
		return
	}

	q := strings.TrimSpace(c.Query("q"))
	available, err := s.publicCatalogFileCount(c, artifact.ID, "")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "公開ファイル数を取得できませんでした。",
		})
		return
	}
	if available == 0 {
		c.JSON(http.StatusNotFound, gin.H{
			"error": "公開成果物が見つかりません。",
		})
		return
	}
	total := available
	if q != "" {
		total, err = s.publicCatalogFileCount(c, artifact.ID, q)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": "公開ファイル数を取得できませんでした。",
			})
			return
		}
	}
	artifact.SourceURL = uploaderSourceURLForAccess(artifact.SourceURL)

	var files []publicCatalogFile
	if isAll {
		files, err = s.publicCatalogFilesAll(c, artifact.ID, q)
	} else {
		files, err = s.publicCatalogFiles(c, artifact.ID, page, limit, q)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "公開ファイル一覧を取得できませんでした。",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"item": publicCatalogArtifact{
			ID:          artifact.ID,
			Title:       artifact.Title,
			CreatorName: artifact.CreatorName,
			SourceURL:   artifact.SourceURL,
			Description: artifact.Description,
			UploadedAt:  s.publicArtifactUploadedAt(c, artifact.ID),
			CreatedAt:   artifact.CreatedAt,
			Files:       files,
		},
		"files_page":  page,
		"files_limit": limit,
		"files_total": total,
	})
}

func (s *Server) publicCatalogFilesAll(c *gin.Context, artifactID, q string) ([]publicCatalogFile, error) {
	cutoff := time.Now().UTC().Add(-2 * time.Minute)
	fileFilter, filterArgs := publicFileSearchClause(q)
	args := append([]any{cutoff, artifactID}, filterArgs...)
	var files []model.FileObject
	err := s.db.WithContext(c.Request.Context()).Raw(`
		SELECT DISTINCT f.*
		FROM file_objects f
		JOIN placements p ON p.file_object_id = f.id AND p.status = 'verified'
		JOIN nodes n ON n.id = p.node_id AND n.status = 'online' AND n.last_seen_at >= ?
		WHERE f.artifact_id = ?
		  AND f.deleted_at IS NULL
		  AND f.public_download_enabled = TRUE
		  AND f.redistribution_policy = 'allowed'
		  AND f.preservation_status = 'verified'
		  AND f.sha256 ~ '^[0-9a-fA-F]{64}$'
		  AND f.size_bytes >= 0`+fileFilter+`
		ORDER BY f.created_at DESC`, args...).Scan(&files).Error
	if err != nil {
		return nil, err
	}
	result := make([]publicCatalogFile, 0, len(files))
	for _, file := range files {
		result = append(result, publicCatalogFile{
			ID: file.ID, OriginalFilename: file.OriginalFilename,
			SizeBytes: file.SizeBytes, MediaType: file.MediaType, Description: file.Description,
			UploadedAt: file.UploadedAt, CreatedAt: file.CreatedAt,
		})
	}
	return result, nil
}

func (s *Server) publicCatalogFiles(
	c *gin.Context,
	artifactID string,
	page int,
	limit int,
	q string,
) ([]publicCatalogFile, error) {
	cutoff := time.Now().UTC().Add(-2 * time.Minute)
	fileFilter, filterArgs := publicFileSearchClause(q)
	args := append([]any{cutoff, artifactID}, filterArgs...)
	args = append(args, (page-1)*limit, limit)

	var files []model.FileObject
	err := s.db.WithContext(c.Request.Context()).Raw(`
		SELECT DISTINCT f.*
		FROM file_objects f
		JOIN placements p ON p.file_object_id = f.id AND p.status = 'verified'
		JOIN nodes n ON n.id = p.node_id AND n.status = 'online' AND n.last_seen_at >= ?
		WHERE f.artifact_id = ?
		  AND f.deleted_at IS NULL
		  AND f.public_download_enabled = TRUE
		  AND f.redistribution_policy = 'allowed'
		  AND f.preservation_status = 'verified'
		  AND f.sha256 ~ '^[0-9a-fA-F]{64}$'
		  AND f.size_bytes >= 0`+fileFilter+`
		ORDER BY f.created_at DESC, f.id ASC
		OFFSET ? LIMIT ?`, args...).Scan(&files).Error
	if err != nil {
		return nil, err
	}

	result := make([]publicCatalogFile, 0, len(files))
	for _, file := range files {
		result = append(result, publicCatalogFile{
			ID:               file.ID,
			OriginalFilename: file.OriginalFilename,
			SizeBytes:        file.SizeBytes,
			MediaType:        file.MediaType,
			Description:      file.Description,
			UploadedAt:       file.UploadedAt,
			CreatedAt:        file.CreatedAt,
		})
	}

	return result, nil
}

func (s *Server) publicCatalogFileCount(
	c *gin.Context,
	artifactID string,
	q string,
) (int64, error) {
	cutoff := time.Now().UTC().Add(-2 * time.Minute)
	fileFilter, filterArgs := publicFileSearchClause(q)
	args := append([]any{cutoff, artifactID}, filterArgs...)

	var total int64
	err := s.db.WithContext(c.Request.Context()).Raw(`
		SELECT COUNT(DISTINCT f.id)
		FROM file_objects f
		JOIN placements p ON p.file_object_id = f.id AND p.status = 'verified'
		JOIN nodes n ON n.id = p.node_id AND n.status = 'online' AND n.last_seen_at >= ?
		WHERE f.artifact_id = ?
		  AND f.deleted_at IS NULL
		  AND f.public_download_enabled = TRUE
		  AND f.redistribution_policy = 'allowed'
		  AND f.preservation_status = 'verified'
		  AND f.sha256 ~ '^[0-9a-fA-F]{64}$'
		  AND f.size_bytes >= 0`+fileFilter, args...,
	).Scan(&total).Error

	return total, err
}

type publicFileDetail struct {
	ID               string     `json:"id"`
	ArtifactID       string     `json:"artifact_id"`
	ArtifactTitle    string     `json:"artifact_title"`
	OriginalFilename string     `json:"original_filename"`
	SizeBytes        int64      `json:"size_bytes"`
	MediaType        *string    `json:"media_type,omitempty"`
	Description      *string    `json:"description,omitempty"`
	UploadedAt       *time.Time `json:"uploaded_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

// getPublicFile returns metadata only for a file that is currently eligible for public distribution.
func (s *Server) getPublicFile(c *gin.Context) {
	id := c.Param("id")
	if _, err := uuid.Parse(id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "public file not found"})
		return
	}
	cutoff := time.Now().UTC().Add(-2 * time.Minute)
	var item publicFileDetail
	err := s.db.WithContext(c.Request.Context()).Raw(`
		SELECT DISTINCT f.id, f.artifact_id, a.title AS artifact_title, f.original_filename,
			f.size_bytes, f.media_type, f.description, f.uploaded_at, f.created_at
		FROM file_objects f
		JOIN artifacts a ON a.id = f.artifact_id
		JOIN placements p ON p.file_object_id = f.id AND p.status = 'verified'
		JOIN nodes n ON n.id = p.node_id AND n.status = 'online' AND n.last_seen_at >= ?
		WHERE f.id = ? AND f.deleted_at IS NULL AND f.public_download_enabled = TRUE
			AND f.redistribution_policy = 'allowed' AND f.preservation_status = 'verified'
			AND f.sha256 ~ '^[0-9a-fA-F]{64}$' AND f.size_bytes >= 0
		LIMIT 1`, cutoff, id).Scan(&item).Error
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load public file"})
		return
	}
	if item.ID == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "public file not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"item": item})
}
