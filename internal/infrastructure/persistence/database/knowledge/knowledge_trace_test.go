package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/domainry/domainry-foundation/requestcontext"
	knowledgesdk "github.com/domainry/domainry-knowledge-sdk"
	"github.com/domainry/domainry-knowledge/internal/infrastructure/documentstorage"
	"github.com/domainry/domainry-knowledge/internal/monitoringmodel"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestKnowledgeDocumentQueueKeepsTraceOutsideLeasePayloadAndClaimsMonotonicAttempt(t *testing.T) {
	store, database := openSubjectKnowledgeStore(t)
	storage, err := documentstorage.NewFiles(filepath.Join(t.TempDir(), "documents"))
	if err != nil {
		t.Fatal(err)
	}
	authority := traceKnowledgeAuthority()
	library, err := store.CreateKnowledgeLibrary(t.Context(), traceKnowledgeLibrary(), authority)
	if err != nil {
		t.Fatal(err)
	}
	record := reserveSubjectDocument(t, store, storage, library, "trace-private-filename", authority)
	if _, err = database.ExecContext(t.Context(), `DELETE FROM _knowledge_document_jobs WHERE scope_key=? AND document_id=?`, libraryScope(authority), record.Document.ID); err != nil {
		t.Fatal(err)
	}
	recorder := storeKnowledgeTraceRecorder(t)
	traceID, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	spanID, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	producer := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled}))
	producer = requestcontext.WithOwnerExecutionID(producer, "http-request")
	if err = store.transaction(producer, func(tx *sql.Tx) error { return store.queueDocumentWork(producer, tx, record) }); err != nil {
		t.Fatal(err)
	}
	secondTraceID, _ := trace.TraceIDFromHex("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	secondSpanID, _ := trace.SpanIDFromHex("bbbbbbbbbbbbbbbb")
	wake := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: secondTraceID, SpanID: secondSpanID, TraceFlags: trace.FlagsSampled}))
	if err = store.transaction(wake, func(tx *sql.Tx) error { return store.queueDocumentWork(wake, tx, record) }); err != nil {
		t.Fatal(err)
	}
	var traceContext, payload, workspaceID, executionID string
	var traceAttempt int
	if err = database.QueryRowContext(t.Context(), `SELECT trace_context,payload_json FROM _knowledge_document_jobs WHERE scope_key=? AND document_id=?`, libraryScope(authority), record.Document.ID).Scan(&traceContext, &payload); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), `SELECT workspace_id,trace_execution_id,trace_attempt FROM _knowledge_documents WHERE scope_key=? AND document_id=?`, libraryScope(authority), record.Document.ID).Scan(&workspaceID, &executionID, &traceAttempt); err != nil {
		t.Fatal(err)
	}
	if workspaceID != authority.WorkspaceID || executionID != monitoringmodel.ExecutionID("document", authority.RuntimeID, authority.WorkspaceID, record.Document.ID) || traceAttempt != 0 || !strings.Contains(traceContext, traceID.String()) || strings.Contains(traceContext, secondTraceID.String()) || !strings.Contains(traceContext, executionID) {
		t.Fatalf("workspace=%q execution=%q attempt=%d trace=%s", workspaceID, executionID, traceAttempt, traceContext)
	}
	if strings.Contains(payload, traceID.String()) || strings.Contains(payload, executionID) || strings.Contains(payload, "_telemetry") {
		t.Fatalf("framework trace leaked into lease payload: %s", payload)
	}
	lease, claimed, err := store.ClaimKnowledgeDocumentWork(t.Context(), authority.RuntimeID, "trace-worker", time.Now().UTC(), time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim=%t lease=%+v err=%v", claimed, lease, err)
	}
	work, err := store.KnowledgeDocumentTraceWork(t.Context(), lease)
	if err != nil || work.ExecutionID != executionID || work.Attempt != 1 || !strings.Contains(work.TraceContext, traceID.String()) {
		t.Fatalf("trace work=%+v err=%v", work, err)
	}
	ended := recorder.Ended()
	if len(ended) != 2 || ended[0].Name() != monitoringmodel.KnowledgeDocumentEnqueueOperation || ended[0].SpanKind() != trace.SpanKindProducer || ended[0].Parent().TraceID() != traceID || ended[1].Parent().TraceID() != secondTraceID {
		t.Fatalf("producer spans=%+v", ended)
	}
}

