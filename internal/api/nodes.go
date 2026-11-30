package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/nfmmu/uploader-archive/internal/gen/model"
	"github.com/nfmmu/uploader-archive/internal/hooks"
)

const (
	maxIngestBytes    = int64(5 << 30) // 5 GiB per request in this MVP.
	maxTaskAttempts   = 5
	nodeLeaseDuration = 30 * time.Minute
)

type nodeContext struct {
	Node model.Node
}

func hashNodeToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newNodeToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (s *Server) registerNode(c *gin.Context) {
	var req struct {
		Name                   string `json:"name" binding:"required,min=1,max=120"`
		NodeType               string `json:"node_type" binding:"required,oneof=A B"`
		RequestedCapacityBytes int64  `json:"requested_capacity_bytes" binding:"gte=0"`
		AgentVersion           string `json:"agent_version" binding:"required,max=64"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name, node_type (A or B), requested_capacity_bytes, and agent_version are required"})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.AgentVersion = strings.TrimSpace(req.AgentVersion)
	enrollment := strings.TrimSpace(c.GetHeader("X-Node-Enrollment-Token"))
	if enrollment == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "one-time enrollment token required"})
		return
	}
	// Shared-token registration exists only for local development. Production nodes
	// must use an approved, one-time token issued for a specific enrollment request.
	if s.cfg.Environment == "development" && s.cfg.DevNodeEnrollmentToken != "" && len(enrollment) == len(s.cfg.DevNodeEnrollmentToken) && subtle.ConstantTimeCompare([]byte(enrollment), []byte(s.cfg.DevNodeEnrollmentToken)) == 1 {
		s.registerDevelopmentNode(c, req)
		return
	}
	s.registerApprovedNode(c, req)
}

func (s *Server) registerDevelopmentNode(c *gin.Context, req struct {
	Name                   string `json:"name" binding:"required,min=1,max=120"`
	NodeType               string `json:"node_type" binding:"required,oneof=A B"`
	RequestedCapacityBytes int64  `json:"requested_capacity_bytes" binding:"gte=0"`
	AgentVersion           string `json:"agent_version" binding:"required,max=64"`
},
) {
	token, err := newNodeToken()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not issue node credential"})
		return
	}
	node := model.Node{Name: req.Name, NodeType: req.NodeType, Status: "offline", RequestedCapacityBytes: req.RequestedCapacityBytes, AgentVersion: new(req.AgentVersion)}
	if err := s.db.WithContext(c.Request.Context()).Create(&node).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not register development node"})
		return
	}
	if err := s.db.WithContext(c.Request.Context()).Exec("UPDATE nodes SET api_token_hash = ?, updated_at = now() WHERE id = ?", hashNodeToken(token), node.ID).Error; err != nil {
		_ = s.db.Delete(&node).Error
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not store node credential"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"node": gin.H{"id": node.ID, "name": node.Name, "node_type": node.NodeType, "status": node.Status, "requested_capacity_bytes": node.RequestedCapacityBytes}, "node_token": token, "warning": "development-only node registration; store credentials securely"})
}

func (s *Server) registerApprovedNode(c *gin.Context, req struct {
	Name                   string `json:"name" binding:"required,min=1,max=120"`
	NodeType               string `json:"node_type" binding:"required,oneof=A B"`
	RequestedCapacityBytes int64  `json:"requested_capacity_bytes" binding:"gte=0"`
	AgentVersion           string `json:"agent_version" binding:"required,max=64"`
},
) {
	var responseNode model.Node
	var nodeToken string
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var enrollment struct {
			ID                     string
			Name                   string
			NodeType               string
			RequestedCapacityBytes int64
		}
		err := tx.Raw(`SELECT id::text, name, node_type, requested_capacity_bytes
			FROM node_enrollment_requests
			WHERE enrollment_token_hash = ? AND status = 'approved' AND token_expires_at > now()
			FOR UPDATE`, hashNodeToken(strings.TrimSpace(c.GetHeader("X-Node-Enrollment-Token")))).Scan(&enrollment).Error
		if err != nil {
			return err
		}
		if enrollment.ID == "" {
			return gorm.ErrRecordNotFound
		}
		if req.Name != enrollment.Name || req.NodeType != enrollment.NodeType {
			return errors.New("registration details do not match the approved request")
		}
		nodeToken, err = newNodeToken()
		if err != nil {
			return err
		}
		responseNode = model.Node{Name: req.Name, NodeType: req.NodeType, Status: "offline", RequestedCapacityBytes: req.RequestedCapacityBytes, AgentVersion: new(req.AgentVersion)}
		if err := tx.Create(&responseNode).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE nodes SET api_token_hash = ?, updated_at = now() WHERE id = ?", hashNodeToken(nodeToken), responseNode.ID).Error; err != nil {
			return err
		}
		result := tx.Exec(`UPDATE node_enrollment_requests SET status = 'enrolled', node_id = ?, enrollment_token_hash = NULL, token_expires_at = NULL, updated_at = now() WHERE id = ? AND status = 'approved'`, responseNode.ID, enrollment.ID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("enrollment token has already been used")
		}
		return nil
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid, expired, or already used enrollment token"})
		return
	}
	if err != nil {
		if strings.Contains(err.Error(), "do not match") || strings.Contains(err.Error(), "already been used") {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not complete node enrollment"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"node": gin.H{"id": responseNode.ID, "name": responseNode.Name, "node_type": responseNode.NodeType, "status": responseNode.Status, "requested_capacity_bytes": responseNode.RequestedCapacityBytes}, "node_token": nodeToken, "warning": "node_token is shown only once; store it securely"})
}

func (s *Server) authenticateNode() gin.HandlerFunc {
	return func(c *gin.Context) {
		nodeID := c.Param("id")
		if _, err := uuid.Parse(nodeID); err != nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid node id"})
			return
		}
		header := c.GetHeader("Authorization")
		if !strings.HasPrefix(header, "Bearer ") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "node bearer token required"})
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
		if token == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "node bearer token required"})
			return
		}
		var storedHash string
		err := s.db.WithContext(c.Request.Context()).Raw("SELECT api_token_hash FROM nodes WHERE id = ?", nodeID).Row().Scan(&storedHash)
		if err != nil || storedHash == "" || subtle.ConstantTimeCompare([]byte(storedHash), []byte(hashNodeToken(token))) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid node credentials"})
			return
		}
		var node model.Node
		if err := s.db.WithContext(c.Request.Context()).First(&node, "id = ?", nodeID).Error; err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "node unavailable"})
			return
		}
		c.Set("currentNode", nodeContext{Node: node})
		c.Next()
	}
}

func currentNode(c *gin.Context) (model.Node, bool) {
	v, ok := c.Get("currentNode")
	if !ok {
		return model.Node{}, false
	}
	ctx, ok := v.(nodeContext)
	return ctx.Node, ok
}

func (s *Server) nodeHeartbeat(c *gin.Context) {
	node, ok := currentNode(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "node authentication required"})
		return
	}
	var req struct {
		CapacityBytes          int64  `json:"capacity_bytes" binding:"gte=0"`
		UsedBytes              int64  `json:"used_bytes" binding:"gte=0"`
		AvailableBytes         int64  `json:"available_bytes" binding:"gte=0"`
		RequestedCapacityBytes int64  `json:"requested_capacity_bytes" binding:"gte=0"`
		AgentVersion           string `json:"agent_version" binding:"required,max=64"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid capacity report"})
		return
	}
	now := time.Now().UTC()
	updates := map[string]any{
		"status": "online", "capacity_bytes": req.CapacityBytes, "used_bytes": req.UsedBytes,
		"available_bytes": req.AvailableBytes, "requested_capacity_bytes": req.RequestedCapacityBytes,
		"agent_version": strings.TrimSpace(req.AgentVersion), "last_seen_at": now, "updated_at": now,
	}
	if node.Status != "online" || node.LastSeenAt == nil || time.Since(*node.LastSeenAt) > 2*time.Minute {
		updates["online_since"] = now
	}
	if err := s.db.WithContext(c.Request.Context()).Model(&model.Node{}).Where("id = ?", node.ID).Updates(updates).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not update node heartbeat"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "online", "last_seen_at": now})
}

