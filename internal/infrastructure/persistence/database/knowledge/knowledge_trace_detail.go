package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	knowledgesdk "github.com/domainry/domainry-knowledge-sdk"
	"github.com/domainry/domainry-knowledge-sdk/persistence"
	"github.com/domainry/domainry-knowledge/internal/monitoringmodel"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
	"github.com/domainry/domainry-orm/query"
)

const (
	knowledgeTraceDetailOwner    = "knowledge"
	knowledgeTraceDetailSpanKind = "knowledge"
)

func (s *Store) KnowledgeTraceDetail(ctx context.Context, request monitoringcontract.TraceDetailRequest, principal monitoringcontract.TraceDetailPrincipal) (monitoringcontract.TraceDetail, error) {
	resourceKind, process, validOperation := knowledgeTraceDetailOperation(request.OperationKey)
	if s == nil || s.store == nil || s.store.Database() == nil || s.store.Renderer() == nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, nil)
	}
	if err := request.Validate(); err != nil || request.Owner != knowledgeTraceDetailOwner || request.SpanKind != knowledgeTraceDetailSpanKind || strings.TrimSpace(request.OwnerExecutionID) == "" || request.Step != nil || !validOperation || process && request.Attempt == nil || !process && request.Attempt != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorInvalid, err)
	}
	if err := principal.Validate(); err != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorDenied, err)
	}
	if request.ContentReference != monitoringmodel.ContentReference(resourceKind, request.OwnerExecutionID) {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorNotFound, nil)
	}
	if resourceKind == "page" {
		return s.knowledgePageTraceDetail(ctx, request, principal)
	}
	return s.knowledgeDocumentTraceDetail(ctx, request, principal)
}

func (s *Store) knowledgeDocumentTraceDetail(ctx context.Context, request monitoringcontract.TraceDetailRequest, principal monitoringcontract.TraceDetailPrincipal) (monitoringcontract.TraceDetail, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), knowledgeDocumentTable).
		Columns("projection_kind", "state", "revision", "bytes", "trace_attempt", "updated_at", "payload_json").
		Where(query.And(query.Equal("workspace_id", principal.WorkspaceID), query.Equal("trace_execution_id", request.OwnerExecutionID))).Limit(1).Build()
	if err != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	var projectionKind, state string
	var revision, bytes, traceAttempt, updatedAt int64
	var raw []byte
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&projectionKind, &state, &revision, &bytes, &traceAttempt, &updatedAt, &raw); err == sql.ErrNoRows {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorNotFound, nil)
	} else if err != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	if request.Attempt != nil && (*request.Attempt < 1 || int64(*request.Attempt) > traceAttempt) {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorNotFound, nil)
	}
	var record persistence.KnowledgeDocumentRecord
	if err = unmarshalDurableJSON(raw, &record); err != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	definition, err := knowledgeTraceDetailSection("definition", "Document pipeline", map[string]any{
		"resource_kind": "document", "projection_kind": projectionKind, "bytes": bytes,
	})
	if err != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	current := map[string]any{
		"state": state, "processing_stage": record.Document.ProcessingStage, "security_status": record.Document.SecurityStatus,
		"index_status": record.Document.IndexStatus, "reindexing": record.Document.Reindexing, "content_version": record.Document.ContentVersion,
		"index_generation": record.Document.IndexGeneration, "revision": revision, "execution_count": traceAttempt,
		"error_code": record.Document.ErrorCode, "created_at": record.Document.CreatedAt.UTC(), "updated_at": time.UnixMilli(updatedAt).UTC(),
	}
	if request.Attempt != nil {
		current["requested_attempt"] = *request.Attempt
	}
	status, err := knowledgeTraceDetailSection("state", "Current durable state", current)
	if err != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	return knowledgeTraceDetailResponse(request, "Knowledge document pipeline", definition, status), nil
}

