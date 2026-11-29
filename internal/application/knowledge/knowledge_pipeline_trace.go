package application

import (
	"context"

	knowledgesdk "github.com/domainry/domainry-knowledge-sdk"
	"github.com/domainry/domainry-knowledge-sdk/persistence"
	"github.com/domainry/domainry-knowledge/internal/monitoringmodel"
	"go.opentelemetry.io/otel/trace"
)

func startKnowledgeDocumentTrace(ctx context.Context, repository persistence.KnowledgeDocumentRepository, lease persistence.KnowledgeDocumentLease) (context.Context, trace.Span) {
	source, ok := repository.(monitoringmodel.DocumentTraceSource)
	if !ok {
		return ctx, nil
	}
	work, err := source.KnowledgeDocumentTraceWork(ctx, lease)
	if err != nil {
		return ctx, nil
	}
	return startKnowledgeConsumerTrace(ctx, monitoringmodel.KnowledgeDocumentProcessOperation, "document", work)
}

func startKnowledgePageProjectionTrace(ctx context.Context, repository knowledgesdk.KnowledgePageProjectionRepository, lease knowledgesdk.KnowledgePageProjectionLease) (context.Context, trace.Span) {
	source, ok := repository.(monitoringmodel.PageProjectionTraceSource)
	if !ok {
		return ctx, nil
	}
	work, err := source.KnowledgePageProjectionTraceWork(ctx, lease)
	if err != nil {
		return ctx, nil
	}
	return startKnowledgeConsumerTrace(ctx, monitoringmodel.KnowledgePageProjectionProcessOperation, "page", work)
}

func startKnowledgeConsumerTrace(ctx context.Context, operation, resourceKind string, work monitoringmodel.TraceWork) (context.Context, trace.Span) {
	return monitoringmodel.StartConsumerSpan(ctx, operation, resourceKind, work)
}