func (s *Server) listNodes(c *gin.Context) {
	var nodes []model.Node
	if err := s.db.WithContext(c.Request.Context()).Order("created_at DESC").Limit(500).Find(&nodes).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not list nodes"})
		return
	}

	type nodeView struct {
		ID                     string     `json:"id"`
		Name                   string     `json:"name"`
		NodeType               string     `json:"node_type"`
		Status                 string     `json:"status"`
		CapacityBytes          int64      `json:"capacity_bytes"`
		UsedBytes              int64      `json:"used_bytes"`
		AvailableBytes         int64      `json:"available_bytes"`
		RequestedCapacityBytes int64      `json:"requested_capacity_bytes"`
		ContactEmail           *string    `json:"contact_email,omitempty"`
		LastSeenAt             *time.Time `json:"last_seen_at,omitempty"`
		AgentVersion           *string    `json:"agent_version,omitempty"`
		CreatedAt              time.Time  `json:"created_at"`
		UpdatedAt              time.Time  `json:"updated_at"`
	}

	type enrollmentContact struct {
		NodeID       string `gorm:"column:node_id"`
		ContactEmail string `gorm:"column:contact_email"`
	}
	nodeIDs := make([]string, 0, len(nodes))
	for _, node := range nodes {
		nodeIDs = append(nodeIDs, node.ID)
	}
	contacts := make(map[string]*string, len(nodes))
	if len(nodeIDs) > 0 {
		var latestContacts []enrollmentContact
		if err := s.db.WithContext(c.Request.Context()).
			Table("node_enrollment_requests").
			Select("DISTINCT ON (node_id) node_id, contact_email").
			Where("node_id IN ? AND status = ?", nodeIDs, "enrolled").
			Order("node_id, created_at DESC").
			Scan(&latestContacts).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not list node contacts"})
			return
		}
		for _, contact := range latestContacts {
			email := contact.ContactEmail
			contacts[contact.NodeID] = &email
		}
	}

	items := make([]nodeView, 0, len(nodes))
	for _, node := range nodes {
		status := node.Status
		if node.LastSeenAt == nil || time.Since(*node.LastSeenAt) > 2*time.Minute {
			status = "offline"
		}

		items = append(items, nodeView{
			ID:                     node.ID,
			Name:                   node.Name,
			NodeType:               node.NodeType,
			Status:                 status,
			CapacityBytes:          node.CapacityBytes,
			UsedBytes:              node.UsedBytes,
			AvailableBytes:         node.AvailableBytes,
			RequestedCapacityBytes: node.RequestedCapacityBytes,
			ContactEmail:           contacts[node.ID],
			LastSeenAt:             node.LastSeenAt,
			AgentVersion:           node.AgentVersion,
			CreatedAt:              node.CreatedAt,
			UpdatedAt:              node.UpdatedAt,
		})
	}

	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (s *Server) deleteNodes(c *gin.Context) {
	id := c.Param("id")
	if _, err := uuid.Parse(id); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid node id"})
		return
	}
	actor, _ := hooks.CurrentUser(c)
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		result := tx.Table("node_enrollment_requests").Where("node_id = ?", id).Delete(nil)
		if result.Error != nil {
			return result.Error
		}
		result = tx.Delete(&model.Node{ID: id})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("node has been aleady deleted")
		}
		return nil
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not delete node"})
		return
	}
	s.audit(c, &actor, "node", id, "node.delete", "success", nil)
	c.JSON(http.StatusOK, gin.H{"deleted": true})
}

func (s *Server) listTasks(c *gin.Context) {
	page, limit, isAll := pagination(c)

	query := s.db.WithContext(c.Request.Context()).Model(&model.Task{})

	if status := strings.TrimSpace(c.Query("status")); status != "" {
		query = query.Where("tasks.status = ?", status)
	}

	// フィルター適用後の全件数を取得
	var total int64
	if err := query.Count(&total).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "could not count tasks",
		})
		return
	}

	// タスクを取得
	var tasks []model.Task
	taskQuery := query.Order("priority DESC, created_at DESC, tasks.id ASC")
	if !isAll {
		taskQuery = taskQuery.Limit(limit).Offset((page - 1) * limit)
	}
	if err := taskQuery.Find(&tasks).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "could not list tasks",
		})
		return
	}

	type taskView struct {
		ID           string    `json:"id"`
		TaskType     string    `json:"task_type"`
		FileObjectID string    `json:"file_object_id"`
		SourceNodeID *string   `json:"source_node_id,omitempty"`
		TargetNodeID *string   `json:"target_node_id,omitempty"`
		Status       string    `json:"status"`
		Priority     int16     `json:"priority"`
		AttemptCount int32     `json:"attempt_count"`
		LastError    *string   `json:"last_error,omitempty"`
		CreatedAt    time.Time `json:"created_at"`
		UpdatedAt    time.Time `json:"updated_at"`
	}

	items := make([]taskView, 0, len(tasks))
	for _, t := range tasks {
		items = append(items, taskView{
			ID:           t.ID,
			TaskType:     t.TaskType,
			FileObjectID: t.FileObjectID,
			SourceNodeID: t.SourceNodeID,
			TargetNodeID: t.TargetNodeID,
			Status:       t.Status,
			Priority:     t.Priority,
			AttemptCount: t.AttemptCount,
			LastError:    t.LastError,
			CreatedAt:    t.CreatedAt,
			UpdatedAt:    t.UpdatedAt,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"items": items,
		"total": total,
		"page":  page,
		"limit": limit,
	})
}

func (s *Server) ingestFile(c *gin.Context) {
	fileID := c.Param("id")
	if _, err := uuid.Parse(fileID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid file id"})
		return
	}
	var file model.FileObject
	if err := s.db.WithContext(c.Request.Context()).First(&file, "id = ? AND deleted_at IS NULL AND deletion_requested_at IS NULL", fileID).Error; err != nil {
		notFoundOrError(c, err, "file object")
		return
	}
	if file.PreservationStatus == "verified" {
		c.JSON(http.StatusConflict, gin.H{"error": "file object is already verified; create a new file object to ingest a different version"})
		return
	}
	var activeTasks int64
	if err := s.db.WithContext(c.Request.Context()).Model(&model.Task{}).Where("file_object_id = ? AND status IN ('queued', 'running')", file.ID).Count(&activeTasks).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not check existing tasks"})
		return
	}
	if activeTasks > 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "an ingestion task is already active for this file object"})
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxIngestBytes+(1<<20))
	if err := c.Request.ParseMultipartForm(32 << 20); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "expected multipart form with a file field; upload limit is 5 GiB"})
		return
	}
	if c.Request.MultipartForm != nil {
		defer c.Request.MultipartForm.RemoveAll()
	}
	fh, headerErr := c.FormFile("file")
	if headerErr != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "multipart field 'file' is required"})
		return
	}
	priority := 3
	if rawPriority := strings.TrimSpace(c.PostForm("priority")); rawPriority != "" {
		parsedPriority, err := strconv.Atoi(rawPriority)
		if err != nil || parsedPriority < 0 || parsedPriority > 5 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "priority must be an integer between 0 and 5"})
			return
		}
		priority = parsedPriority
	}
	if fh.Size < 0 || fh.Size > maxIngestBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "file exceeds the 5 GiB MVP upload limit"})
		return
	}
	filename := strings.TrimSpace(filepath.Base(strings.ReplaceAll(fh.Filename, "\\", "/")))
	if filename == "" || len(filename) > 500 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid filename"})
		return
	}
	if err := os.MkdirAll(s.cfg.StagingDir, 0o750); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "staging storage is unavailable"})
		return
	}
	source, err := fh.Open()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "could not open uploaded file"})
		return
	}
	defer source.Close()
	tmp, err := os.CreateTemp(s.cfg.StagingDir, ".upload-*")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not create staging file"})
		return
	}
	tmpName := tmp.Name()
	cleanupTmp := func() { _ = os.Remove(tmpName) }
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(source, maxIngestBytes+1))
	if copyErr != nil || written > maxIngestBytes || written != fh.Size {
		_ = tmp.Close()
		cleanupTmp()
		c.JSON(http.StatusBadRequest, gin.H{"error": "uploaded file could not be read completely"})
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not sync staging file"})
		return
	}
	if err := tmp.Close(); err != nil {
		cleanupTmp()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not close staging file"})
		return
	}

	sha := hex.EncodeToString(hasher.Sum(nil))
	mediaType := strings.TrimSpace(fh.Header.Get("Content-Type"))
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	s.queueStagedIngest(c, file, tmpName, written, sha, mediaType, filename, priority, file.SourceURL, "", "", nil, "", "", "")
}

func (s *Server) clearFailedTasks(c *gin.Context) {
	var affectedCount int64
	actor, _ := hooks.CurrentUser(c)
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		result := tx.Where("status = ? AND task_type <> ?", "failed", "delete").Delete(&model.Task{})
		if result.Error != nil {
			return result.Error
		}
		affectedCount = result.RowsAffected
		return nil
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not delete tasks"})
		return
	}
	s.audit(c, &actor, "task", "", "task.failed_clear", "success", nil)
	c.JSON(http.StatusOK, gin.H{"deleted": true, "affected_count": affectedCount})
}