func (s *Store) knowledgePageTraceDetail(ctx context.Context, request monitoringcontract.TraceDetailRequest, principal monitoringcontract.TraceDetailPrincipal) (monitoringcontract.TraceDetail, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), knowledgePageTable).
		Columns("state", "revision", "published_version", "trace_attempt", "updated_at", "payload_json").
		Where(query.And(query.Equal("workspace_id", principal.WorkspaceID), query.Equal("trace_execution_id", request.OwnerExecutionID))).Limit(1).Build()
	if err != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	var state string
	var revision, publishedVersion, traceAttempt, updatedAt int64
	var raw []byte
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&state, &revision, &publishedVersion, &traceAttempt, &updatedAt, &raw); err == sql.ErrNoRows {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorNotFound, nil)
	} else if err != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	if request.Attempt != nil && (*request.Attempt < 1 || int64(*request.Attempt) > traceAttempt) {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorNotFound, nil)
	}
	var page knowledgesdk.KnowledgePage
	if err = unmarshalDurableJSON(raw, &page); err != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	definition, err := knowledgeTraceDetailSection("definition", "Page projection", map[string]any{
		"resource_kind": "page", "content_type": page.ContentType, "access_mode": page.AccessMode,
	})
	if err != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	current := map[string]any{
		"state": state, "projection_status": page.ProjectionStatus, "access_status": page.AccessStatus, "access_revision": page.AccessRevision,
		"published_version": publishedVersion, "revision": revision, "execution_count": traceAttempt,
		"created_at": page.CreatedAt.UTC(), "updated_at": time.UnixMilli(updatedAt).UTC(),
	}
	if request.Attempt != nil {
		current["requested_attempt"] = *request.Attempt
	}
	status, err := knowledgeTraceDetailSection("state", "Current durable state", current)
	if err != nil {
		return monitoringcontract.TraceDetail{}, knowledgeTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	return knowledgeTraceDetailResponse(request, "Knowledge page projection", definition, status), nil
}

func knowledgeTraceDetailOperation(operation string) (resourceKind string, process bool, valid bool) {
	switch strings.TrimSpace(operation) {
	case monitoringmodel.KnowledgeDocumentEnqueueOperation:
		return "document", false, true
	case monitoringmodel.KnowledgeDocumentProcessOperation:
		return "document", true, true
	case monitoringmodel.KnowledgePageProjectionEnqueueOperation:
		return "page", false, true
	case monitoringmodel.KnowledgePageProjectionProcessOperation:
		return "page", true, true
	default:
		return "", false, false
	}
}

func knowledgeTraceDetailResponse(request monitoringcontract.TraceDetailRequest, title string, sections ...monitoringcontract.TraceDetailSection) monitoringcontract.TraceDetail {
	return monitoringcontract.TraceDetail{
		ContractVersion: monitoringcontract.TraceDetailContractVersion,
		Owner:           request.Owner, OwnerExecutionID: request.OwnerExecutionID, ContentReference: request.ContentReference,
		SpanKind: request.SpanKind, Title: title, Sections: sections, Redacted: true, RetrievedAt: time.Now().UTC(),
	}
}

func knowledgeTraceDetailSection(key, label string, value any) (monitoringcontract.TraceDetailSection, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return monitoringcontract.TraceDetailSection{}, err
	}
	originalBytes, truncated := int64(len(payload)), false
	if len(payload) > monitoringcontract.TraceDetailMaxSectionBytes {
		digest := sha256.Sum256(payload)
		payload, err = json.Marshal(map[string]any{"truncated": true, "original_bytes": originalBytes, "content_sha256": hex.EncodeToString(digest[:])})
		if err != nil {
			return monitoringcontract.TraceDetailSection{}, err
		}
		truncated = true
	}
	digest := sha256.Sum256(payload)
	return monitoringcontract.TraceDetailSection{
		Key: key, Label: label, MediaType: monitoringcontract.TraceDetailMediaTypeJSON, Content: payload,
		PayloadSHA256: hex.EncodeToString(digest[:]), OriginalBytes: originalBytes, Truncated: truncated,
		RedactionLabels: []string{"document_content", "page_content", "title", "filename", "resource_identity", "actor_identity", "provider_state", "credential", "runtime_trace_context", "lease", "fencing"},
	}, nil
}

func knowledgeTraceDetailError(code monitoringcontract.TraceDetailErrorCode, err error) error {
	return monitoringcontract.NewTraceDetailError(code, err)
}
