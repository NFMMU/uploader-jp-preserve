package api

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/nfmmu/uploader-archive/internal/gen/model"
	"github.com/nfmmu/uploader-archive/internal/hooks"
)

var (
	requestTypes    = map[string]bool{"takedown": true, "deletion": true, "external_publication": true, "preservation": true, "redistribution_assistance": true, "publisher_assistance": true}
	requestStatuses = map[string]bool{"pending": true, "in_review": true, "accepted": true, "rejected": true, "closed": true}
)

func (s *Server) submitPublicRequest(c *gin.Context) {
	var req struct {
		RequestType    string  `json:"request_type" binding:"required"`
		TurnstileToken string  `json:"turnstile_token"`
		ArtifactID     *string `json:"artifact_id" binding:"omitempty,uuid"`
		FileObjectID   *string `json:"file_object_id" binding:"omitempty,uuid"`
		Title          *string `json:"title" binding:"omitempty,max=500"`
		CreatorName    *string `json:"creator_name" binding:"omitempty,max=255"`
		SourceURL      *string `json:"source_url" binding:"omitempty,max=4096"`
		SourcePassword string  `json:"source_password" binding:"omitempty,max=1024"`
		SubmitterName  *string `json:"submitter_name" binding:"omitempty,max=255"`
		Contact        *string `json:"contact" binding:"omitempty,max=500"`
		Details        string  `json:"details" binding:"required,max=10000"`
		ExternalURL    *string `json:"external_url" binding:"omitempty,max=4096"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !requestTypes[req.RequestType] || req.RequestType == "redistribution_assistance" || req.RequestType == "publisher_assistance" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "申請種類と申請内容を正しく入力してください。"})
		return
	}
	if !s.verifyTurnstile(c, req.TurnstileToken) {
		return
	}
	if req.RequestType == "preservation" {
		if req.SourceURL == nil || strings.TrimSpace(*req.SourceURL) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "保存申請ではアップロード元URLが必要です。"})
			return
		}
		validated, err := uploaderSourceURLForStorage(*req.SourceURL)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "アップロード元URLは、uploader.jpまたはgetuploader.comのHTTPS URLを指定してください。"})
			return
		}
		req.SourceURL = &validated
		if err := s.checkRightsHolderNG(c, *req.SourceURL); err != nil {
			return
		}
		if req.Title == nil || strings.TrimSpace(*req.Title) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "保存申請ではタイトルを入力してください。"})
			return
		}
	}
	var encryptedSourcePassword *string
	if req.SourcePassword != "" {
		if req.RequestType != "preservation" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "ソースパスワードは保存申請でのみ指定できます。"})
			return
		}
		var err error
		encryptedSourcePassword, err = s.encryptSourcePassword(req.SourcePassword)
		if err != nil {
			if s.logger != nil {
				s.logger.Error("public_request_source_password_encryption_failed", "error", err)
			}
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "ソースパスワードを暗号化できませんでした。しばらく待ってから再度お試しください。"})
			return
		}
	}
	if req.RequestType == "external_publication" {
		if req.ExternalURL == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "外部公開申請では公開先URLを入力してください。"})
			return
		}
		validated, err := validateHTTPURL(*req.ExternalURL)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "公開先URLは有効なhttpまたはhttpsのURLを指定してください。"})
			return
		}
		req.ExternalURL = &validated
	}
	if req.ArtifactID != nil {
		var count int64
		if err := s.db.WithContext(c.Request.Context()).Model(&model.Artifact{}).Where("id = ?", *req.ArtifactID).Count(&count).Error; err != nil || count == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "指定された成果物が存在しません。"})
			return
		}
	}
	if req.FileObjectID != nil {
		var count int64
		if err := s.db.WithContext(c.Request.Context()).Model(&model.FileObject{}).Where("id = ?", *req.FileObjectID).Count(&count).Error; err != nil || count == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "指定されたファイルが存在しません。"})
			return
		}
	}
	request := model.PublicRequest{
		RequestType: req.RequestType, Status: "pending", ArtifactID: req.ArtifactID, FileObjectID: req.FileObjectID,
		Title: trimOptional(req.Title), CreatorName: trimOptional(req.CreatorName), SourceURL: trimOptional(req.SourceURL),
		SubmitterName: trimOptional(req.SubmitterName), Contact: trimOptional(req.Contact), Details: strings.TrimSpace(req.Details), ExternalURL: trimOptional(req.ExternalURL), SourcePasswordEncrypted: encryptedSourcePassword,
	}
	if req.RequestType == "preservation" && req.SourceURL != nil {
		var existingFile model.FileObject
		if err := s.db.WithContext(c.Request.Context()).Where("split_part(trim(source_url), '#', 1) = ? AND deleted_at IS NULL", *req.SourceURL).First(&existingFile).Error; err == nil {
			c.JSON(http.StatusOK, gin.H{"duplicate": true, "file_object_id": existingFile.ID, "message": "このURLはすでにカタログに登録されているため、重複申請を破棄しました。"})
			return
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "アップロード元URLの確認に失敗しました。"})
			return
		}
		var existingRequest model.PublicRequest
		if err := s.db.WithContext(c.Request.Context()).Where("request_type = 'preservation' AND split_part(trim(source_url), '#', 1) = ?", *req.SourceURL).Order("created_at ASC").First(&existingRequest).Error; err == nil {
			c.JSON(http.StatusOK, gin.H{"duplicate": true, "request_id": existingRequest.ID, "message": "同じURLの保全リクエストがすでに存在するため、重複リクエストを破棄しました。"})
			return
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "既存の保存申請の確認に失敗しました。"})
			return
		}
	}

	if err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if request.RequestType == "preservation" && request.SourceURL != nil {
			rootURL := uploaderArtifactSourceURL(*request.SourceURL)
			if err := lockUploaderArtifactRoots(tx, rootURL); err != nil {
				return err
			}
			if request.FileObjectID != nil && request.ArtifactID == nil {
				var file model.FileObject
				if err := tx.Select("id", "artifact_id").First(&file, "id = ?", *request.FileObjectID).Error; err != nil {
					return err
				}
				request.ArtifactID = &file.ArtifactID
			}
			if request.ArtifactID == nil && strings.HasPrefix(rootURL, "/") {
				var artifact model.Artifact
				if err := tx.Where("source_url = ?", rootURL).Order("created_at ASC").First(&artifact).Error; err == nil {
					request.ArtifactID = &artifact.ID
				} else if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
			}
		}
		if err := tx.Create(&request).Error; err != nil {
			return err
		}
		if request.RequestType == "preservation" && request.SourceURL != nil {
			result := tx.Exec(`INSERT INTO source_url_registry (normalized_url, source_url, origin, public_request_id, created_at, updated_at)
				VALUES (?, ?, 'public_request', ?, now(), now()) ON CONFLICT (normalized_url) DO NOTHING`, *request.SourceURL, *request.SourceURL, request.ID)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return errDuplicateSourceURL
			}
		}
		return nil
	}); err != nil {
		if errors.Is(err, errDuplicateSourceURL) {
			var existing struct {
				PublicRequestID *string `gorm:"column:public_request_id"`
			}
			_ = s.db.WithContext(c.Request.Context()).Table("source_url_registry").Select("public_request_id").Where("normalized_url = ?", *request.SourceURL).Scan(&existing).Error
			c.JSON(http.StatusOK, gin.H{"duplicate": true, "request_id": existing.PublicRequestID, "message": "同じURLの申請・収集リクエストがすでに存在するため、重複リクエストを破棄しました。"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "申請を送信できませんでした。しばらく待ってから再度お試しください。"})
		return
	}
	s.audit(c, nil, "public_request", request.ID, "public_request.submit", "success", nil)
	// DuckDuckGo discoveries are inserted by the collector directly and do not pass
	// through this public submission handler, so only human-submitted requests reach here.
	if request.RequestType == "preservation" || request.RequestType == "deletion" || request.RequestType == "external_publication" || request.RequestType == "redistribution_assistance" || request.RequestType == "publisher_assistance" {
		typeLabel := map[string]string{"preservation": "保全リクエスト", "deletion": "削除リクエスト", "external_publication": "移設先情報", "redistribution_assistance": "手元のファイルの再配布相談", "publisher_assistance": "配布元からの配布代行相談"}[request.RequestType]
		subjectTitle := typeLabel
		if request.Title != nil && strings.TrimSpace(*request.Title) != "" {
			subjectTitle += ": " + strings.TrimSpace(*request.Title)
		}
		contactName := "申請者"
		if request.SubmitterName != nil {
			contactName = *request.SubmitterName
		}
		sourceURLForConversation := valueOrEmpty(request.SourceURL)
		if request.SourceURL != nil {
			sourceURLForConversation = uploaderSourceURLForAccess(*request.SourceURL)
		}
		content := fmt.Sprintf("申請種別: %s\n申請ID: %s\n連絡先: %s\n対象URL: %s\n移設先URL: %s\n権利者への連絡先: %s\n添付ファイル: %s\n\n申請内容:\n%s", typeLabel, contactName, valueOrEmpty(request.Contact), sourceURLForConversation, valueOrEmpty(request.ExternalURL), valueOrEmpty(request.RightsHolderContact), valueOrEmpty(request.IntakeFileName), request.Details)
		conversation_id := s.createLibreDeskConversation("public_request", request.ID, subjectTitle, contactName, valueOrEmpty(request.Contact), content)
		if conversation_id != "" {
			url := "https://uploaderjp.udonya.moe/admin/requests/" + request.ID
			way := "臨機応変に"
			switch req.RequestType {
			case "preservation":
				way = "1. 上記URLから内容を確認\n2. ファイルの保全処理を開始\n3. 実際のファイルを確認するなどして権利者と規約を確認\n4. 再配布不可の場合は権利者のSNSを確認\n5. 権利者のSNS上に告知がないようであれば権利者に連絡(新規会話をlibredeskで作成)\n6. 申請者に結果報告"
			case "deletion":
				way = "1. 非公開処理を進める\n2. お詫び文をctrl+m→削除申請対応から挿入後、必要事項を穴埋めして送信する"
			case "external_publication":
				way = "1. リダイレクトリンクを掲載する\n2. ありがとう文をctrl+m→移設申請対応から挿入後、必要事項を穴埋めして送信する"
			case "publisher_assistance":
				way = "1. ctrl+m→配布代行相談を送付する\n2. アサインを谷豊に設定する"
			}
			s.addLibreDeskPrivateNote(conversation_id, "申請URL: ["+url+"]("+url+")\n\n**対応手順**\n"+way+"\n\n**メール送信時の注意**\n1. 必ずctrl+m→挨拶を挿入すること\n2. 相手によってはテンプレートを改変して適切な文章にすること\n3. テンプレートの未入力部分がないかを必ず確認すること")
		}
	}
	c.JSON(http.StatusCreated, gin.H{"id": request.ID, "request_type": request.RequestType, "status": request.Status, "created_at": request.CreatedAt})
}

type publicRequestListItem struct {
	model.PublicRequest
	HasSourcePassword   bool   `json:"has_source_password"`
	AuthorAssigned      bool   `json:"author_assigned"`
	HasPublicFiles      bool   `json:"has_public_files"`
	LinkedFileName      string `json:"linked_file_name,omitempty"`
	LinkedArtifactTitle string `json:"linked_artifact_title,omitempty"`
}

func (s *Server) listPublicRequests(c *gin.Context) {
	page, limit, isAll := pagination(c)
	query := s.db.WithContext(c.Request.Context()).Model(&model.PublicRequest{})
	if status := c.Query("status"); status != "" {
		if !requestStatuses[status] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status"})
			return
		}
		query = query.Where("status = ?", status)
	}
	if requestType := c.Query("request_type"); requestType != "" {
		if !requestTypes[requestType] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request_type"})
			return
		}
		query = query.Where("request_type = ?", requestType)
	}
	if search := strings.TrimSpace(c.Query("q")); search != "" {
		if len([]rune(search)) > 200 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "q must be at most 200 characters"})
			return
		}
		searchTerm, hostOnly := uploaderSourceSearchTerms(search)
		requestSourceURL, _ := uploaderArtifactSearchKeys(search)
		sourceURLMatch := gorm.Expr(`(strpos(COALESCE(public_requests.source_url, '') COLLATE public."case_insensitive", ?) > 0 OR
			(? <> '' AND public_requests.source_url COLLATE public."case_insensitive" = ?))`, searchTerm, requestSourceURL, requestSourceURL)
		if hostOnly {
			searchTerm = search
			sourceURLMatch = gorm.Expr("public_requests.source_url LIKE '/%'")
		}
		query = query.Where(`(
			strpos(COALESCE(public_requests.title, '') COLLATE public."case_insensitive", ?) > 0 OR
			strpos(COALESCE(public_requests.creator_name, '') COLLATE public."case_insensitive", ?) > 0 OR
			strpos(COALESCE(public_requests.submitter_name, '') COLLATE public."case_insensitive", ?) > 0 OR
			strpos(COALESCE(public_requests.contact, '') COLLATE public."case_insensitive", ?) > 0 OR
			strpos(COALESCE(public_requests.details, '') COLLATE public."case_insensitive", ?) > 0 OR
			? OR
			strpos(COALESCE(public_requests.external_url, '') COLLATE public."case_insensitive", ?) > 0 OR
			EXISTS (
				SELECT 1 FROM file_objects f
				WHERE f.id = public_requests.file_object_id
				AND strpos(f.original_filename COLLATE public."case_insensitive", ?) > 0
			) OR
			EXISTS (
				SELECT 1 FROM artifacts a
				LEFT JOIN file_objects f ON f.id = public_requests.file_object_id
				WHERE a.id = COALESCE(public_requests.artifact_id, f.artifact_id)
				AND a.deleted_at IS NULL
				AND strpos(a.title COLLATE public."case_insensitive", ?) > 0
			)
		)`, searchTerm, searchTerm, searchTerm, searchTerm, searchTerm, sourceURLMatch, searchTerm, searchTerm, searchTerm)
	}
	createdAtOrder := c.Query("sort")
	order := "CASE WHEN public_requests.status = 'pending' THEN 0 WHEN public_requests.status = 'in_review' THEN 1 ELSE 2 END, public_requests.created_at ASC, public_requests.id ASC"
	if createdAtOrder != "" {
		if createdAtOrder != "asc" && createdAtOrder != "desc" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "sort must be asc or desc"})
			return
		}
		order = "public_requests.created_at DESC, public_requests.id DESC"
		if createdAtOrder == "asc" {
			order = "public_requests.created_at ASC, public_requests.id ASC"
		}
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not count requests"})
		return
	}

	if isAll {
		var rows []struct {
			Item             publicRequestListItem `gorm:"embedded"`
			LinkedArtifactID *string
		}
		if err := query.Select(`public_requests.*, f.original_filename AS linked_file_name,
			a.title AS linked_artifact_title, COALESCE(public_requests.artifact_id, f.artifact_id) AS linked_artifact_id`).
			Joins("LEFT JOIN file_objects f ON f.id = public_requests.file_object_id").
			Joins("LEFT JOIN artifacts a ON a.id = COALESCE(public_requests.artifact_id, f.artifact_id) AND a.deleted_at IS NULL").
			Order(order).
			Scan(&rows).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not list requests"})
			return
		}
		items := make([]publicRequestListItem, 0, len(rows))
		for _, row := range rows {
			item := row.Item
			if item.SourceURL != nil {
				item.SourceURL = new(uploaderSourceURLForAccess(*item.SourceURL))
			}
			item.ArtifactID = row.LinkedArtifactID
			item.HasSourcePassword = item.SourcePasswordEncrypted != nil && *item.SourcePasswordEncrypted != ""
			items = append(items, item)
		}
		c.JSON(http.StatusOK, gin.H{"items": items, "page": page, "limit": limit, "total": total})
		return
	}

	var requests []model.PublicRequest
	requestQuery := query.Order(order).Offset((page - 1) * limit).Limit(limit)
	if err := requestQuery.Find(&requests).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not list requests"})
		return
	}

	items := make([]publicRequestListItem, 0, len(requests))
	for _, request := range requests {
		if request.SourceURL != nil {
			request.SourceURL = new(uploaderSourceURLForAccess(*request.SourceURL))
		}
		item := publicRequestListItem{PublicRequest: request, HasSourcePassword: request.SourcePasswordEncrypted != nil && *request.SourcePasswordEncrypted != ""}
		artifactID := request.ArtifactID
		if request.FileObjectID != nil {
			var file model.FileObject
			if err := s.db.WithContext(c.Request.Context()).First(&file, "id = ?", *request.FileObjectID).Error; err == nil {
				item.LinkedFileName = file.OriginalFilename
				if artifactID == nil {
					artifactID = &file.ArtifactID
					item.ArtifactID = artifactID
				}
			}
		}
		if artifactID != nil {
			var artifact model.Artifact
			if err := s.db.WithContext(c.Request.Context()).First(&artifact, "id = ?", *artifactID).Error; err == nil {
				item.LinkedArtifactTitle = artifact.Title
			}
		}
		items = append(items, item)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "page": page, "limit": limit, "total": total})
}

func (s *Server) getPublicRequest(c *gin.Context) {
	var request model.PublicRequest

	db := s.db.WithContext(c.Request.Context())
	if err := db.First(&request, "id = ?", c.Param("id")).Error; err != nil {
		notFoundOrError(c, err, "public request")
		return
	}

	if request.SourceURL != nil {
		request.SourceURL = new(uploaderSourceURLForAccess(*request.SourceURL))
	}
	item := publicRequestListItem{
		PublicRequest: request,
		HasSourcePassword: request.SourcePasswordEncrypted != nil &&
			*request.SourcePasswordEncrypted != "",
	}

	artifactID := request.ArtifactID

	if request.FileObjectID != nil {
		var file model.FileObject
		if err := db.First(&file, "id = ?", *request.FileObjectID).Error; err == nil {
			item.LinkedFileName = file.OriginalFilename
			if artifactID == nil {
				artifactID = &file.ArtifactID
				item.ArtifactID = artifactID
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": "could not load linked file",
			})
			return
		}
	}

	if request.RequestType == "preservation" {
		if err := db.Model(&model.AuditLog{}).
			Where(
				"target_type = ? AND target_id = ? AND action = ? AND result = ?",
				"public_request",
				request.ID,
				"public_request.author_assigned",
				"success",
			).
			Select("count(*) > 0").
			Scan(&item.AuthorAssigned).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load author assignment state"})
			return
		}
	}

	if artifactID != nil {
		var artifact model.Artifact
		if err := db.First(&artifact, "id = ?", *artifactID).Error; err == nil {
			item.LinkedArtifactTitle = artifact.Title
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": "could not load linked artifact",
			})
			return
		}
		hasPublic, err := s.artifactHasPublicFile(c.Request.Context(), *artifactID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": "could not check public files",
			})
			return
		}
		item.HasPublicFiles = hasPublic
	}

	c.JSON(http.StatusOK, gin.H{"item": item})
}

// checkRightsHolderNG rejects a preservation request when the upload root
// artifact of the source URL is already marked as rights-holder NG.
// 重複リクエストと同じくHTTP 200で返却し、フロントエンドは別メッセージを表示する。
func (s *Server) checkRightsHolderNG(c *gin.Context, sourceURL string) error {
	rootURL := uploaderArtifactSourceURL(sourceURL)
	if !strings.HasPrefix(rootURL, "/") {
		return nil
	}
	var artifact model.Artifact
	if err := s.db.WithContext(c.Request.Context()).
		Where("source_url = ? AND deleted_at IS NULL AND rights_holder_ng = ?", rootURL, true).
		First(&artifact).Error; err == nil {
		c.JSON(http.StatusOK, gin.H{
			"rights_holder_ng": true,
			"message":          "このURLの権利者NG（権利者からの保全お断り）が登録されているため、リクエストを受け付けられません。",
		})
		return errAbortRightsHolderNG
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "権利者NG状態の確認に失敗しました。"})
		return err
	}
	return nil
}

var errAbortRightsHolderNG = errors.New("rights holder NG")

func sameOptionalRequestTarget(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func shouldRejectRequestTargetChange(status string, priorAssignments int64, targetsChanged bool) bool {
	return targetsChanged && (status == "accepted" || priorAssignments > 0)
}

func limitAuthorDisplayName(value string) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > 120 {
		return string(runes[:120])
	}
	return value
}

func (s *Server) listAuthors(c *gin.Context) {
	const pageSize = 100
	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil || page < 1 || page > 100000 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "page must be a positive integer"})
		return
	}

	var users []model.User
	query := s.db.WithContext(c.Request.Context()).
		Model(&model.User{}).
		Select("id", "email", "display_name").
		Where("role = ? AND disabled_at IS NULL", "author")
	var total int64
	if err := query.Count(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not count authors"})
		return
	}
	if err := query.
		Order("display_name ASC, email ASC, id ASC").
		Limit(pageSize).
		Offset((page - 1) * pageSize).
		Find(&users).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not list authors"})
		return
	}

	type authorView struct {
		ID          string `json:"id"`
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
	}
	items := make([]authorView, 0, len(users))
	for _, user := range users {
		items = append(items, authorView{ID: user.ID, Email: user.Email, DisplayName: user.DisplayName})
	}
	c.JSON(http.StatusOK, gin.H{
		"items":     items,
		"page":      page,
		"page_size": pageSize,
		"total":     total,
		"has_more":  int64(page*pageSize) < total,
	})
}

func (s *Server) patchPublicRequest(c *gin.Context) {
	var req struct {
		Status       *string `json:"status" binding:"omitempty"`
		Title        *string `json:"title" binding:"omitempty,max=500"`
		CreatorName  *string `json:"creator_name" binding:"omitempty,max=255"`
		SourceURL    *string `json:"source_url"`
		Contact      *string `json:"contact" binding:"omitempty,max=500"`
		Details      *string `json:"details" binding:"omitempty,min=1"`
		ExternalURL  *string `json:"external_url"`
		Reason       string  `json:"reason" binding:"required,min=3,max=2000"`
		ArtifactID   *string `json:"artifact_id" binding:"omitempty,uuid"`
		FileObjectID *string `json:"file_object_id" binding:"omitempty,uuid"`
		AuthorMode   string  `json:"author_mode"`
		AuthorUserID string  `json:"author_user_id"`
		AuthorEmail  string  `json:"author_email"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "data is invalid",
		})
		return
	}

	if req.Status != nil &&
		(!requestStatuses[*req.Status] || *req.Status == "pending") {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "status is invalid",
		})
		return
	}

	actor, _ := hooks.CurrentUser(c)

	// These errors distinguish validation failures from database failures.
	var (
		errInvalidArtifact = errors.New("artifact_id does not exist")
		errInvalidFile     = errors.New(
			"file_object_id does not exist or does not belong to artifact_id",
		)
		errAcceptedTargetsImmutable = errors.New(
			"cannot change targets of an accepted request",
		)
		errDeletionTargetRequired = errors.New(
			"a deletion request must be linked to a file or artifact before acceptance",
		)
		errAdminRequired = errors.New(
			"administrator role is required to approve deletion requests",
		)
		errRequestConflict = errors.New(
			"public request was concurrently modified",
		)
		errSourceUrlConflict = errors.New(
			"source url conflict",
		)
		errUrlValidationFailed = errors.New(
			"provided url is invalid",
		)
	)

	db := s.db.WithContext(c.Request.Context())

	var publicRequest model.PublicRequest

	now := time.Now().UTC()
	var intakeFilePathToRemove string
	var generatedAuthorPassword string
	var assignedAuthorID string
	var assignedArtifactID string
	var responseArtifactID *string

	var artifactTargetRecomputed bool
	err := db.Transaction(func(tx *gorm.DB) error {
		// Read the current source before locking the request. Artifact operations
		// acquire the uploader lock first and then update requests, so keep the
		// same lock order here to avoid deadlocks.
		var preflight model.PublicRequest
		if err := tx.Select("id", "request_type", "source_url").First(&preflight, "id = ?", c.Param("id")).Error; err != nil {
			return err
		}
		if preflight.RequestType == "preservation" {
			if req.SourceURL != nil {
				normalized, err := uploaderSourceURLForStorage(*req.SourceURL)
				if err != nil {
					return errUrlValidationFailed
				}
				req.SourceURL = &normalized
			}
			var oldSourceURL, newSourceURL string
			if preflight.SourceURL != nil {
				oldSourceURL = *preflight.SourceURL
			}
			if req.SourceURL != nil {
				newSourceURL = *req.SourceURL
			} else {
				newSourceURL = oldSourceURL
			}
			if err := lockUploaderArtifactRoots(tx, oldSourceURL, newSourceURL); err != nil {
				return err
			}
		}

		// Lock the request row after the uploader-key locks.
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&publicRequest, "id = ?", c.Param("id")).Error; err != nil {
			return err
		}
		if !sameOptionalRequestTarget(preflight.SourceURL, publicRequest.SourceURL) {
			return errRequestConflict
		}

		// Remember the status observed under the row lock.
		originalStatus := publicRequest.Status

		// Once a preservation request has been assigned to an author, its
		// artifact/file target is immutable even if the request is reopened.
		var priorAssignmentCount int64
		if publicRequest.RequestType == "preservation" {
			if err := tx.Model(&model.AuditLog{}).
				Where(
					"target_type = ? AND target_id = ? AND action = ? AND result = ?",
					"public_request",
					publicRequest.ID,
					"public_request.author_assigned",
					"success",
				).
				Count(&priorAssignmentCount).Error; err != nil {
				return err
			}
		}

		sourceURLChanged := false
		sourceUploaderChanged := false
		if publicRequest.RequestType == "preservation" && req.SourceURL != nil {
			sourceURLChanged = !sameOptionalRequestTarget(req.SourceURL, publicRequest.SourceURL)
			if sourceURLChanged {
				oldRoot := ""
				if publicRequest.SourceURL != nil {
					oldRoot = uploaderArtifactSourceURL(*publicRequest.SourceURL)
				}
				newRoot := uploaderArtifactSourceURL(*req.SourceURL)
				sourceUploaderChanged = oldRoot != newRoot
			}
		}
		targetsChanged := (req.ArtifactID != nil && !sameOptionalRequestTarget(req.ArtifactID, publicRequest.ArtifactID)) ||
			(req.FileObjectID != nil && !sameOptionalRequestTarget(req.FileObjectID, publicRequest.FileObjectID)) ||
			sourceUploaderChanged
		if shouldRejectRequestTargetChange(originalStatus, priorAssignmentCount, targetsChanged) {
			return errAcceptedTargetsImmutable
		}

		// Resolve the effective targets from the locked database state
		// and the requested changes.
		targetArtifactID := publicRequest.ArtifactID
		if req.ArtifactID != nil {
			targetArtifactID = req.ArtifactID
		}

		targetFileID := publicRequest.FileObjectID
		if req.FileObjectID != nil {
			targetFileID = req.FileObjectID
		}
		if sourceUploaderChanged && req.ArtifactID == nil && req.SourceURL != nil {
			newRoot := uploaderArtifactSourceURL(*req.SourceURL)
			targetArtifactID = nil
			artifactTargetRecomputed = true
			if targetFileID == nil && strings.HasPrefix(newRoot, "/") {
				var existingArtifact model.Artifact
				if err := tx.Where("source_url = ?", newRoot).Order("created_at ASC").First(&existingArtifact).Error; err == nil {
					targetArtifactID = &existingArtifact.ID
				} else if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
			}
		}

		// Validate a newly supplied artifact ID and ensure it belongs to the new uploader.
		if req.ArtifactID != nil && sourceUploaderChanged && req.SourceURL != nil {
			var selectedArtifact model.Artifact
			if err := tx.Select("id", "source_url").First(&selectedArtifact, "id = ?", *req.ArtifactID).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return errInvalidArtifact
				}
				return err
			}
			if uploaderArtifactSourceURL(selectedArtifact.SourceURL) != uploaderArtifactSourceURL(*req.SourceURL) {
				return errInvalidArtifact
			}
		}

		// Validate a newly supplied artifact ID.
		if req.ArtifactID != nil {
			var count int64

			if err := tx.Model(&model.Artifact{}).
				Where("id = ?", *req.ArtifactID).
				Count(&count).Error; err != nil {
				return err
			}

			if count == 0 {
				return errInvalidArtifact
			}
		}

		// Validate the effective file target whenever either target
		// is being changed. This prevents retaining a file that belongs
		// to a different artifact after changing artifact_id.
		if (req.FileObjectID != nil || req.ArtifactID != nil || sourceUploaderChanged) &&
			targetFileID != nil {
			query := tx.Model(&model.FileObject{}).
				Where("id = ?", *targetFileID)

			if targetArtifactID != nil {
				query = query.Where(
					"artifact_id = ?", *targetArtifactID,
				)
			}

			var count int64

			if err := query.Count(&count).Error; err != nil {
				return err
			}

			if count == 0 {
				return errInvalidFile
			}
			if sourceUploaderChanged && req.SourceURL != nil {
				var targetFile model.FileObject
				if err := tx.Select("id", "artifact_id").First(&targetFile, "id = ?", *targetFileID).Error; err != nil {
					if errors.Is(err, gorm.ErrRecordNotFound) {
						return errInvalidFile
					}
					return err
				}
				var fileArtifact model.Artifact
				if err := tx.Select("id", "source_url").First(&fileArtifact, "id = ?", targetFile.ArtifactID).Error; err != nil {
					return err
				}
				if uploaderArtifactSourceURL(fileArtifact.SourceURL) != uploaderArtifactSourceURL(*req.SourceURL) {
					return errInvalidFile
				}
				if req.ArtifactID == nil {
					targetArtifactID = &targetFile.ArtifactID
					artifactTargetRecomputed = true
				}
			}
		}

		// An accepted deletion request must have a target.
		if req.Status != nil &&
			*req.Status == "accepted" &&
			publicRequest.RequestType == "deletion" &&
			targetFileID == nil &&
			targetArtifactID == nil {
			return errDeletionTargetRequired
		}

		// Only administrators may approve deletion requests.
		if req.Status != nil &&
			*req.Status == "accepted" &&
			publicRequest.RequestType == "deletion" &&
			actor.Role != "admin" {
			return errAdminRequired
		}

		updates := map[string]any{
			"updated_at": now,
		}
		if artifactTargetRecomputed {
			updates["artifact_id"] = targetArtifactID
		}

		// Assign the artifact to an author as part of preservation approval.
		if req.Status != nil &&
			*req.Status == "accepted" &&
			originalStatus != "accepted" &&
			publicRequest.RequestType == "preservation" {
			// An author assignment is a one-time operation per preservation request.
			if priorAssignmentCount == 0 {
				if req.AuthorMode != "existing" && req.AuthorMode != "create" {
					return errors.New("author assignment is required when accepting a preservation request")
				}

				// A request may reference only a file. Reuse that file's artifact
				// rather than creating a new artifact and assigning the author to it.
				if targetFileID != nil {
					var targetFile model.FileObject
					if err := tx.
						Select("id", "artifact_id").
						First(&targetFile, "id = ?", *targetFileID).Error; err != nil {
						if errors.Is(err, gorm.ErrRecordNotFound) {
							return errInvalidFile
						}
						return err
					}
					if strings.TrimSpace(targetFile.ArtifactID) == "" {
						return errInvalidFile
					}
					if targetArtifactID != nil && *targetArtifactID != targetFile.ArtifactID {
						return errInvalidFile
					}
					if targetArtifactID == nil {
						targetArtifactID = &targetFile.ArtifactID
						assignedArtifactID = targetFile.ArtifactID
					}
				}

				if targetArtifactID == nil {
					if publicRequest.SourceURL == nil {
						return errors.New("preservation request has no source URL")
					}
					artifactSourceURL, err := uploaderSourceURLForStorage(*publicRequest.SourceURL)
					if err != nil {
						return errUrlValidationFailed
					}
					if req.SourceURL != nil {
						artifactSourceURL, err = uploaderSourceURLForStorage(*req.SourceURL)
						if err != nil {
							return errUrlValidationFailed
						}
					}
					artifactSourceURL = uploaderArtifactSourceURL(artifactSourceURL)

					// An accepted request for another file from the same uploader
					// should attach to the existing uploader-level artifact.
					if strings.HasPrefix(artifactSourceURL, "/") {
						var existingArtifact model.Artifact
						if err := tx.Where("source_url = ?", artifactSourceURL).Order("created_at ASC").First(&existingArtifact).Error; err == nil {
							targetArtifactID = &existingArtifact.ID
							assignedArtifactID = existingArtifact.ID
						} else if !errors.Is(err, gorm.ErrRecordNotFound) {
							return err
						}
					}
					if targetArtifactID == nil {
						// The request details are the applicant's note, not the
						// artifact's description, so leave the description empty
						// until the real one is fetched from the source page.
						artifact := model.Artifact{
							Title:       strings.TrimSpace(valueOrEmpty(publicRequest.Title)),
							CreatorName: publicRequest.CreatorName,
							SourceURL:   artifactSourceURL,
						}
						if req.Title != nil {
							artifact.Title = strings.TrimSpace(*req.Title)
						}
						if req.CreatorName != nil {
							artifact.CreatorName = req.CreatorName
						}
						if err := tx.Create(&artifact).Error; err != nil {
							return err
						}
						targetArtifactID = &artifact.ID
						assignedArtifactID = artifact.ID
					}
				}

				if req.AuthorMode == "existing" {
					if _, err := uuid.Parse(req.AuthorUserID); err != nil {
						return errors.New("a valid existing author must be selected")
					}
					var author model.User
					if err := tx.
						Clauses(clause.Locking{Strength: "UPDATE"}).
						Select("id", "role", "disabled_at").
						First(&author, "id = ?", req.AuthorUserID).Error; err != nil {
						return errors.New("selected author was not found")
					}
					if author.Role != "author" || author.DisabledAt != nil {
						return errors.New("selected user is not an active author")
					}
					assignedAuthorID = author.ID
				} else {
					email := strings.ToLower(strings.TrimSpace(req.AuthorEmail))
					parsedEmail, emailErr := mail.ParseAddress(email)
					if emailErr != nil || parsedEmail.Address != email || len(email) > 320 {
						return errors.New("a valid email address is required to create an author")
					}

					passwordBytes := make([]byte, 24)
					if _, err := rand.Read(passwordBytes); err != nil {
						return err
					}
					generatedAuthorPassword = base64.RawURLEncoding.EncodeToString(passwordBytes)
					hash, err := bcrypt.GenerateFromPassword([]byte(generatedAuthorPassword), bcrypt.DefaultCost)
					if err != nil {
						return err
					}

					displayName := strings.TrimSpace(valueOrEmpty(publicRequest.CreatorName))
					if displayName == "" {
						displayName = strings.TrimSpace(valueOrEmpty(publicRequest.Title))
					}
					if displayName == "" {
						displayName = strings.Split(email, "@")[0]
					}
					displayName = limitAuthorDisplayName(displayName)

					author := model.User{
						Email:        email,
						PasswordHash: string(hash),
						DisplayName:  displayName,
						Role:         "author",
					}
					if err := tx.Create(&author).Error; err != nil {
						return fmt.Errorf("could not create author account: %w", err)
					}
					assignedAuthorID = author.ID
				}

				if err := tx.Exec(
					"INSERT INTO author_artifact (user_id, artifact_id) VALUES (?, ?) ON CONFLICT DO NOTHING",
					assignedAuthorID,
					*targetArtifactID,
				).Error; err != nil {
					return err
				}
				updates["artifact_id"] = *targetArtifactID

				assignmentAudit := model.AuditLog{
					ActorID:    &actor.ID,
					ActorLabel: actor.Email,
					TargetType: "public_request",
					TargetID:   &publicRequest.ID,
					Action:     "public_request.author_assigned",
					Result:     "success",
					Reason:     trimOptional(&req.Reason),
				}
				if err := tx.Create(&assignmentAudit).Error; err != nil {
					return err
				}
			}
		}

		if req.Status != nil {
			updates["status"] = *req.Status
			updates["reviewed_by"] = actor.ID
			updates["reviewed_at"] = now
		}

		if req.Title != nil {
			updates["title"] = *req.Title
		}

		if req.CreatorName != nil {
			updates["creator_name"] = *req.CreatorName
		}

		if req.SourceURL != nil {
			if publicRequest.RequestType == "preservation" {
				// The URL was normalized and its uploader-root lock acquired
				// before the request row lock above.

				// Check for duplicates only when the URL actually changes.
				// Otherwise, the existing request could conflict with itself.
				if sourceURLChanged {
					var existingFile model.FileObject
					if err := tx.
						Where(
							"split_part(trim(source_url), '#', 1) = ? AND deleted_at IS NULL",
							*req.SourceURL,
						).
						First(&existingFile).Error; err == nil {
						return errSourceUrlConflict
					} else if !errors.Is(err, gorm.ErrRecordNotFound) {
						return fmt.Errorf(
							"could not check existing source URL: %w",
							err,
						)
					}

					var existingRequest model.PublicRequest
					if err := tx.
						Where(
							"request_type = 'preservation' AND id <> ? AND split_part(trim(source_url), '#', 1) = ?",
							publicRequest.ID,
							*req.SourceURL,
						).
						Order("created_at ASC").
						First(&existingRequest).Error; err == nil {
						return errSourceUrlConflict
					} else if !errors.Is(err, gorm.ErrRecordNotFound) {
						return fmt.Errorf(
							"could not check existing preservation requests: %w",
							err,
						)
					}
				}
			} else {
				normalized, err := validateHTTPURL(*req.SourceURL)
				if err != nil {
					return errUrlValidationFailed
				}
				req.SourceURL = &normalized
			}

			updates["source_url"] = *req.SourceURL
		}

		if req.Contact != nil {
			updates["contact"] = *req.Contact
		}

		if req.Details != nil {
			updates["details"] = *req.Details
		}

		if req.ExternalURL != nil {
			validated, err := validateHTTPURL(*req.ExternalURL)
			if err != nil {
				return errUrlValidationFailed
			}
			updates["external_url"] = validated
		}

		if req.ArtifactID != nil {
			updates["artifact_id"] = *req.ArtifactID
		}

		if req.FileObjectID != nil {
			updates["file_object_id"] = *req.FileObjectID
		}

		// Clear sensitive data when a request is rejected or closed.
		if req.Status != nil &&
			(*req.Status == "rejected" || *req.Status == "closed") {
			updates["source_password_encrypted"] = nil

			if publicRequest.RequestType == "redistribution_assistance" ||
				publicRequest.RequestType == "publisher_assistance" {
				updates["intake_file_path"] = ""
			}

			intakeFilePathToRemove = publicRequest.IntakeFilePath
		}

		if artifactTargetRecomputed {
			updates["artifact_id"] = targetArtifactID
			responseArtifactID = targetArtifactID
		}

		// Include the observed status in the UPDATE predicate.
		// The row lock protects the read-modify-write sequence, while
		// this predicate provides an additional optimistic concurrency
		// check.
		result := tx.Model(&model.PublicRequest{}).
			Where(
				"id = ? AND status = ?",
				publicRequest.ID,
				originalStatus,
			).
			Updates(updates)

		if result.Error != nil {
			return result.Error
		}

		if result.RowsAffected == 0 {
			return errRequestConflict
		}

		if publicRequest.RequestType == "preservation" &&
			sourceURLChanged {
			// Register the new normalized URL. A conflict with the same
			// request is allowed; a conflict with another request is not.
			result := tx.Exec(`
		INSERT INTO source_url_registry (
			normalized_url,
			source_url,
			origin,
			public_request_id,
			created_at,
			updated_at
		)
		VALUES (?, ?, 'public_request', ?, now(), now())
		ON CONFLICT (normalized_url) DO UPDATE
		SET
			source_url = EXCLUDED.source_url,
			updated_at = now()
		WHERE source_url_registry.public_request_id =
			EXCLUDED.public_request_id
	`, *req.SourceURL, *req.SourceURL, publicRequest.ID)

			if result.Error != nil {
				return result.Error
			}

			// Zero affected rows means the conflicting registry entry
			// belongs to a different request.
			if result.RowsAffected == 0 {
				return errDuplicateSourceURL
			}

			// Remove obsolete registry entries owned by this request.
			// Keep the newly registered URL.
			result = tx.Exec(`
		DELETE FROM source_url_registry
		WHERE origin = 'public_request'
			AND public_request_id = ?
			AND normalized_url <> ?
	`, publicRequest.ID, *req.SourceURL)

			if result.Error != nil {
				return result.Error
			}
		}

		// Takedown requests immediately disable public downloads.
		// Accepted deletion requests enqueue physical deletion tasks.
		// These operations remain in the same transaction as the
		// request update.
		if req.Status != nil &&
			*req.Status == "accepted" &&
			(publicRequest.RequestType == "takedown" ||
				publicRequest.RequestType == "deletion") {

			if targetFileID != nil {
				if err := tx.Model(&model.FileObject{}).
					Where("id = ?", *targetFileID).
					Update("public_download_enabled", false).Error; err != nil {
					return err
				}
			} else if publicRequest.RequestType == "takedown" &&
				targetArtifactID != nil {
				if err := tx.Model(&model.FileObject{}).
					Where(
						"artifact_id = ? AND deleted_at IS NULL",
						*targetArtifactID,
					).
					Update("public_download_enabled", false).Error; err != nil {
					return err
				}
			}

			if publicRequest.RequestType == "deletion" {
				nextRequest := publicRequest
				nextRequest.Status = *req.Status
				nextRequest.ArtifactID = targetArtifactID
				nextRequest.FileObjectID = targetFileID

				var files []model.FileObject

				fileQuery := tx.Where("deleted_at IS NULL")

				if targetFileID != nil {
					fileQuery = fileQuery.Where(
						"id = ?", *targetFileID,
					)
				} else if targetArtifactID != nil {
					fileQuery = fileQuery.Where(
						"artifact_id = ?", *targetArtifactID,
					)
				} else {
					return errDeletionTargetRequired
				}

				if err := fileQuery.Find(&files).Error; err != nil {
					return err
				}

				for _, file := range files {
					if err := queueFileDeletionTx(
						tx,
						file,
						&nextRequest,
						actor.ID,
						req.Reason,
					); err != nil {
						return err
					}
				}
			}
		}

		return nil
	})
	if err != nil {
		// Preserve the existing not-found handling.
		if errors.Is(err, gorm.ErrRecordNotFound) {
			notFoundOrError(c, err, "public request")
			return
		}

		switch {
		case strings.Contains(err.Error(), "author") || strings.Contains(err.Error(), "email address"):
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return

		case errors.Is(err, errInvalidArtifact):
			c.JSON(http.StatusBadRequest, gin.H{
				"error": err.Error(),
			})
			return

		case errors.Is(err, errInvalidFile):
			c.JSON(http.StatusBadRequest, gin.H{
				"error": err.Error(),
			})
			return

		case errors.Is(err, errAcceptedTargetsImmutable):
			c.JSON(http.StatusConflict, gin.H{
				"error": err.Error(),
			})
			return

		case errors.Is(err, errDeletionTargetRequired):
			c.JSON(http.StatusBadRequest, gin.H{
				"error": err.Error(),
			})
			return

		case errors.Is(err, errAdminRequired):
			c.JSON(http.StatusForbidden, gin.H{
				"error": err.Error(),
			})
			return

		case errors.Is(err, errRequestConflict):
			c.JSON(http.StatusConflict, gin.H{
				"error": err.Error(),
			})
			return
		case errors.Is(err, errUrlValidationFailed):
			c.JSON(http.StatusBadRequest, gin.H{
				"error": err.Error(),
			})
			return
		case errors.Is(err, errSourceUrlConflict):
			c.JSON(http.StatusConflict, gin.H{
				"error": err.Error(),
			})
			return
		}

		// Preserve the existing conflict handling for deletion
		// operations that cannot proceed.
		statusCode := http.StatusInternalServerError

		if strings.Contains(err.Error(), "running preservation task") ||
			strings.Contains(err.Error(), "already being deleted") {
			statusCode = http.StatusConflict
		}

		c.JSON(statusCode, gin.H{
			"error": err.Error(),
		})
		return
	}

	// The transaction has committed successfully. Reflect the changes
	// in the in-memory model used for the response and audit log.
	if req.Status != nil {
		publicRequest.Status = *req.Status
		publicRequest.ReviewedBy = &actor.ID
		publicRequest.ReviewedAt = &now
	}

	if req.Title != nil {
		publicRequest.Title = req.Title
	}

	if req.CreatorName != nil {
		publicRequest.CreatorName = req.CreatorName
	}
	if artifactTargetRecomputed {
		publicRequest.ArtifactID = responseArtifactID
	}

	if req.SourceURL != nil {
		publicRequest.SourceURL = req.SourceURL
	}

	if req.Contact != nil {
		publicRequest.Contact = req.Contact
	}

	if req.Details != nil {
		publicRequest.Details = *req.Details
	}

	if req.ExternalURL != nil {
		publicRequest.ExternalURL = req.ExternalURL
	}

	if req.ArtifactID != nil {
		publicRequest.ArtifactID = req.ArtifactID
	} else if assignedArtifactID != "" {
		publicRequest.ArtifactID = &assignedArtifactID
	}

	if req.FileObjectID != nil {
		publicRequest.FileObjectID = req.FileObjectID
	}

	if req.Status != nil &&
		(*req.Status == "rejected" || *req.Status == "closed") {
		publicRequest.IntakeFilePath = ""
	}

	publicRequest.UpdatedAt = now

	// Remove the intake file only after the database transaction
	// has committed successfully.
	if intakeFilePathToRemove != "" {
		path := filepath.Clean(intakeFilePathToRemove)

		if !filepath.IsAbs(path) &&
			strings.HasPrefix(
				path,
				"public-intake"+string(os.PathSeparator),
			) &&
			!strings.Contains(path, "..") {

			if removeErr := os.Remove(
				filepath.Join(s.cfg.StagingDir, path),
			); removeErr != nil && !os.IsNotExist(removeErr) {
				s.logger.Warn(
					"could not remove closed public intake file",
					"request_id", publicRequest.ID,
					"error", removeErr,
				)
			}
		}
	}

	s.audit(
		c,
		&actor,
		"public_request",
		publicRequest.ID,
		"public_request.review",
		"success",
		&req.Reason,
	)

	if req.Status != nil &&
		*req.Status == "accepted" &&
		publicRequest.RequestType == "deletion" {
		s.audit(
			c,
			&actor,
			"public_request",
			publicRequest.ID,
			"public_request.deletion.queued",
			"success",
			&req.Reason,
		)
	}

	if publicRequest.SourceURL != nil {
		publicRequest.SourceURL = new(uploaderSourceURLForAccess(*publicRequest.SourceURL))
	}
	response := gin.H{
		"request": publicRequest,
		"note": "Accepted takedown requests disable public downloads. " +
			"Accepted deletion requests enqueue node-agent deletion tasks; " +
			"the catalog entry is hidden after all placements report deletion success.",
	}
	if assignedAuthorID != "" {
		response["author_id"] = assignedAuthorID
	}
	if generatedAuthorPassword != "" {
		response["initial_password"] = generatedAuthorPassword
	}
	c.JSON(http.StatusOK, response)
}