// queueStagedIngest takes a verified temporary file and queues its storage on two nodes.
// The temporary file is removed on every exit path.
func (s *Server) queueStagedIngest(c *gin.Context, file model.FileObject, tmpName string, written int64, sha, mediaType, filename string, priority int, sourceURL *string, artifactDescription, fileDescription string, uploadedAt *time.Time, sourceFetchTaskID, sourceFetchNodeID, sourceFetchLease string) bool {
	defer os.Remove(tmpName)
	nodes, err := s.selectNodesForCapacity(c, written, 2)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "required_placements": 2})
		return false
	}
	if err := os.MkdirAll(s.cfg.StagingDir, 0o750); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "staging storage is unavailable"})
		return false
	}
	tasks := make([]model.Task, 0, len(nodes))
	placements := make([]model.Placement, 0, len(nodes))
	stagePaths := make([]string, 0, len(nodes))
	for i, node := range nodes {
		taskID := uuid.NewString()
		stagePath := filepath.Join(s.cfg.StagingDir, taskID)
		if i == 0 {
			if err := os.Rename(tmpName, stagePath); err != nil {
				_ = os.Remove(tmpName)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "could not finalize staging file"})
				return false
			}
		} else if err := copyLocalFile(stagePaths[0], stagePath); err != nil {
			for _, existing := range stagePaths {
				_ = os.Remove(existing)
			}
			_ = os.Remove(tmpName)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not prepare staged replica"})
			return false
		}
		stagePaths = append(stagePaths, stagePath)
		task := model.Task{ID: taskID, TaskType: "store", FileObjectID: file.ID, TargetNodeID: &node.ID, Status: "queued", Priority: int16(priority)}
		storageKey := "objects/" + file.ID + "/" + taskID
		placement := model.Placement{FileObjectID: file.ID, NodeID: node.ID, StorageKey: storageKey, Sha256: &sha, Status: "queued"}
		tasks = append(tasks, task)
		placements = append(placements, placement)
	}
	now := time.Now().UTC()
	err = s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.FileObject{}).Where("id = ?", file.ID).Updates(map[string]any{
			"original_filename": filename, "size_bytes": written, "sha256": sha, "media_type": mediaType, "preservation_status": "queued", "public_download_enabled": false,
		}).Error; err != nil {
			return err
		}
		if strings.TrimSpace(fileDescription) != "" {
			if err := tx.Model(&model.FileObject{}).Where("id = ? AND (description IS NULL OR btrim(description) = '')", file.ID).Update("description", fileDescription).Error; err != nil {
				return err
			}
		}
		if strings.TrimSpace(artifactDescription) != "" {
			if err := tx.Model(&model.Artifact{}).Where("id = ? AND (description IS NULL OR btrim(description) = '')", file.ArtifactID).Update("description", artifactDescription).Error; err != nil {
				return err
			}
		}
		if uploadedAt != nil {
			if err := tx.Model(&model.FileObject{}).Where("id = ? AND uploaded_at IS NULL", file.ID).Update("uploaded_at", *uploadedAt).Error; err != nil {
				return err
			}
		}
		if sourceURL != nil {
			if err := tx.Model(&model.FileObject{}).Where("id = ?", file.ID).Update("source_url", *sourceURL).Error; err != nil {
				return err
			}
		}
		if sourceFetchTaskID != "" {
			if err := tx.Model(&model.FileObject{}).Where("id = ?", file.ID).Update("source_password_encrypted", nil).Error; err != nil {
				return err
			}
		}
		for i, task := range tasks {
			if err := tx.Create(&task).Error; err != nil {
				return err
			}
			var existing model.Placement
			placementErr := tx.Where("file_object_id = ? AND node_id = ?", file.ID, nodes[i].ID).First(&existing).Error
			if errors.Is(placementErr, gorm.ErrRecordNotFound) {
				if err := tx.Create(&placements[i]).Error; err != nil {
					return err
				}
			} else if placementErr != nil {
				return placementErr
			} else if err := tx.Model(&model.Placement{}).Where("id = ?", existing.ID).Updates(map[string]any{
				"sha256": sha, "status": "queued", "verified_at": nil,
			}).Error; err != nil {
				return err
			}
		}
		if sourceFetchTaskID != "" {
			var sourceTask model.Task
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND task_type = 'source_fetch' AND status = 'running' AND target_node_id = ? AND lease_token = ? AND lease_until > now()", sourceFetchTaskID, sourceFetchNodeID, sourceFetchLease).First(&sourceTask).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.Task{}).Where("id = ?", sourceFetchTaskID).Updates(map[string]any{"status": "completed", "lease_until": nil, "lease_token": nil, "last_error": nil, "updated_at": now}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		for _, path := range stagePaths {
			_ = os.Remove(path)
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not create preservation tasks"})
		return false
	}
	actor, hasActor := hooks.CurrentUser(c)
	var actorPtr *model.User
	if hasActor {
		actorPtr = &actor
	}
	s.audit(c, actorPtr, "file_object", file.ID, "file_object.ingest.queued", "success", new("File staged and queued for two-node storage"))
	taskViews := make([]gin.H, 0, len(tasks))
	nodeViews := make([]gin.H, 0, len(nodes))
	for i := range tasks {
		taskViews = append(taskViews, gin.H{"task_id": tasks[i].ID, "node_id": nodes[i].ID, "status": "queued"})
		nodeViews = append(nodeViews, gin.H{"id": nodes[i].ID, "name": nodes[i].Name, "node_type": nodes[i].NodeType})
	}
	c.JSON(http.StatusAccepted, gin.H{"file_object_id": file.ID, "task_id": tasks[0].ID, "node_id": nodes[0].ID, "tasks": taskViews, "target_nodes": nodeViews, "replication_target": 2, "status": "queued", "size_bytes": written, "sha256": sha})
	return true
}

func copyLocalFile(sourcePath, targetPath string) error {
	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(targetPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(target, source)
	syncErr := target.Sync()
	closeErr := target.Close()
	if copyErr != nil {
		_ = os.Remove(targetPath)
		return copyErr
	}
	if syncErr != nil {
		_ = os.Remove(targetPath)
		return syncErr
	}
	if closeErr != nil {
		_ = os.Remove(targetPath)
		return closeErr
	}
	return nil
}

type retryRejection struct {
	reason string
}

func (e *retryRejection) Error() string {
	return e.reason
}

func isRetryRejection(err error) bool {
	var rejection *retryRejection
	return errors.As(err, &rejection)
}

func (s *Server) retryAll(c *gin.Context) {
	ctx := c.Request.Context()

	actor, ok := hooks.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{
			"error": "unauthorized",
		})
		return
	}

	var tasks []model.Task
	if err := s.db.WithContext(ctx).
		Where("status = ?", "failed").
		Order("created_at ASC").
		Find(&tasks).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "could not load failed tasks",
		})
		return
	}

	results := make([]gin.H, 0, len(tasks))

	succeeded := 0
	failed := 0
	skipped := 0

	for _, task := range tasks {
		if err := s.retryFailedTask(ctx, task.ID, actor); err != nil {
			if isRetryRejection(err) {
				skipped++
				results = append(results, gin.H{
					"task_id": task.ID,
					"status":  "skipped",
					"reason":  err.Error(),
				})
				continue
			}

			s.logger.Error("task_retry_failed", "task_id", task.ID, "error", err)
			failed++
			results = append(results, gin.H{
				"task_id": task.ID,
				"status":  "failed",
				"reason":  "could not retry task",
			})
			continue
		}

		succeeded++
		results = append(results, gin.H{
			"task_id": task.ID,
			"status":  "queued",
		})
	}

	c.JSON(http.StatusAccepted, gin.H{
		"total":     len(tasks),
		"succeeded": succeeded,
		"failed":    failed,
		"skipped":   skipped,
		"results":   results,
	})
}

