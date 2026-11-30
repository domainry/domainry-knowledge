package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	monitoringsdk "github.com/domainry/domainry-monitoring-sdk"
)

func TestLoadConfigurationRequiresServiceToken(t *testing.T) {
	_, err := loadConfiguration(func(string) string { return "" })
	if err == nil {
		t.Fatal("expected service token validation error")
	}
}

func TestLoadConfigurationRequiresOperationsToken(t *testing.T) {
	_, err := loadConfiguration(func(key string) string {
		if key == "KNOWLEDGE_SERVICE_ACCESS_TOKEN" {
			return "service-secret"
		}
		return ""
	})
	if err == nil {
		t.Fatal("expected operations token validation error")
	}
}

func TestLoadConfigurationBuildsMinIOCompatibleS3Options(t *testing.T) {
	values := map[string]string{
		"APP_ENV":                                "production",
		"KNOWLEDGE_SERVICE_ACCESS_TOKEN":         "service-secret",
		"KNOWLEDGE_OPERATIONS_ACCESS_TOKEN":      "operations-secret",
		"KNOWLEDGE_RUNTIME_ID":                   "facility_ops",
		"KNOWLEDGE_DATABASE_DRIVER":              "postgres",
		"KNOWLEDGE_DATABASE_DSN":                 "postgres://knowledge:secret@postgres:5432/knowledge?sslmode=require",
		"KNOWLEDGE_DATABASE_SCHEMA":              "domainry_knowledge",
		"KNOWLEDGE_FILE_STORAGE_DRIVER":          "s3",
		"KNOWLEDGE_S3_REGION":                    "us-east-1",
		"KNOWLEDGE_S3_BUCKET":                    "facility-files",
		"KNOWLEDGE_S3_PREFIX":                    "facility/knowledge",
		"KNOWLEDGE_S3_ENDPOINT":                  "https://minio.example.test",
		"KNOWLEDGE_S3_FORCE_PATH_STYLE":          "true",
		"KNOWLEDGE_DOCUMENT_UPLOAD_IDLE_TIMEOUT": "2h",
	}
	config, err := loadConfiguration(func(key string) string { return values[key] })
	if err != nil {
		t.Fatal(err)
	}
	if config.RuntimeID != "facility_ops" || config.Database.Driver != "postgres" || config.Database.Schema != "domainry_knowledge" || config.FileStorage.Driver != "s3" || !config.FileStorage.ForcePathStyle {
		t.Fatalf("config=%+v", config)
	}
	if config.FileStorage.Bucket != "facility-files" || config.FileStorage.Endpoint != "https://minio.example.test" {
		t.Fatalf("storage=%+v", config.FileStorage)
	}
	if config.Knowledge.DocumentUploadIdleTimeout != 2*time.Hour {
		t.Fatalf("idle timeout=%s", config.Knowledge.DocumentUploadIdleTimeout)
	}
}

func TestLoadConfigurationRejectsLocalProductionStorage(t *testing.T) {
	values := map[string]string{
		"APP_ENV": "production", "KNOWLEDGE_SERVICE_ACCESS_TOKEN": "service-secret",
		"KNOWLEDGE_OPERATIONS_ACCESS_TOKEN": "operations-secret",
		"KNOWLEDGE_DATABASE_DRIVER":         "postgres", "KNOWLEDGE_DATABASE_DSN": "postgres://knowledge:secret@postgres:5432/knowledge?sslmode=require",
	}
	_, err := loadConfiguration(func(key string) string { return values[key] })
	if err == nil {
		t.Fatal("expected production storage validation error")
	}
}

func TestLoadConfigurationRejectsSQLiteInProduction(t *testing.T) {
	values := map[string]string{
		"APP_ENV": "production", "KNOWLEDGE_SERVICE_ACCESS_TOKEN": "service-secret",
		"KNOWLEDGE_OPERATIONS_ACCESS_TOKEN": "operations-secret",
		"KNOWLEDGE_FILE_STORAGE_DRIVER":     "s3", "KNOWLEDGE_S3_REGION": "us-east-1", "KNOWLEDGE_S3_BUCKET": "knowledge",
	}
	_, err := loadConfiguration(func(key string) string { return values[key] })
	if err == nil {
		t.Fatal("expected production database validation error")
	}
}

func TestKnowledgeSaaSHTTPHandlerKeepsOperationsOnThePublicListener(t *testing.T) {
	public := http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("X-Handler", "public")
		response.WriteHeader(http.StatusOK)
	})
	operations := http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("X-Handler", "operations")
		response.WriteHeader(http.StatusAccepted)
	})
	handler := knowledgeSaaSHTTPHandler(public, operations, nil)
	for _, test := range []struct {
		path string
		want string
		code int
	}{
		{path: "/", want: "public", code: http.StatusOK},
		{path: "/metrics", want: "operations", code: http.StatusAccepted},
		{path: monitoringsdk.InternalDescriptorPath, want: "operations", code: http.StatusAccepted},
		{path: monitoringsdk.InternalSnapshotPath, want: "operations", code: http.StatusAccepted},
	} {
		request := httptest.NewRequest(http.MethodGet, test.path, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.code || response.Header().Get("X-Handler") != test.want {
			t.Fatalf("path %s routed to %q with status %d", test.path, response.Header().Get("X-Handler"), response.Code)
		}
	}
}
