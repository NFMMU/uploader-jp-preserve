package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/nfmmu/uploader-archive/internal/gen/model"
)

func deleteArtifactTestServer(t *testing.T) *Server {
	t.Helper()
	db, _ := catalogTestDB(t)
	if err := db.AutoMigrate(&model.User{}, &model.AuditLog{}, &model.Artifact{}, &model.FileObject{}); err != nil {
		t.Fatal(err)
	}
	// AutoMigrate cannot express the partial unique index, so mirror the
	// migration in the synthetic schema and exercise the real constraint.
	catalogExec(t, db, `CREATE UNIQUE INDEX artifacts_getuploader_source_path_uidx
		ON artifacts (source_url) WHERE source_url LIKE '/%' AND deleted_at IS NULL`)
	return &Server{db: db, logger: slog.Default()}
}

func deleteArtifactTestUser(t *testing.T, db *gorm.DB, role string) model.User {
	t.Helper()
	id := uuid.NewString()
	user := model.User{ID: id, Email: id + "@example.test", DisplayName: role, PasswordHash: "unchanged", Role: role}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	return user
}

func deleteArtifactTestArtifact(t *testing.T, db *gorm.DB, sourceURL string) model.Artifact {
	t.Helper()
	artifact := model.Artifact{ID: uuid.NewString(), Title: "synthetic", SourceURL: sourceURL}
	if err := db.Create(&artifact).Error; err != nil {
		t.Fatal(err)
	}
	return artifact
}

func deleteArtifactRequest(t *testing.T, s *Server, artifactID string, actor *model.User) *httptest.ResponseRecorder {
	t.Helper()
	router := gin.New()
	router.DELETE("/catalog/artifacts/:id", func(c *gin.Context) {
		if actor != nil {
			c.Set("currentUser", *actor)
		}
		c.Next()
	}, s.requireRoles("admin"), s.deleteArtifact)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/catalog/artifacts/"+artifactID, nil))
	return response
}