func (s *Server) retryFailedTask(
	ctx context.Context,
	taskID string,
	actor model.User,
) error {
	now := time.Now().UTC()

	errTaskNotRetryable := &retryRejection{reason: "task is no longer failed or cannot be retried"}
	errActiveTaskExists := &retryRejection{reason: "another active task already exists for this file object"}
	errNoAlternativeNode := &retryRejection{reason: "no online storage node available"}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Discover the immutable file foreign key without locking, then use the
		// global file -> task lock order shared by deletion and result handling.
		var taskSnapshot model.Task
		if err := tx.Select("id", "file_object_id").First(&taskSnapshot, "id = ?", taskID).Error; err != nil {
			return err
		}
		var file model.FileObject
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&file, "id = ?", taskSnapshot.FileObjectID).Error; err != nil {
			return err
		}
		var task model.Task
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&task, "id = ?", taskID).Error; err != nil {
			return err
		}
		if task.FileObjectID != file.ID {
			return errTaskNotRetryable
		}

		if task.Status != "failed" {
			return errTaskNotRetryable
		}

		if task.TaskType != "store" && task.TaskType != "source_fetch" && task.TaskType != "delete" {
			return errTaskNotRetryable
		}

		if task.TaskType == "delete" {
			return retryFailedDeletionTx(tx, task, file, actor, now)
		}

		if file.DeletionRequestedAt != nil {
			return &retryRejection{reason: "file object is pending deletion"}
		}

		if file.PreservationStatus == "verified" {
			return &retryRejection{reason: "file object is already verified"}
		}

		// 同じファイルに対する別の実行中・待機中タスクを確認する。
		var activeCount int64
		if err := tx.Model(&model.Task{}).
			Where(
				"file_object_id = ? AND id <> ? AND status IN ('queued', 'running')",
				file.ID,
				task.ID,
			).
			Count(&activeCount).Error; err != nil {
			return err
		}

		if activeCount > 0 {
			return errActiveTaskExists
		}

		// source_fetch の再試行
		if task.TaskType == "source_fetch" {
			if file.SourceURL == nil || strings.TrimSpace(*file.SourceURL) == "" {
				return &retryRejection{reason: "source-fetch task has no source URL"}
			}

			// 未割り当てに戻し、claimNodeTaskで取得ノードを決定する。
			result := tx.Model(&model.Task{}).
				Where("id = ? AND status = 'failed'", task.ID).
				Updates(map[string]any{
					"status":         "queued",
					"target_node_id": nil,
					"attempt_count":  0,
					"last_error":     nil,
					"lease_token":    nil,
					"lease_until":    nil,
					"updated_at":     now,
				})

			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return errTaskNotRetryable
			}

			if err := tx.Model(&model.FileObject{}).
				Where("id = ?", file.ID).
				Update("preservation_status", "queued").Error; err != nil {
				return err
			}

			reason := "Administrator retried failed source-fetch task; target node cleared for automatic assignment"

			if err := tx.Create(&model.AuditLog{
				ActorID:    &actor.ID,
				ActorLabel: actor.Email,
				TargetType: "task",
				TargetID:   &task.ID,
				Action:     "task.source_fetch.retry",
				Result:     "success",
				Reason:     &reason,
			}).Error; err != nil {
				return err
			}

			return nil
		}

		// store の再試行
		if task.TargetNodeID == nil {
			return errTaskNotRetryable
		}

		if file.Sha256 == nil || len(*file.Sha256) != 64 {
			return &retryRejection{reason: "file has no valid expected SHA-256"}
		}

		stagingPath := filepath.Join(s.cfg.StagingDir, task.ID)

		gotSHA, gotSize, err := hashStagedFile(stagingPath)
		if err != nil {
			return &retryRejection{reason: "staged source is missing or unreadable"}
		}

		if gotSize != file.SizeBytes || !strings.EqualFold(gotSHA, *file.Sha256) {
			return &retryRejection{reason: "staged source failed integrity verification"}
		}

		// 保存先ノードを選択する。
		// 検証済みコピーがあるノードは候補から除外する。
		var targetNode model.Node

		if err := tx.Raw(`
			SELECT n.id, n.name
			FROM nodes AS n
			WHERE n.status = 'online'
			  AND NOT EXISTS (
			      SELECT 1
			      FROM placements AS p
			      WHERE p.node_id = n.id
			        AND p.file_object_id = ?
			        AND p.status = 'verified'
			  )
			ORDER BY (n.id = ?), random()
			LIMIT 1
			FOR UPDATE OF n
		`, file.ID, *task.TargetNodeID).Scan(&targetNode).Error; err != nil {
			return err
		}

		if targetNode.ID == "" {
			return errNoAlternativeNode
		}

		// 新しいノードのPlacementを取得する。
		var placement model.Placement

		placementErr := tx.
			Where(
				"file_object_id = ? AND node_id = ?",
				file.ID,
				targetNode.ID,
			).
			First(&placement).Error

		if errors.Is(placementErr, gorm.ErrRecordNotFound) {
			placement = model.Placement{
				FileObjectID: file.ID,
				NodeID:       targetNode.ID,
				StorageKey:   "objects/" + file.ID + "/" + task.ID,
				Sha256:       file.Sha256,
				Status:       "queued",
			}

			if err := tx.Create(&placement).Error; err != nil {
				return err
			}
		} else if placementErr != nil {
			return placementErr
		} else {
			if placement.Status == "verified" {
				return &retryRejection{reason: "target node already has a verified placement"}
			}

			if err := tx.Model(&model.Placement{}).
				Where("id = ?", placement.ID).
				Updates(map[string]any{
					"status":      "queued",
					"sha256":      file.Sha256,
					"verified_at": nil,
				}).Error; err != nil {
				return err
			}
		}

		// タスクを再キューイングする。
		result := tx.Model(&model.Task{}).
			Where("id = ? AND status = 'failed'", task.ID).
			Updates(map[string]any{
				"target_node_id": targetNode.ID,
				"status":         "queued",
				"attempt_count":  0,
				"last_error":     nil,
				"lease_until":    nil,
				"lease_token":    nil,
				"updated_at":     now,
			})

		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errTaskNotRetryable
		}

		// ファイルの保存状態を更新する。
		if err := tx.Model(&model.FileObject{}).
			Where("id = ?", file.ID).
			Updates(map[string]any{
				"preservation_status":     "queued",
				"public_download_enabled": false,
			}).Error; err != nil {
			return err
		}

		// 元のPlacementが未検証ならエラー状態にする。
		if targetNode.ID != *task.TargetNodeID {
			if err := tx.Model(&model.Placement{}).
				Where(
					"file_object_id = ? AND node_id = ? AND status <> 'verified'",
					file.ID,
					*task.TargetNodeID,
				).
				Update("status", "error").Error; err != nil {
				return err
			}
		}

		reason := fmt.Sprintf(
			"Administrator retried failed storage task; reassigned from node %s to node %s",
			*task.TargetNodeID,
			targetNode.ID,
		)

		return tx.Create(&model.AuditLog{
			ActorID:    &actor.ID,
			ActorLabel: actor.Email,
			TargetType: "task",
			TargetID:   &task.ID,
			Action:     "task.retry",
			Result:     "success",
			Reason:     &reason,
		}).Error
	})
}

// surplusDeletionSafeTx checks the same safety threshold for retrying and
// claiming a surplus-replica deletion. When lockPlacements is true, it locks
// the currently qualifying placements and nodes before counting them, so the
// decision remains valid until the claim transaction commits.
func surplusDeletionSafeTx(tx *gorm.DB, fileID, targetNodeID string, now time.Time, lockPlacements bool, minimumHealthy int64) (bool, error) {
	stableCutoff := now.Add(-surplusReplicaCooldown)
	nodeCutoff := now.Add(-2 * time.Minute)
	var counts struct {
		Healthy  int64
		Unstable int64
	}
	if lockPlacements {
		var locked []struct {
			ID          string
			OnlineSince *time.Time
			VerifiedAt  *time.Time
			LastSeenAt  *time.Time
		}
		if err := tx.Raw(`
			SELECT p.id, n.online_since, p.verified_at, n.last_seen_at
			FROM placements AS p
			JOIN nodes AS n ON n.id = p.node_id
			WHERE p.file_object_id = ? AND p.node_id <> ? AND p.status = 'verified'
			  AND n.status = 'online' AND n.last_seen_at >= ?
			ORDER BY p.id
			FOR UPDATE OF p, n
		`, fileID, targetNodeID, nodeCutoff).Scan(&locked).Error; err != nil {
			return false, err
		}
		// A lock wait can make a previously recent heartbeat stale. Re-evaluate
		// freshness after acquiring locks, using only the rows actually locked.
		nodeCutoff = time.Now().UTC().Add(-2 * time.Minute)
		for _, placement := range locked {
			if placement.LastSeenAt == nil || placement.LastSeenAt.Before(nodeCutoff) {
				continue
			}
			counts.Healthy++
			if placement.OnlineSince == nil || placement.OnlineSince.After(stableCutoff) ||
				placement.VerifiedAt == nil || placement.VerifiedAt.After(stableCutoff) {
				counts.Unstable++
			}
		}
	} else {
		if err := tx.Table("placements AS p").
			Select("COUNT(*) AS healthy, COUNT(*) FILTER (WHERE n.online_since IS NULL OR n.online_since > ? OR p.verified_at IS NULL OR p.verified_at > ?) AS unstable", stableCutoff, stableCutoff).
			Joins("JOIN nodes AS n ON n.id = p.node_id").
			Where("p.file_object_id = ? AND p.node_id <> ? AND p.status = 'verified' AND n.status = 'online' AND n.last_seen_at >= ?", fileID, targetNodeID, nodeCutoff).
			Scan(&counts).Error; err != nil {
			return false, err
		}
	}
	return deletionSafetySatisfied(counts.Healthy, counts.Unstable, minimumHealthy), nil
}

