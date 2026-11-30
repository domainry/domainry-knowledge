package store

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/domainry/domainry-foundation/telemetry"
	knowledgesdk "github.com/domainry/domainry-knowledge-sdk"
	"github.com/domainry/domainry-knowledge-sdk/persistence"
	application "github.com/domainry/domainry-knowledge/internal/application/knowledge"
	"github.com/domainry/domainry-knowledge/internal/infrastructure/documentstorage"
	"go.opentelemetry.io/otel"
)

func TestKnowledgeTraceHTTPAcceptance(t *testing.T) {
	if os.Getenv("KNOWLEDGE_MONITORING_TRACE_ACCEPTANCE") != "1" {
		t.Skip("set KNOWLEDGE_MONITORING_TRACE_ACCEPTANCE=1 to export the trace acceptance run")
	}
	endpoint := strings.TrimSpace(os.Getenv("KNOWLEDGE_MONITORING_OTLP_ENDPOINT"))
	if endpoint == "" {
		t.Fatal("KNOWLEDGE_MONITORING_OTLP_ENDPOINT is required")
	}
	previousProvider := otel.GetTracerProvider()
	shutdown, err := telemetry.Initialize(t.Context(), telemetry.Config{
		ServiceName: "domainry-knowledge", ServiceVersion: "trace-acceptance",
		Exporter: telemetry.ExporterOTLPHTTP, Endpoint: endpoint, Insecure: true, SampleRatio: 1, ExportTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if shutdownErr := shutdown(context.Background()); shutdownErr != nil {
			t.Error(shutdownErr)
		}
		otel.SetTracerProvider(previousProvider)
	}()

	subject, database := openSubjectKnowledgeStore(t)
	storage, err := documentstorage.NewFiles(filepath.Join(t.TempDir(), "documents"))
	if err != nil {
		t.Fatal(err)
	}
	authority := traceKnowledgeAuthority()
	library, err := subject.CreateKnowledgeLibrary(t.Context(), traceKnowledgeLibrary(), authority)
	if err != nil {
		t.Fatal(err)
	}
	var documentID string
	handler := telemetry.HTTPRoute("POST /knowledge/v1/documents", http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body := []byte("knowledge trace acceptance content")
		sourceID := conversationHash([]string{"source", library.ID})
		scope := knowledgesdk.KnowledgeDocumentStorageScope{RuntimeID: authority.RuntimeID, WorkspaceID: authority.WorkspaceID, LibraryID: library.ID}
		if activateErr := subject.ActivateKnowledgeDocumentSource(request.Context(), scope, sourceID); activateErr != nil {
			http.Error(writer, activateErr.Error(), http.StatusInternalServerError)
			return
		}
		record, reserveErr := subject.ReserveKnowledgeDocument(request.Context(), persistence.KnowledgeDocumentReserve{
			LibraryID: library.ID, ClientID: "trace-acceptance", Filename: "trace-acceptance.txt", ContentType: "text/plain",
			SHA256: knowledgeTestDigest(body), Bytes: int64(len(body)), SourceID: sourceID,
		}, authority)
		if reserveErr != nil {
			http.Error(writer, reserveErr.Error(), http.StatusInternalServerError)
			return
		}
		reference, putErr := storage.PutKnowledgeDocumentContent(request.Context(), scope, record.Document.ID, record.Document.SHA256, int64(len(body)), bytes.NewReader(body))
		if putErr != nil {
			http.Error(writer, putErr.Error(), http.StatusInternalServerError)
			return
		}
		record, commitErr := subject.CommitKnowledgeDocumentContent(request.Context(), record.Document.ID, record.Document.Revision, reference, authority)
		if commitErr != nil {
			http.Error(writer, commitErr.Error(), http.StatusInternalServerError)
			return
		}
		documentID = record.Document.ID
		writer.WriteHeader(http.StatusAccepted)
	}))
	server := httptest.NewServer(telemetry.HTTPServerMiddleware(telemetry.HTTPServerConfig{
		TracerName: "github.com/domainry/domainry-knowledge/acceptance", ListenerGroup: "acceptance",
	}, handler))
	defer server.Close()

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/knowledge/v1/documents", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusAccepted || documentID == "" {
		t.Fatalf("knowledge HTTP status=%d document_id=%q", response.StatusCode, documentID)
	}
	lease, claimed, err := subject.ClaimKnowledgeDocumentWork(t.Context(), authority.RuntimeID, "trace-acceptance-worker", time.Now().UTC(), time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim=%t lease=%+v err=%v", claimed, lease, err)
	}
	worker := application.NewService(subject, authority.RuntimeID, application.Options{}, nil)
	if err = worker.ProcessKnowledgeDocument(t.Context(), subject, lease); err != nil {
		t.Fatal(err)
	}
	var executionID, traceContext string
	var attempt int
	if err = database.QueryRowContext(t.Context(), `SELECT d.trace_execution_id,d.trace_attempt,j.trace_context FROM _knowledge_documents d JOIN _knowledge_document_jobs j ON j.scope_key=d.scope_key AND j.document_id=d.document_id WHERE d.document_id=?`, documentID).Scan(&executionID, &attempt, &traceContext); err != nil {
		t.Fatal(err)
	}
	traceID := strings.TrimSpace(response.Header.Get(telemetry.RequestIDHeader))
	if len(traceID) != 32 || executionID == "" || attempt != 1 || !strings.Contains(traceContext, traceID) {
		t.Fatalf("trace=%q execution=%q attempt=%d trace_context=%q", traceID, executionID, attempt, traceContext)
	}
	t.Logf("monitoring trace acceptance trace_id=%s execution_id=%s attempt=%d", traceID, executionID, attempt)
}
