package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/nfmmu/uploader-archive/internal/gen/model"
)

// concurrencyTestDSN validates TEST_DATABASE_URL the same way catalogTestDB
// does, but lets the caller open independent connections. The regular helper
// keeps a test inside one transaction, so its schema is invisible to a second
// connection and cannot exercise lock waits.
func concurrencyTestDSN(t *testing.T) string {
	t.Helper()
	if os.Getenv("RUN_CATALOG_DB_INTEGRATION") != "1" {
		t.Skip("set RUN_CATALOG_DB_INTEGRATION=1 and TEST_DATABASE_URL to a disposable local archive_test database")
	}
	dsn := os.Getenv("TEST_DATABASE_URL")
	parsed, err := url.Parse(dsn)
	if err != nil || parsed == nil || parsed.Path != "/archive_test" || parsed.Port() != "55432" || (parsed.Hostname() != "localhost" && parsed.Hostname() != "127.0.0.1") {
		t.Fatal("refusing integration test database; expected localhost:55432 database /archive_test")
	}
	if parsed.User == nil || parsed.User.Username() != "archive_test" {
		t.Fatal("refusing integration test database; expected dedicated archive_test user")
	}
	password, hasPassword := parsed.User.Password()
	if !hasPassword || password != "archive_test_password" {
		t.Fatal("refusing integration test database; expected dedicated test password")
	}
	return dsn
}

func openSchemaDB(t *testing.T, dsn, schema string) *gorm.DB {
	t.Helper()
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	db, err := gorm.Open(postgres.Open(parsed.String()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// concurrencyTestServer commits a dedicated schema so that two independent
// connections can see the same tables and block on each other's row locks.
func concurrencyTestServer(t *testing.T) (*Server, *gorm.DB) {
	t.Helper()
	dsn := concurrencyTestDSN(t)
	admin := openSchemaDB(t, dsn, "public")
	schema := "catalog_conc_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE").Error; err != nil {
			t.Logf("could not drop %s: %v", schema, err)
		}
	})
	db := openSchemaDB(t, dsn, schema)
	if err := db.AutoMigrate(&model.User{}, &model.AuditLog{}, &model.Artifact{}, &model.FileObject{}); err != nil {
		t.Fatal(err)
	}
	return &Server{db: db, logger: slog.Default()}, db
}

func lockArtifactRow(t *testing.T, tx *gorm.DB, artifactID, strength string) {
	t.Helper()
	var one int
	if err := tx.Raw("SELECT 1 FROM artifacts WHERE id = ? FOR "+strength, artifactID).Scan(&one).Error; err != nil {
		t.Fatal(err)
	}
}

func waitForBlocked(t *testing.T, done <-chan *httptest.ResponseRecorder) {
	t.Helper()
	select {
	case response := <-done:
		t.Fatalf("request completed without waiting for the row lock: status=%d body=%s", response.Code, response.Body.String())
	case <-time.After(300 * time.Millisecond):
	}
}

func awaitResponse(t *testing.T, done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case response := <-done:
		return response
	case <-time.After(10 * time.Second):
		t.Fatal("request did not finish after the lock was released")
		return nil
	}
}

// TestDeleteCommitsWhileFileCreationWaits covers the deletion-first order: a
// delete holds the artifact row, the create waits for it, and once the delete
// commits the create must observe the soft delete instead of attaching a file
// to a removed artifact.
func TestDeleteCommitsWhileFileCreationWaitsIntegration(t *testing.T) {
	s, db := concurrencyTestServer(t)
	admin := deleteArtifactTestUser(t, db, "admin")
	artifact := deleteArtifactTestArtifact(t, db, "/synthetic-race-delete-first")

	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	t.Cleanup(func() { _ = tx.Rollback().Error })
	lockArtifactRow(t, tx, artifact.ID, "UPDATE")

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("currentUser", admin)
		c.Next()
	})
	router.POST("/catalog/artifacts/:id/files", s.createFileObject)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/catalog/artifacts/"+artifact.ID+"/files",
			strings.NewReader(`{"original_filename":"race.bin","size_bytes":1}`))
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(response, request)
		done <- response
	}()

	waitForBlocked(t, done)
	if err := tx.Model(&model.Artifact{}).Where("id = ?", artifact.ID).
		Update("deleted_at", time.Now().UTC()).Error; err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}

	response := awaitResponse(t, done)
	if response.Code != http.StatusNotFound {
		t.Fatalf("create after delete status=%d body=%s", response.Code, response.Body.String())
	}
	var count int64
	if err := db.Model(&model.FileObject{}).Where("artifact_id = ?", artifact.ID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("file count=%d, want 0", count)
	}
}

// TestFileCreationCommitsWhileDeleteWaits covers the creation-first order: the
// delete waits for the in-flight create and then sees the new file, so it must
// not remove the artifact underneath it.
func TestFileCreationCommitsWhileDeleteWaitsIntegration(t *testing.T) {
	s, db := concurrencyTestServer(t)
	admin := deleteArtifactTestUser(t, db, "admin")
	artifact := deleteArtifactTestArtifact(t, db, "/synthetic-race-create-first")

	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	t.Cleanup(func() { _ = tx.Rollback().Error })
	lockArtifactRow(t, tx, artifact.ID, "SHARE")
	file := model.FileObject{ArtifactID: artifact.ID, OriginalFilename: "in-flight.bin", SizeBytes: 1}
	if err := tx.Create(&file).Error; err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("currentUser", admin)
		c.Next()
	})
	router.DELETE("/catalog/artifacts/:id", s.requireRoles("admin"), s.deleteArtifact)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/catalog/artifacts/"+artifact.ID, nil))
		done <- response
	}()

	waitForBlocked(t, done)
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}

	response := awaitResponse(t, done)
	if response.Code != http.StatusConflict {
		t.Fatalf("delete after create status=%d body=%s", response.Code, response.Body.String())
	}
	var stored model.Artifact
	if err := db.Unscoped().First(&stored, "id = ?", artifact.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.DeletedAt.Valid {
		t.Fatal("artifact was deleted while a file was being created")
	}
}