// retryFailedDeletionTx preserves the original node and storage key. The caller
// holds the task and file locks, serializing retries for the same file.
func retryFailedDeletionTx(tx *gorm.DB, task model.Task, file model.FileObject, actor model.User, now time.Time) error {
	if task.TargetNodeID == nil || file.DeletedAt.Valid {
		return &retryRejection{reason: "deletion has no target or is already complete"}
	}
	var placement model.Placement
	if err := tx.Where("file_object_id = ? AND node_id = ?", file.ID, *task.TargetNodeID).First(&placement).Error; err != nil {
		return err
	}
	if placement.Status != "error" && placement.Status != "deleting" {
		return &retryRejection{reason: "target placement is no longer pending failed deletion"}
	}
	var active int64
	query := tx.Model(&model.Task{}).Where("file_object_id = ? AND status IN ('queued','running')", file.ID)
	if file.DeletionRequestedAt != nil {
		// Other nodes may continue deleting independently.
		query = query.Where("task_type <> 'delete' OR target_node_id = ?", *task.TargetNodeID)
	}
	if err := query.Count(&active).Error; err != nil {
		return err
	}
	if active > 0 {
		return &retryRejection{reason: "another active task prevents deletion retry"}
	}
	if file.DeletionRequestedAt == nil {
		// A failed surplus deletion must still leave the required copies and
		// spare on stable nodes. Never redirect it to a different placement.
		safe, err := surplusDeletionSafeTx(tx, file.ID, *task.TargetNodeID, now, true, deletionMinimumHealthy(placement.RetireRequestedAt))
		if err != nil {
			return err
		}
		if !safe {
			return &retryRejection{reason: "insufficient stable copies for surplus deletion retry"}
		}
	}
	if err := tx.Model(&model.Task{}).Where("id = ?", task.ID).Updates(map[string]any{
		"status": "queued", "attempt_count": 0, "last_error": nil,
		"lease_token": nil, "lease_until": nil, "updated_at": now,
	}).Error; err != nil {
		return err
	}
	if err := tx.Model(&model.Placement{}).Where("id = ?", placement.ID).Update("status", "deleting").Error; err != nil {
		return err
	}
	reason := "Administrator retried failed deletion on original node " + *task.TargetNodeID
	return tx.Create(&model.AuditLog{ActorID: &actor.ID, ActorLabel: actor.Email, TargetType: "task", TargetID: &task.ID, Action: "task.retry", Result: "success", Reason: &reason}).Error
}

func (s *Server) retryTask(c *gin.Context) {
	taskID := c.Param("id")

	if _, err := uuid.Parse(taskID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
		return
	}

	actor, _ := hooks.CurrentUser(c)

	if err := s.retryFailedTask(c.Request.Context(), taskID, actor); err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "task or related file not found"})
		case isRetryRejection(err):
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		default:
			s.logger.Error("task_retry_failed", "task_id", taskID, "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not retry task"})
		}
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"task_id": taskID,
		"status":  "queued",
	})
}

func hashStagedFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	hasher := sha256.New()
	size, err := io.Copy(hasher, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), size, nil
}

func (s *Server) selectNodesForCapacity(c *gin.Context, incoming int64, count int) ([]model.Node, error) {
	var candidates []model.Node
	cutoff := time.Now().UTC().Add(-2 * time.Minute)
	if err := s.db.WithContext(c.Request.Context()).Where("status = ? AND last_seen_at >= ?", "online", cutoff).Order("available_bytes DESC, last_seen_at DESC").Limit(500).Find(&candidates).Error; err != nil {
		return nil, errors.New("could not select storage nodes")
	}
	selected := make([]model.Node, 0, count)
	for _, node := range candidates {
		var reserved int64
		err := s.db.WithContext(c.Request.Context()).Table("tasks AS t").Select("COALESCE(SUM(f.size_bytes), 0)").Joins("JOIN file_objects AS f ON f.id = t.file_object_id").Where("t.target_node_id = ? AND t.status IN ('queued', 'running')", node.ID).Scan(&reserved).Error
		if err != nil {
			return nil, errors.New("could not calculate reserved node capacity")
		}
		if node.AvailableBytes-reserved < incoming {
			continue
		}
		if node.RequestedCapacityBytes > 0 && node.UsedBytes+reserved+incoming > node.RequestedCapacityBytes {
			continue
		}
		selected = append(selected, node)
		if len(selected) == count {
			return selected, nil
		}
	}
	return nil, fmt.Errorf("need %d online nodes with enough free space and participant quota; found %d eligible nodes", count, len(selected))
}