func TestDeleteArtifactIntegration(t *testing.T) {
	s := deleteArtifactTestServer(t)
	admin := deleteArtifactTestUser(t, s.db, "admin")
	artifact := deleteArtifactTestArtifact(t, s.db, "/synthetic-lifecycle")
	// A file that was already deleted must not block removing the artifact.
	file := model.FileObject{ArtifactID: artifact.ID, OriginalFilename: "removed.bin", SizeBytes: 1}
	if err := s.db.Create(&file).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.db.Delete(&file).Error; err != nil {
		t.Fatal(err)
	}

	response := deleteArtifactRequest(t, s, artifact.ID, &admin)
	if response.Code != http.StatusNoContent {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}

	var stored model.Artifact
	if err := s.db.Unscoped().First(&stored, "id = ?", artifact.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !stored.DeletedAt.Valid {
		t.Fatal("artifact was not soft-deleted")
	}

	// Hidden from the catalog detail and list.
	var detail struct {
		Artifact model.Artifact
	}
	if status := catalogResponse(t, s.getArtifact, "/"+artifact.ID, &detail); status != http.StatusNotFound {
		t.Fatalf("deleted artifact detail status=%d", status)
	}
	var list struct {
		Items []struct {
			ID string
		}
	}
	if status := catalogResponse(t, s.listArtifacts, "/?limit=100", &list); status != http.StatusOK {
		t.Fatalf("list status=%d", status)
	}
	for _, item := range list.Items {
		if item.ID == artifact.ID {
			t.Fatal("deleted artifact is still listed")
		}
	}

	var audit model.AuditLog
	if err := s.db.First(&audit, "action = ? AND target_id = ?", "artifact.delete", artifact.ID).Error; err != nil {
		t.Fatalf("audit log missing: %v", err)
	}

	// Deleting twice reports not found rather than succeeding silently.
	if response := deleteArtifactRequest(t, s, artifact.ID, &admin); response.Code != http.StatusNotFound {
		t.Fatalf("second delete status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestDeleteArtifactWithActiveFilesConflictsIntegration(t *testing.T) {
	s := deleteArtifactTestServer(t)
	admin := deleteArtifactTestUser(t, s.db, "admin")
	artifact := deleteArtifactTestArtifact(t, s.db, "/synthetic-busy")
	for _, name := range []string{"one.bin", "two.bin"} {
		if err := s.db.Create(&model.FileObject{ArtifactID: artifact.ID, OriginalFilename: name, SizeBytes: 1}).Error; err != nil {
			t.Fatal(err)
		}
	}

	response := deleteArtifactRequest(t, s, artifact.ID, &admin)
	if response.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body struct {
		Error     string `json:"error"`
		FileCount int64  `json:"file_count"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.FileCount != 2 {
		t.Fatalf("file_count=%d, want 2", body.FileCount)
	}

	var stored model.Artifact
	if err := s.db.Unscoped().First(&stored, "id = ?", artifact.ID).Error; err != nil || stored.DeletedAt.Valid {
		t.Fatalf("artifact should still be active: err=%v deleted=%v", err, stored.DeletedAt.Valid)
	}
}

func TestDeleteArtifactRequiresAdminIntegration(t *testing.T) {
	s := deleteArtifactTestServer(t)
	artifact := deleteArtifactTestArtifact(t, s.db, "/synthetic-roles")

	if response := deleteArtifactRequest(t, s, artifact.ID, nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status=%d body=%s", response.Code, response.Body.String())
	}
	for _, role := range []string{"author", "reviewer", "viewer"} {
		actor := deleteArtifactTestUser(t, s.db, role)
		if response := deleteArtifactRequest(t, s, artifact.ID, &actor); response.Code != http.StatusForbidden {
			t.Fatalf("%s status=%d body=%s", role, response.Code, response.Body.String())
		}
	}
	var stored model.Artifact
	if err := s.db.Unscoped().First(&stored, "id = ?", artifact.ID).Error; err != nil || stored.DeletedAt.Valid {
		t.Fatalf("artifact should still be active: err=%v deleted=%v", err, stored.DeletedAt.Valid)
	}
}

func TestCreateArtifactAfterDeletionIntegration(t *testing.T) {
	s := deleteArtifactTestServer(t)
	admin := deleteArtifactTestUser(t, s.db, "admin")
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("currentUser", admin)
		c.Next()
	})
	router.POST("/catalog/artifacts", s.createArtifact)
	router.DELETE("/catalog/artifacts/:id", s.requireRoles("admin"), s.deleteArtifact)

	body := `{"title":"first","source_url":"https://uu.getuploader.com/synthetic-recreate"}`
	first := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/catalog/artifacts", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(first, request)
	if first.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", first.Code, first.Body.String())
	}
	var created model.Artifact
	if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	deleted := httptest.NewRecorder()
	router.ServeHTTP(deleted, httptest.NewRequest(http.MethodDelete, "/catalog/artifacts/"+created.ID, nil))
	if deleted.Code != http.StatusNoContent {
		t.Fatalf("delete status=%d body=%s", deleted.Code, deleted.Body.String())
	}

	second := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPost, "/catalog/artifacts", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(second, request)
	if second.Code != http.StatusCreated {
		t.Fatalf("re-create status=%d body=%s", second.Code, second.Body.String())
	}
	var recreated model.Artifact
	if err := json.Unmarshal(second.Body.Bytes(), &recreated); err != nil {
		t.Fatal(err)
	}
	if recreated.ID == created.ID {
		t.Fatal("a deleted artifact was reused instead of creating a new one")
	}
}

func TestArtifactSourceURLUniquenessIntegration(t *testing.T) {
	db, _ := catalogTestDB(t)
	if err := db.AutoMigrate(&model.Artifact{}); err != nil {
		t.Fatal(err)
	}
	catalogExec(t, db, `CREATE UNIQUE INDEX artifacts_getuploader_source_path_uidx
		ON artifacts (source_url) WHERE source_url LIKE '/%' AND deleted_at IS NULL`)

	active := model.Artifact{Title: "first", SourceURL: "/synthetic-unique"}
	if err := db.Create(&active).Error; err != nil {
		t.Fatal(err)
	}
	// The unique violation aborts the enclosing statement, so isolate it in a
	// savepoint and keep using the test transaction afterwards.
	duplicateErr := db.Transaction(func(inner *gorm.DB) error {
		return inner.Create(&model.Artifact{Title: "duplicate", SourceURL: "/synthetic-unique"}).Error
	})
	if duplicateErr == nil {
		t.Fatal("a duplicate active source_url was accepted")
	}

	if err := db.Delete(&active).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Artifact{Title: "re-registered", SourceURL: "/synthetic-unique"}).Error; err != nil {
		t.Fatalf("re-registration after deletion failed: %v", err)
	}
}

func TestCreateFileOnDeletedArtifactIntegration(t *testing.T) {
	s := deleteArtifactTestServer(t)
	admin := deleteArtifactTestUser(t, s.db, "admin")
	artifact := deleteArtifactTestArtifact(t, s.db, "/synthetic-closed")
	file := model.FileObject{ArtifactID: artifact.ID, OriginalFilename: "old.bin", SizeBytes: 1}
	if err := s.db.Create(&file).Error; err != nil {
		t.Fatal(err)
	}
	// Simulate a deletion that commits while a file upload is in flight.
	if err := s.db.Delete(&model.Artifact{}, "id = ?", artifact.ID).Error; err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("currentUser", admin)
		c.Next()
	})
	router.POST("/catalog/artifacts/:id/files", s.createFileObject)
	router.POST("/catalog/files/:id/replace", s.replaceFileObject)

	create := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/catalog/artifacts/"+artifact.ID+"/files",
		strings.NewReader(`{"original_filename":"new.bin","size_bytes":1}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(create, request)
	if create.Code != http.StatusNotFound {
		t.Fatalf("create on deleted artifact status=%d body=%s", create.Code, create.Body.String())
	}

	replace := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPost, "/catalog/files/"+file.ID+"/replace",
		strings.NewReader(`{"original_filename":"replacement.bin","size_bytes":1}`))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(replace, request)
	if replace.Code != http.StatusNotFound {
		t.Fatalf("replace on deleted artifact status=%d body=%s", replace.Code, replace.Body.String())
	}

	var count int64
	if err := s.db.Model(&model.FileObject{}).Where("artifact_id = ?", artifact.ID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("file count=%d, want the original file only", count)
	}
}
