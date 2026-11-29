package store

import (
	"context"
	"database/sql"
	"time"

	knowledgesdk "github.com/domainry/domainry-knowledge-sdk"
	"github.com/domainry/domainry-knowledge-sdk/persistence"
	"github.com/domainry/domainry-knowledge/internal/monitoringmodel"
	"github.com/domainry/domainry-orm/query"
)

func (s *Store) insertKnowledgePageProjectionJob(ctx context.Context, tx *sql.Tx, job pageProjectionJob) (returnErr error) {
	executionID := monitoringmodel.ExecutionID("page", job.Actor.RuntimeID, job.Actor.WorkspaceID, job.PageID)
	producer, span := monitoringmodel.StartProducerSpan(ctx, monitoringmodel.KnowledgePageProjectionEnqueueOperation, "page", executionID)
	defer func() { monitoringmodel.FinishSpan(span, "enqueued", "", returnErr) }()
	traceContext, err := monitoringmodel.CaptureTraceContext(producer, executionID)
	if err != nil {
		return err
	}
	statement, args, err := query.NewInsertBuilder(s.store.Renderer(), knowledgePageProjectionJobTable).
		Columns("scope_key", "page_id", "library_id", "runtime_id", "version", "not_before", "lease_until", "fence", "trace_context", "payload_json").
		Values(libraryScope(job.Actor), job.PageID, job.LibraryID, job.Actor.RuntimeID, job.Version, job.NotBefore.UnixMilli(), 0, 0, traceContext, conversationJSON(job)).Build()
	if err = conversationExec(ctx, tx, statement, args, err); err != nil {
		return err
	}
	statement, args, err = query.NewUpdateBuilder(s.store.Renderer(), knowledgePageTable).
		Set("workspace_id", job.Actor.WorkspaceID).Set("trace_execution_id", executionID).
		Where(pageScope(job.Actor, job.PageID)).Build()
	return conversationCAS(ctx, tx, statement, args, err)
}

func (s *Store) KnowledgeDocumentTraceWork(ctx context.Context, lease persistence.KnowledgeDocumentLease) (monitoringmodel.TraceWork, error) {
	predicate := documentScope(documentLeaseAuthority(lease), lease.DocumentID)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), knowledgeDocumentJobTable).
		Columns("trace_context", "not_before", "fence").Where(predicate).Limit(1).Build()
	if err != nil {
		return monitoringmodel.TraceWork{}, err
	}
	var traceContext string
	var notBefore, fence int64
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&traceContext, &notBefore, &fence); err != nil {
		return monitoringmodel.TraceWork{}, err
	}
	if fence != lease.Token {
		return monitoringmodel.TraceWork{}, conversationError("conflict", "document_lease_lost")
	}
	statement, args, err = query.NewSelectBuilder(s.store.Renderer(), knowledgeDocumentTable).
		Columns("workspace_id", "trace_execution_id", "trace_attempt").Where(predicate).Limit(1).Build()
	if err != nil {
		return monitoringmodel.TraceWork{}, err
	}
	var workspaceID, executionID string
	var attempt int
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&workspaceID, &executionID, &attempt); err != nil {
		return monitoringmodel.TraceWork{}, err
	}
	if workspaceID != lease.WorkspaceID || executionID == "" || attempt < 1 {
		return monitoringmodel.TraceWork{}, conversationError("unavailable", "document_trace_invalid")
	}
	return monitoringmodel.TraceWork{ExecutionID: executionID, TraceContext: traceContext, Attempt: attempt, DueAt: traceDueAt(notBefore)}, nil
}

func (s *Store) KnowledgePageProjectionTraceWork(ctx context.Context, lease knowledgesdk.KnowledgePageProjectionLease) (monitoringmodel.TraceWork, error) {
	predicate := pageScope(lease.Actor, lease.PageID)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), knowledgePageProjectionJobTable).
		Columns("trace_context", "not_before", "fence").Where(predicate).Limit(1).Build()
	if err != nil {
		return monitoringmodel.TraceWork{}, err
	}
	var traceContext string
	var notBefore, fence int64
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&traceContext, &notBefore, &fence); err != nil {
		return monitoringmodel.TraceWork{}, err
	}
	if fence != lease.Token {
		return monitoringmodel.TraceWork{}, conversationError("conflict", "page_projection_lease_lost")
	}
	statement, args, err = query.NewSelectBuilder(s.store.Renderer(), knowledgePageTable).
		Columns("workspace_id", "trace_execution_id", "trace_attempt").Where(predicate).Limit(1).Build()
	if err != nil {
		return monitoringmodel.TraceWork{}, err
	}
	var workspaceID, executionID string
	var attempt int
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&workspaceID, &executionID, &attempt); err != nil {
		return monitoringmodel.TraceWork{}, err
	}
	if workspaceID != lease.WorkspaceID || executionID == "" || attempt < 1 {
		return monitoringmodel.TraceWork{}, conversationError("unavailable", "page_projection_trace_invalid")
	}
	return monitoringmodel.TraceWork{ExecutionID: executionID, TraceContext: traceContext, Attempt: attempt, DueAt: traceDueAt(notBefore)}, nil
}

func traceDueAt(value int64) time.Time {
	if value <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(value).UTC()
}