func (s *Server) claimNodeTask(c *gin.Context) {
	node, ok := currentNode(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "node authentication required"})
		return
	}
	var claimed struct {
		Task       model.Task
		LeaseToken string
	}
	noTask := false
	leaseToken := uuid.NewString()
	db := s.db.WithContext(c.Request.Context())
	// Finish lease housekeeping before taking file locks: deletion locks files
	// before tasks, so retaining task locks here would invert that order.
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			WITH expired AS (
				UPDATE tasks
				SET status = 'failed',
				    last_error = 'task lease expired after maximum attempts',
				    lease_until = NULL,
				    lease_token = NULL,
				    updated_at = NOW()
				WHERE
				    (
				        (task_type IN ('store', 'delete') AND target_node_id = ?)
				        OR (task_type = 'replicate' AND source_node_id = ?)
				        OR (task_type = 'source_fetch' AND (target_node_id = ? OR target_node_id IS NULL))
				    )
				    AND status = 'running'
				    AND lease_until < NOW()
				    AND attempt_count >= ?
				RETURNING file_object_id, target_node_id, task_type
			)
			UPDATE placements AS p
			SET status = 'error'
			FROM expired AS e
			WHERE e.task_type IN ('store', 'delete')
			  AND p.file_object_id = e.file_object_id
			  AND p.node_id = e.target_node_id
		`, node.ID, node.ID, node.ID, maxTaskAttempts).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not expire tasks"})
		return
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		// Lock the file first, then the task. If a task row is already locked,
		// skip that candidate and continue looking instead of returning 204.
		skippedTaskIDs := make([]string, 0)
		for {
			query := `
				SELECT tasks.*
				FROM tasks JOIN file_objects AS f ON f.id = tasks.file_object_id
				WHERE (tasks.task_type = 'delete' OR (f.deleted_at IS NULL AND f.deletion_requested_at IS NULL))
				  AND (
				      (tasks.task_type IN ('store', 'delete') AND tasks.target_node_id = ?)
				      OR (tasks.task_type = 'source_fetch' AND (tasks.target_node_id = ? OR tasks.target_node_id IS NULL))
				      OR (tasks.task_type = 'replicate' AND tasks.source_node_id = ?)
				  )
				  AND tasks.attempt_count < ?
				  AND (tasks.status = 'queued' OR (tasks.status = 'running' AND tasks.lease_until < NOW()))
			`
			args := []any{node.ID, node.ID, node.ID, maxTaskAttempts}
			if len(skippedTaskIDs) > 0 {
				query += " AND tasks.id NOT IN ?"
				args = append(args, skippedTaskIDs)
			}
			query += " ORDER BY tasks.priority DESC, tasks.created_at ASC LIMIT 1 FOR UPDATE OF f SKIP LOCKED"
			var candidate model.Task
			if err := tx.Raw(query, args...).Scan(&candidate).Error; err != nil {
				return err
			}
			if candidate.ID == "" {
				noTask = true
				return nil
			}
			lockedTask := model.Task{}
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
				Where("id = ? AND attempt_count < ? AND (status = 'queued' OR (status = 'running' AND lease_until < now())) AND ((task_type IN ('store', 'delete') AND target_node_id = ?) OR (task_type = 'source_fetch' AND (target_node_id = ? OR target_node_id IS NULL)) OR (task_type = 'replicate' AND source_node_id = ?))", candidate.ID, maxTaskAttempts, node.ID, node.ID, node.ID).
				First(&lockedTask).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					skippedTaskIDs = append(skippedTaskIDs, candidate.ID)
					continue
				}
				return err
			}
			claimed.Task = lockedTask
			break
		}

		var file model.FileObject
		if err := tx.First(&file, "id = ?", claimed.Task.FileObjectID).Error; err != nil {
			return err
		}
		if claimed.Task.TaskType == "delete" && file.DeletionRequestedAt == nil {
			if claimed.Task.TargetNodeID == nil {
				return fmt.Errorf("surplus deletion task has no target node")
			}
			var targetPlacement model.Placement
			if err := tx.Where("file_object_id = ? AND node_id = ?", file.ID, *claimed.Task.TargetNodeID).First(&targetPlacement).Error; err != nil {
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
			}
			rebalanceDelete := targetPlacement.RetireRequestedAt != nil
			safe, err := surplusDeletionSafeTx(tx, file.ID, *claimed.Task.TargetNodeID, time.Now().UTC(), true, deletionMinimumHealthy(targetPlacement.RetireRequestedAt))
			if err != nil {
				return err
			}
			if !safe {
				reason := "insufficient stable copies before surplus deletion claim"
				if rebalanceDelete {
					reason = "insufficient stable copies before rebalance deletion claim"
				}
				if err := tx.Model(&model.Task{}).Where("id = ?", claimed.Task.ID).Updates(map[string]any{
					"status": "failed", "last_error": reason, "lease_until": nil, "lease_token": nil, "updated_at": time.Now().UTC(),
				}).Error; err != nil {
					return err
				}
				if rebalanceDelete {
					// Only a task that was never claimed can be trusted to have
					// left the file in place. A previously claimed task may have
					// deleted it and lost the result, so it must not be counted as
					// a healthy copy; reconciliation will repair it instead.
					restored := map[string]any{"status": "error", "retire_requested_at": nil, "verified_at": nil}
					if claimed.Task.FirstClaimedAt == nil {
						restored = map[string]any{"status": "verified", "retire_requested_at": nil}
					}
					if err := tx.Model(&model.Placement{}).Where("id = ?", targetPlacement.ID).Updates(restored).Error; err != nil {
						return err
					}
				} else if err := tx.Model(&model.Placement{}).Where("file_object_id = ? AND node_id = ?", file.ID, *claimed.Task.TargetNodeID).Update("status", "error").Error; err != nil {
					return err
				}
				// Keep the file's preservation state consistent with the copy we
				// just invalidated.
				if err := recomputeFilePreservation(tx, file.ID); err != nil {
					return err
				}
				noTask = true
				return nil
			}
		}
		if claimed.Task.TaskType == "source_fetch" {
			claimed.Task.TargetNodeID = &node.ID
		}
		if err := tx.Exec(`UPDATE tasks SET status = 'running', attempt_count = attempt_count + 1,
    first_claimed_at = COALESCE(first_claimed_at, now()),
    target_node_id = CASE WHEN task_type = 'source_fetch' AND target_node_id IS NULL THEN ? ELSE target_node_id END,
    lease_until = ?, lease_token = ?, last_error = NULL, updated_at = now() WHERE id = ?`,
			node.ID, time.Now().UTC().Add(nodeLeaseDuration), leaseToken, claimed.Task.ID).Error; err != nil {
			return err
		}
		if claimed.Task.TaskType == "store" {
			if err := tx.Model(&model.Placement{}).Where("file_object_id = ? AND node_id = ?", claimed.Task.FileObjectID, node.ID).Update("status", "running").Error; err != nil {
				return err
			}
		}
		claimed.Task.Status = "running"
		claimed.Task.AttemptCount++
		claimed.LeaseToken = leaseToken
		return nil
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not claim task"})
		return
	}
	if noTask {
		c.Status(http.StatusNoContent)
		return
	}
	var file model.FileObject
	if err := s.db.WithContext(c.Request.Context()).First(&file, "id = ?", claimed.Task.FileObjectID).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load task file"})
		return
	}
	if claimed.Task.TaskType == "source_fetch" {
		if file.SourceURL == nil || strings.TrimSpace(*file.SourceURL) == "" {
			c.JSON(http.StatusConflict, gin.H{"error": "source-fetch task has no source URL"})
			return
		}
		sourcePassword, passwordErr := s.decryptSourcePassword(file.SourcePasswordEncrypted)
		if passwordErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": passwordErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"task_id": claimed.Task.ID, "task_type": claimed.Task.TaskType, "lease_token": claimed.LeaseToken,
			"file_object_id": file.ID, "source_url": uploaderSourceURLForAccess(*file.SourceURL), "source_password": sourcePassword, "attempt_count": claimed.Task.AttemptCount,
			"target_node_id": claimed.Task.TargetNodeID,
		})
		return
	}
	placementNodeID := node.ID
	if claimed.Task.TaskType == "replicate" {
		placementNodeID = valueOrEmpty(claimed.Task.SourceNodeID)
	}
	var placement model.Placement
	if err := s.db.WithContext(c.Request.Context()).First(&placement, "file_object_id = ? AND node_id = ?", file.ID, placementNodeID).Error; err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "could not load source or target placement"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"task_id": claimed.Task.ID, "task_type": claimed.Task.TaskType, "lease_token": claimed.LeaseToken, "file_object_id": file.ID,
		"original_filename": file.OriginalFilename, "size_bytes": file.SizeBytes, "sha256": file.Sha256,
		"storage_key": placement.StorageKey, "attempt_count": claimed.Task.AttemptCount,
		"source_node_id": claimed.Task.SourceNodeID, "target_node_id": claimed.Task.TargetNodeID,
	})
}

func (s *Server) nodeTaskContent(c *gin.Context) {
	node, ok := currentNode(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "node authentication required"})
		return
	}
	taskID := c.Param("taskID")
	if _, err := uuid.Parse(taskID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
		return
	}
	lease := c.Query("lease_token")
	if _, err := uuid.Parse(lease); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid lease_token is required"})
		return
	}
	var count int64
	if err := s.db.WithContext(c.Request.Context()).Model(&model.Task{}).Where("id = ? AND task_type = 'store' AND target_node_id = ? AND status = 'running' AND lease_token = ? AND lease_until > now()", taskID, node.ID, lease).Count(&count).Error; err != nil || count != 1 {
		c.JSON(http.StatusConflict, gin.H{"error": "task lease is no longer valid"})
		return
	}
	path := filepath.Join(s.cfg.StagingDir, taskID)
	f, err := os.Open(path)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "staged content is no longer available"})
		return
	}
	defer f.Close()
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Cache-Control", "no-store")
	c.Status(http.StatusOK)
	_, _ = io.Copy(c.Writer, f)
}

// errStaleTaskLease はファイルロック待ちの間にタスクが再取得され、結果报告
// 時点でリースが古くなっていたことを示す。
var errStaleTaskLease = errors.New("task lease is no longer valid")

func (s *Server) nodeTaskResult(c *gin.Context) {
	node, ok := currentNode(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "node authentication required"})
		return
	}
	taskID := c.Param("taskID")
	if _, err := uuid.Parse(taskID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
		return
	}
	var req struct {
		LeaseToken string `json:"lease_token" binding:"required,uuid"`
		Status     string `json:"status" binding:"required,oneof=success failure"`
		Sha256     string `json:"sha256" binding:"omitempty,len=64,hexadecimal"`
		SizeBytes  int64  `json:"size_bytes" binding:"gte=0"`
		Error      string `json:"error" binding:"omitempty,max=2000"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid task result"})
		return
	}
	var task model.Task
	if err := s.db.WithContext(c.Request.Context()).Where("id = ? AND ((task_type IN ('store','delete','source_fetch') AND target_node_id = ?) OR (task_type = 'replicate' AND source_node_id = ?))", taskID, node.ID, node.ID).First(&task).Error; err != nil {
		notFoundOrError(c, err, "task")
		return
	}
	if task.Status != "running" {
		c.JSON(http.StatusConflict, gin.H{"error": "task is not running"})
		return
	}
	if task.TaskType == "source_fetch" && req.Status == "success" {
		c.JSON(http.StatusConflict, gin.H{"error": "source-fetch tasks must upload the fetched content to the source-content endpoint"})
		return
	}
	var leaseToken string
	if err := s.db.WithContext(c.Request.Context()).Raw("SELECT lease_token::text FROM tasks WHERE id = ?", taskID).Row().Scan(&leaseToken); err != nil || leaseToken != req.LeaseToken {
		c.JSON(http.StatusConflict, gin.H{"error": "task lease token does not match"})
		return
	}
	if task.TaskType == "replicate" && req.Status == "success" {
		c.JSON(http.StatusConflict, gin.H{"error": "replicate tasks must upload source content to the replica-content endpoint"})
		return
	}
	var file model.FileObject
	if err := s.db.WithContext(c.Request.Context()).First(&file, "id = ?", task.FileObjectID).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load task file"})
		return
	}
	if req.Status == "success" && task.TaskType != "delete" && (file.Sha256 == nil || !strings.EqualFold(*file.Sha256, req.Sha256) || file.SizeBytes != req.SizeBytes) {
		req.Status = "failure"
		req.Error = fmt.Sprintf("integrity verification failed: expected size=%d sha256=%s, received size=%d sha256=%s", file.SizeBytes, valueOrEmpty(file.Sha256), req.SizeBytes, req.Sha256)
	}
	if req.Status == "failure" && strings.TrimSpace(req.Error) == "" {
		req.Error = "node agent reported task failure"
	}
	now := time.Now().UTC()
	placementNodeID := node.ID
	if task.TaskType == "replicate" {
		placementNodeID = valueOrEmpty(task.TargetNodeID)
	}
	var nextStatus string
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		// All task types lock file -> task before changing task or placement state.
		// This matches retryFailedTask and prevents lock-order inversions.
		var lockedFile model.FileObject
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&lockedFile, "id = ?", file.ID).Error; err != nil {
			return err
		}
		file = lockedFile
		// ファイルロック待ちの間にリース期限切れで再取得された場合があるため、
		// ロック内で最新の status と lease_token を再確認する。
		var lockedTask model.Task
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&lockedTask, "id = ?", task.ID).Error; err != nil {
			return err
		}
		if lockedTask.Status != "running" || valueOrEmpty(lockedTask.LeaseToken) != req.LeaseToken {
			return errStaleTaskLease
		}
		task = lockedTask
		terminal := req.Status == "failure" && (task.AttemptCount >= maxTaskAttempts || (task.TaskType == "source_fetch" && sourceFetchFailureIsPermanent(req.Error)))
		nextStatus = "queued"
		if req.Status == "success" {
			nextStatus = "completed"
		} else if terminal {
			nextStatus = "failed"
		}
		updates := map[string]any{"status": nextStatus, "lease_until": nil, "lease_token": nil, "updated_at": now}
		if req.Status == "failure" {
			updates["last_error"] = req.Error
		}
		if err := tx.Model(&model.Task{}).Where("id = ?", task.ID).Updates(updates).Error; err != nil {
			return err
		}
		placementUpdates := map[string]any{"status": "queued"}
		if req.Status == "success" {
			if task.TaskType == "delete" {
				placementUpdates = map[string]any{"status": "deleted", "retire_requested_at": nil}
			} else {
				placementUpdates = map[string]any{"status": "verified", "sha256": strings.ToLower(req.Sha256), "verified_at": now}
			}
		} else if terminal {
			placementUpdates = map[string]any{"status": "error"}
		}
		if task.TaskType == "store" || task.TaskType == "delete" || terminal {
			if err := tx.Model(&model.Placement{}).Where("file_object_id = ? AND node_id = ?", file.ID, placementNodeID).Updates(placementUpdates).Error; err != nil {
				return err
			}
		}
		if task.TaskType == "delete" && req.Status == "success" && file.DeletionRequestedAt != nil {
			var remaining int64
			if err := tx.Model(&model.Placement{}).Where("file_object_id = ? AND status <> 'deleted'", file.ID).Count(&remaining).Error; err != nil {
				return err
			}
			if remaining == 0 {
				if err := tx.Model(&model.FileObject{}).Where("id = ? AND deleted_at IS NULL", file.ID).Update("deleted_at", now).Error; err != nil {
					return err
				}
				entry := model.AuditLog{ActorLabel: "node:" + node.Name, TargetType: "file_object", TargetID: &file.ID, Action: "file_object.deletion.completed", Result: "success", Reason: new("All known placements reported successful deletion")}
				if err := tx.Create(&entry).Error; err != nil {
					return err
				}
			}
		}
		if task.TaskType == "replicate" && terminal && task.SourceNodeID != nil {
			// The move never produced a usable replacement; release the source
			// copy so it is not retired later.
			if err := tx.Model(&model.Placement{}).Where("file_object_id = ? AND node_id = ?", file.ID, *task.SourceNodeID).Update("retire_requested_at", nil).Error; err != nil {
				return err
			}
		}
		if task.TaskType == "replicate" && terminal && (strings.Contains(req.Error, "source placement failed verification") || strings.Contains(req.Error, "could not read source placement") || strings.Contains(req.Error, "source replica failed size or SHA-256 validation")) {
			if err := tx.Model(&model.Placement{}).Where("file_object_id = ? AND node_id = ?", file.ID, node.ID).Update("status", "error").Error; err != nil {
				return err
			}
		}
		if req.Status == "success" && task.TaskType == "store" {
			if err := tx.Model(&model.Placement{}).Where("file_object_id = ? AND node_id = ?", file.ID, node.ID).Updates(map[string]any{"status": "verified", "sha256": strings.ToLower(req.Sha256), "verified_at": now}).Error; err != nil {
				return err
			}
		}
		result, action := "success", "node.task.completed"
		if req.Status == "failure" {
			result, action = "failure", "node.task.failed"
		}
		if err := tx.Create(&model.AuditLog{ActorLabel: "node:" + node.Name, TargetType: "task", TargetID: &task.ID, Action: action, Result: result, Reason: new(req.Error)}).Error; err != nil {
			return err
		}
		return recomputeFilePreservation(tx, file.ID)
	})
	if err != nil {
		if errors.Is(err, errStaleTaskLease) {
			c.JSON(http.StatusConflict, gin.H{"error": "task lease is no longer valid"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not record task result"})
		return
	}
	if req.Status == "success" && task.TaskType == "store" {
		_ = os.Remove(filepath.Join(s.cfg.StagingDir, task.ID))
	}
	// 差し替えられた旧ファイルの退役を再試行する。結果処理のトランザクションと
	// ロック順序（置換先 → 旧ファイル）を揃えるため、別トランザクションから実行する。
	if err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		return retireSelfIfReplaced(tx, file.ID)
	}); err != nil {
		s.logger.Error("could not retire replaced file", "file_id", file.ID, "error", err)
	}
	var updatedFile model.FileObject
	_ = s.db.WithContext(c.Request.Context()).Select("preservation_status").First(&updatedFile, "id = ?", file.ID).Error
	c.JSON(http.StatusOK, gin.H{"task_id": task.ID, "status": nextStatus, "retrying": nextStatus == "queued", "preservation_status": updatedFile.PreservationStatus})
}