func TestKnowledgeDocumentTraceDetailIsWorkspaceScopedAndRedacted(t *testing.T) {
	store, _ := openSubjectKnowledgeStore(t)
	storage, err := documentstorage.NewFiles(filepath.Join(t.TempDir(), "documents"))
	if err != nil {
		t.Fatal(err)
	}
	authority := traceKnowledgeAuthority()
	library, err := store.CreateKnowledgeLibrary(t.Context(), traceKnowledgeLibrary(), authority)
	if err != nil {
		t.Fatal(err)
	}
	record := reserveSubjectDocument(t, store, storage, library, "credential-secret-filename", authority)
	lease, claimed, err := store.ClaimKnowledgeDocumentWork(t.Context(), authority.RuntimeID, "secret-worker", time.Now().UTC(), time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim=%t lease=%+v err=%v", claimed, lease, err)
	}
	executionID := monitoringmodel.ExecutionID("document", authority.RuntimeID, authority.WorkspaceID, record.Document.ID)
	if _, err = store.store.Database().ExecContext(t.Context(), `DELETE FROM _knowledge_document_jobs WHERE scope_key=? AND document_id=?`, libraryScope(authority), record.Document.ID); err != nil {
		t.Fatal(err)
	}
	attempt := 1
	request := monitoringcontract.TraceDetailRequest{ContractVersion: monitoringcontract.TraceDetailContractVersion, Owner: "knowledge", OwnerExecutionID: executionID, ContentReference: monitoringmodel.ContentReference("document", executionID), SpanKind: "knowledge", OperationKey: monitoringmodel.KnowledgeDocumentProcessOperation, Attempt: &attempt}
	principal := monitoringcontract.TraceDetailPrincipal{WorkspaceID: authority.WorkspaceID, SubjectID: "operator", RequestID: "0123456789abcdef0123456789abcdef"}
	detail, err := store.KnowledgeTraceDetail(t.Context(), request, principal)
	if err != nil || detail.ValidateFor(request) != nil {
		t.Fatalf("detail=%+v err=%v", detail, err)
	}
	encoded, _ := json.Marshal(detail)
	text := string(encoded)
	for _, forbidden := range []string{"credential-secret-filename", record.Document.ID, library.ID, authority.WorkspaceID, authority.UserID, record.RemoteID, record.BodyRef, record.Document.SHA256, "secret-worker", `"payload_json":`, `"trace_context":`, `"lease_until":`, `"fence":`} {
		if forbidden != "" && strings.Contains(text, forbidden) {
			t.Fatalf("private/internal value %q escaped into detail: %s", forbidden, text)
		}
	}
	for _, required := range []string{"processing_stage", "security_status", "execution_count", "requested_attempt"} {
		if !strings.Contains(text, required) {
			t.Fatalf("authorized evidence %q missing: %s", required, text)
		}
	}
	foreign := principal
	foreign.WorkspaceID = "workspace-b"
	if _, err = store.KnowledgeTraceDetail(t.Context(), request, foreign); monitoringcontract.TraceDetailErrorCodeOf(err) != monitoringcontract.TraceDetailErrorNotFound {
		t.Fatalf("cross-workspace lookup err=%v", err)
	}
	request.ContentReference = monitoringmodel.ContentReference("document", "invented")
	if _, err = store.KnowledgeTraceDetail(t.Context(), request, principal); monitoringcontract.TraceDetailErrorCodeOf(err) != monitoringcontract.TraceDetailErrorNotFound {
		t.Fatalf("forged reference err=%v", err)
	}
}

func TestKnowledgePageProjectionTraceDetailSurvivesJobCompletionBoundary(t *testing.T) {
	store, authority, library, page := pageFixture(t)
	page = savePageFixture(t, store, authority, library, page, "trace-page-save", "private-page-title", "private page content")
	page = publishPageFixture(t, store, authority, library, page, "trace-page-publish")
	work, claimed, err := store.ClaimKnowledgePageProjection(t.Context(), authority.RuntimeID, "page-secret-worker", time.Now().UTC().Add(time.Second), time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim=%t work=%+v err=%v", claimed, work, err)
	}
	executionID := monitoringmodel.ExecutionID("page", authority.RuntimeID, authority.WorkspaceID, page.Page.ID)
	if _, err = store.store.Database().ExecContext(t.Context(), `DELETE FROM _knowledge_page_projection_jobs WHERE scope_key=? AND page_id=?`, libraryScope(authority), page.Page.ID); err != nil {
		t.Fatal(err)
	}
	attempt := 1
	request := monitoringcontract.TraceDetailRequest{ContractVersion: monitoringcontract.TraceDetailContractVersion, Owner: "knowledge", OwnerExecutionID: executionID, ContentReference: monitoringmodel.ContentReference("page", executionID), SpanKind: "knowledge", OperationKey: monitoringmodel.KnowledgePageProjectionProcessOperation, Attempt: &attempt}
	principal := monitoringcontract.TraceDetailPrincipal{WorkspaceID: authority.WorkspaceID, SubjectID: "operator", RequestID: "0123456789abcdef0123456789abcdef"}
	detail, err := store.KnowledgeTraceDetail(t.Context(), request, principal)
	if err != nil || detail.ValidateFor(request) != nil {
		t.Fatalf("detail=%+v err=%v", detail, err)
	}
	encoded, _ := json.Marshal(detail)
	text := string(encoded)
	for _, forbidden := range []string{"private-page-title", "private page content", page.Page.ID, library.ID, authority.UserID, "page-secret-worker", `"payload_json":`, `"trace_context":`} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("private/internal value %q escaped into detail: %s", forbidden, text)
		}
	}
	for _, required := range []string{"projection_status", "access_status", "published_version", "execution_count"} {
		if !strings.Contains(text, required) {
			t.Fatalf("authorized evidence %q missing: %s", required, text)
		}
	}
	section, err := knowledgeTraceDetailSection("state", "State", map[string]any{"value": strings.Repeat("x", monitoringcontract.TraceDetailMaxSectionBytes+1)})
	if err != nil || !section.Truncated || section.Validate() != nil {
		t.Fatalf("bounded section=%+v err=%v", section, err)
	}
}

func traceKnowledgeAuthority() knowledgesdk.Authority {
	return knowledgesdk.Authority{Known: true, RuntimeID: "runtime-a", WorkspaceID: "workspace-a", UserID: "alice", RoleKey: "manager"}
}

func traceKnowledgeLibrary() knowledgesdk.KnowledgeLibraryCreate {
	return knowledgesdk.KnowledgeLibraryCreate{ClientID: "trace-library", Kind: "shared", Name: "Trace Library"}
}

func storeKnowledgeTraceRecorder(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	previous := otel.GetTracerProvider()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(t.Context())
		otel.SetTracerProvider(previous)
	})
	return recorder
}