func (s *Server) receiveSourceFetchContent(c *gin.Context) {
	node, ok := currentNode(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "node authentication required"})
		return
	}
	taskID := c.Param("taskID")
	if _, err := uuid.Parse(taskID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
		return
	}
	lease := c.Query("lease_token")
	decodeDescription := func(header string) (string, error) {
		raw := strings.TrimSpace(c.GetHeader(header))
		if raw == "" {
			return "", nil
		}
		decoded, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || len(decoded) > 80_000 {
			return "", fmt.Errorf("invalid %s header", header)
		}
		return strings.TrimSpace(string(decoded)), nil
	}
	artifactDescription, err := decodeDescription("X-Source-Artifact-Description")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	fileDescription, err := decodeDescription("X-Source-File-Description")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var uploadedAt *time.Time
	if raw := strings.TrimSpace(c.GetHeader("X-Source-Uploaded-At")); raw != "" {
		parsed, parseErr := time.Parse(time.RFC3339, raw)
		if parseErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid X-Source-Uploaded-At header"})
			return
		}
		utc := parsed.UTC()
		uploadedAt = &utc
	}
	if _, err := uuid.Parse(lease); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid lease_token is required"})
		return
	}
	var task model.Task
	if err := s.db.WithContext(c.Request.Context()).Where("id = ? AND task_type = 'source_fetch' AND target_node_id = ? AND status = 'running' AND lease_token = ? AND lease_until > now()", taskID, node.ID, lease).First(&task).Error; err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "source-fetch task lease is no longer valid"})
		return
	}
	var file model.FileObject
	if err := s.db.WithContext(c.Request.Context()).First(&file, "id = ?", task.FileObjectID).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load source file"})
		return
	}
	if strings.Contains(strings.ToLower(c.GetHeader("Content-Type")), "text/html") {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "agent uploaded an HTML page instead of file content"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxIngestBytes+1)
	if err := os.MkdirAll(s.cfg.StagingDir, 0o750); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "staging storage is unavailable"})
		return
	}
	tmp, err := os.CreateTemp(s.cfg.StagingDir, ".source-agent-")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not create source staging file"})
		return
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(c.Request.Body, maxIngestBytes+1))
	if copyErr != nil || written > maxIngestBytes {
		_ = tmp.Close()
		cleanup()
		c.JSON(http.StatusBadRequest, gin.H{"error": "source content upload failed, was empty, or exceeded the 5 GiB limit"})
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not sync source staging file"})
		return
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not close source staging file"})
		return
	}
	filename := safeSourceFilename(c.GetHeader("X-Source-Filename"))
	if filename == "" {
		filename = safeSourceFilename(file.OriginalFilename)
	}
	if filename == "" || filename == "取得待ち" {
		filename = "uploader-download.bin"
	}
	mediaType := strings.TrimSpace(strings.ToLower(c.GetHeader("X-Source-Media-Type")))
	if mediaType == "" || strings.Contains(mediaType, "text/html") {
		mediaType = "application/octet-stream"
	}
	sha := hex.EncodeToString(hasher.Sum(nil))
	sourceURL := file.SourceURL
	s.queueStagedIngest(c, file, tmpName, written, sha, mediaType, filename, int(task.Priority), sourceURL, artifactDescription, fileDescription, uploadedAt, task.ID, node.ID, lease)
}

func (s *Server) replicaContent(c *gin.Context) {
	node, ok := currentNode(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "node authentication required"})
		return
	}
	taskID := c.Param("taskID")
	if _, err := uuid.Parse(taskID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
		return
	}
	lease := c.Query("lease_token")
	if _, err := uuid.Parse(lease); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "valid lease_token is required"})
		return
	}
	var task model.Task
	if err := s.db.WithContext(c.Request.Context()).Where("id = ? AND task_type = 'replicate' AND source_node_id = ? AND status = 'running' AND lease_token = ? AND lease_until > now()", taskID, node.ID, lease).First(&task).Error; err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "replication task lease is no longer valid"})
		return
	}
	var file model.FileObject
	if err := s.db.WithContext(c.Request.Context()).First(&file, "id = ?", task.FileObjectID).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load replica file"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxIngestBytes+1)
	if err := os.MkdirAll(s.cfg.StagingDir, 0o750); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "staging storage is unavailable"})
		return
	}
	tmp, err := os.CreateTemp(s.cfg.StagingDir, ".replica-upload-*")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not create replica staging file"})
		return
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmp, hasher), c.Request.Body)
	if copyErr != nil || written > maxIngestBytes {
		_ = tmp.Close()
		cleanup()
		c.JSON(http.StatusBadRequest, gin.H{"error": "replica content upload failed or exceeded size limit"})
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not sync replica staging file"})
		return
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not close replica staging file"})
		return
	}
	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if written != file.SizeBytes || file.Sha256 == nil || !strings.EqualFold(gotSHA, *file.Sha256) {
		cleanup()
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "source replica failed size or SHA-256 validation"})
		return
	}
	stagingPath := filepath.Join(s.cfg.StagingDir, task.ID)
	if err := os.Rename(tmpName, stagingPath); err != nil {
		cleanup()
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not finalize replica staging file"})
		return
	}
	now := time.Now().UTC()
	err = s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		// Lock the file before the task, matching deletion and claim ordering.
		var currentFile model.FileObject
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&currentFile, "id = ? AND deleted_at IS NULL AND deletion_requested_at IS NULL", file.ID).Error; err != nil {
			return err
		}
		var locked model.Task
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).Where("id = ? AND task_type = 'replicate' AND source_node_id = ? AND status = 'running' AND lease_token = ? AND lease_until > now()", taskID, node.ID, lease).First(&locked).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.Task{}).Where("id = ?", task.ID).Updates(map[string]any{"task_type": "store", "source_node_id": nil, "status": "queued", "attempt_count": 0, "last_error": nil, "lease_until": nil, "lease_token": nil, "updated_at": now}).Error; err != nil {
			return err
		}
		storageKey := "objects/" + file.ID + "/" + task.ID
		var placement model.Placement
		placementErr := tx.Where("file_object_id = ? AND node_id = ?", file.ID, valueOrEmpty(task.TargetNodeID)).First(&placement).Error
		if errors.Is(placementErr, gorm.ErrRecordNotFound) {
			if err := tx.Create(&model.Placement{FileObjectID: file.ID, NodeID: valueOrEmpty(task.TargetNodeID), StorageKey: storageKey, Sha256: file.Sha256, Status: "queued"}).Error; err != nil {
				return err
			}
		} else if placementErr != nil {
			return placementErr
		} else {
			storageKey = placement.StorageKey
			if err := tx.Model(&model.Placement{}).Where("id = ?", placement.ID).Updates(map[string]any{"storage_key": storageKey, "sha256": file.Sha256, "status": "queued", "verified_at": nil}).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&model.FileObject{}).Where("id = ?", file.ID).Update("preservation_status", "queued").Error; err != nil {
			return err
		}
		return tx.Create(&model.AuditLog{ActorLabel: "node:" + node.Name, TargetType: "task", TargetID: &task.ID, Action: "node.replication.source-uploaded", Result: "success", Reason: new("Verified source-node bytes staged for target-node storage")}).Error
	})
	if err != nil {
		_ = os.Remove(stagingPath)
		c.JSON(http.StatusConflict, gin.H{"error": "could not queue target-node storage after replication upload"})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"task_id": task.ID, "task_type": "store", "target_node_id": task.TargetNodeID, "status": "queued", "sha256": gotSHA, "size_bytes": written})
}

func sourceFetchFailureIsPermanent(message string) bool {
	value := strings.ToLower(strings.TrimSpace(message))
	for _, marker := range []string{
		"パスワード", "画像認証", "追加の確認操作", "自動判定できません", "ログインしてください",
		"source file exceeds", "exceeded the 5 gib limit", "returned http 400", "returned http 401",
		"returned http 403", "returned http 404", "returned http 410", "http 400", "http 401", "http 403", "http 404", "http 410", "source content upload returned 409",
		"need 2 online nodes", "no online nodes", "容量", "保存先として使えるオンラインノード",
	} {
		if strings.Contains(value, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}

func recomputeFilePreservation(tx *gorm.DB, fileID string) error {
	var healthy int64
	if err := tx.Table("placements AS p").Joins("JOIN nodes AS n ON n.id = p.node_id").Where("p.file_object_id = ? AND p.status = 'verified' AND n.status = 'online' AND n.last_seen_at >= now() - interval '2 minutes'", fileID).Count(&healthy).Error; err != nil {
		return err
	}
	var active int64
	if err := tx.Model(&model.Task{}).Where("file_object_id = ? AND status IN ('queued', 'running')", fileID).Count(&active).Error; err != nil {
		return err
	}
	var missing int64
	if err := tx.Model(&model.Placement{}).Where("file_object_id = ? AND status = 'missing'", fileID).Count(&missing).Error; err != nil {
		return err
	}
	var offlineVerified int64
	if err := tx.Table("placements AS p").Joins("JOIN nodes AS n ON n.id = p.node_id").Where("p.file_object_id = ? AND p.status = 'verified' AND (n.status <> 'online' OR n.last_seen_at IS NULL OR n.last_seen_at < now() - interval '2 minutes')", fileID).Count(&offlineVerified).Error; err != nil {
		return err
	}
	status := "queued"
	if healthy >= 2 {
		status = "verified"
	} else if active == 0 && healthy == 1 {
		status = "degraded"
	} else if active == 0 && healthy == 0 && (missing > 0 || offlineVerified > 0) {
		status = "missing"
	} else if active == 0 && healthy == 0 {
		status = "error"
	}
	if err := tx.Model(&model.FileObject{}).Where("id = ?", fileID).Update("preservation_status", status).Error; err != nil {
		return err
	}
	return retireReplacedFileIfVerified(tx, fileID, status)
}

// retireReplacedFileIfVerified requests physical deletion of the files that the
// verified file replaced.
func retireReplacedFileIfVerified(tx *gorm.DB, fileID, status string) error {
	if status != "verified" {
		return nil
	}
	var oldFiles []model.FileObject
	if err := tx.Where("replaced_by_file_object_id = ? AND deleted_at IS NULL AND deletion_requested_at IS NULL", fileID).Find(&oldFiles).Error; err != nil {
		return err
	}
	for _, oldFile := range oldFiles {
		if err := retireReplacedFile(tx, oldFile, fileID); err != nil {
			return err
		}
	}
	return nil
}

// retireSelfIfReplaced retries retirement of a replaced file once its own tasks
// have finished and the replacement is verified. It locks the replacement before
// the old file (replacement → old), matching the lock order used when the
// replacement's own result retires the old file.
func retireSelfIfReplaced(tx *gorm.DB, fileID string) error {
	var file model.FileObject
	if err := tx.First(&file, "id = ? AND deleted_at IS NULL AND deletion_requested_at IS NULL", fileID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if file.ReplacedByFileObjectID == nil {
		return nil
	}
	// 置換先の状態変更を退役完了まで直列化するため、状態を読む際に共有ロックを取る。
	var replacement model.FileObject
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).
		Select("id", "preservation_status").
		First(&replacement, "id = ?", *file.ReplacedByFileObjectID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if replacement.PreservationStatus != "verified" {
		return nil
	}
	return retireReplacedFile(tx, file, replacement.ID)
}

// retireReplacedFile requests deletion of one replaced file unless it still has
// an active preservation task. The task completion retries retirement via
// retireSelfIfReplaced.
func retireReplacedFile(tx *gorm.DB, oldFile model.FileObject, newFileID string) error {
	// タスク件数確認の前に旧ファイルの行をロックし、旧ファイル向けのタスク作成と
	// 削除依頼を同じ行ロックで直列化する。queueFileDeletionTx は同じ行を同一
	// トランザクション内で再度ロックするが、順序は一貫している。
	var locked model.FileObject
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		First(&locked, "id = ?", oldFile.ID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if locked.DeletedAt.Valid || locked.DeletionRequestedAt != nil {
		return nil
	}
	var active int64
	if err := tx.Model(&model.Task{}).Where("file_object_id = ? AND status IN ('queued','running')", oldFile.ID).Count(&active).Error; err != nil {
		return err
	}
	if active > 0 {
		return nil
	}
	actorID := ""
	if locked.ReplacedByUserID != nil {
		actorID = *locked.ReplacedByUserID
	}
	if err := queueFileDeletionTx(tx, locked, nil, actorID, "replaced by verified file "+newFileID); err != nil {
		if errors.Is(err, errFileDeletionAlreadyRequested) {
			return nil
		}
		return err
	}
	return nil
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
