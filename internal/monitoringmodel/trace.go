package monitoringmodel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/domainry/domainry-foundation/requestcontext"
	"github.com/domainry/domainry-foundation/telemetry"
	knowledgesdk "github.com/domainry/domainry-knowledge-sdk"
	"github.com/domainry/domainry-knowledge-sdk/persistence"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	KnowledgeDocumentEnqueueOperation       = "knowledge.document.enqueue"
	KnowledgeDocumentProcessOperation       = "knowledge.document.process"
	KnowledgePageProjectionEnqueueOperation = "knowledge.page.projection.enqueue"
	KnowledgePageProjectionProcessOperation = "knowledge.page.projection.process"
)

var traceErrorCodePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

type TraceWork struct {
	ExecutionID  string
	TraceContext string
	Attempt      int
	DueAt        time.Time
}

type DocumentTraceSource interface {
	KnowledgeDocumentTraceWork(context.Context, persistence.KnowledgeDocumentLease) (TraceWork, error)
}

type PageProjectionTraceSource interface {
	KnowledgePageProjectionTraceWork(context.Context, knowledgesdk.KnowledgePageProjectionLease) (TraceWork, error)
}

func ExecutionID(kind, runtimeID, workspaceID, resourceID string) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(runtimeID) + "\x00" + strings.TrimSpace(workspaceID) + "\x00" + strings.TrimSpace(kind) + "\x00" + strings.TrimSpace(resourceID)))
	prefix := "knowledge" + strings.ReplaceAll(strings.TrimSpace(kind), "_", "") + "_"
	return prefix + hex.EncodeToString(digest[:])
}

func ContentReference(kind, executionID string) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(executionID)))
	return strings.TrimSpace(kind) + ":" + hex.EncodeToString(digest[:])
}

func CaptureTraceContext(ctx context.Context, executionID string) (string, error) {
	ctx = requestcontext.WithOwnerExecutionID(ctx, strings.TrimSpace(executionID))
	payload, err := json.Marshal(telemetry.CaptureAsyncLink(ctx))
	if err != nil {
		return "", err
	}
	return string(payload), nil
}

func ParseTraceContext(raw string) telemetry.AsyncLink {
	var payload map[string]any
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &payload) != nil {
		return telemetry.AsyncLink{}
	}
	return telemetry.ParseAsyncLink(payload)
}

func StartProducerSpan(ctx context.Context, operation, resourceKind, executionID string) (context.Context, trace.Span) {
	ctx = requestcontext.WithOwnerExecutionID(ctx, executionID)
	return otel.Tracer("github.com/domainry/domainry-knowledge/pipeline").Start(ctx, operation,
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(
			attribute.String("domainry.owner", "knowledge"),
			attribute.String("domainry.module", "knowledge"),
			attribute.String("domainry.operation.key", operation),
			attribute.String("domainry.operation.kind", "enqueue"),
			attribute.String("domainry.span.kind", "knowledge"),
			attribute.String("domainry.execution_id", executionID),
			attribute.String("domainry.content.reference", ContentReference(resourceKind, executionID)),
		),
	)
}

func StartConsumerSpan(ctx context.Context, operation, resourceKind string, work TraceWork) (context.Context, trace.Span) {
	link := ParseTraceContext(work.TraceContext)
	if link.OwnerExecutionID == "" {
		link.OwnerExecutionID = work.ExecutionID
	}
	wait := time.Duration(0)
	if !work.DueAt.IsZero() {
		wait = time.Since(work.DueAt)
		if wait < 0 {
			wait = 0
		}
	}
	return telemetry.StartAsyncSpan(ctx, "github.com/domainry/domainry-knowledge/pipeline", operation, link,
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("domainry.owner", "knowledge"),
			attribute.String("domainry.module", "knowledge"),
			attribute.String("domainry.operation.key", operation),
			attribute.String("domainry.operation.kind", "execute"),
			attribute.String("domainry.span.kind", "knowledge"),
			attribute.String("domainry.execution_id", work.ExecutionID),
			attribute.String("domainry.content.reference", ContentReference(resourceKind, work.ExecutionID)),
			attribute.Int("domainry.attempt", work.Attempt),
			attribute.Float64("domainry.queue.wait_ms", float64(wait)/float64(time.Millisecond)),
		),
	)
}

func FinishSpan(span trace.Span, outcome, errorCode string, err error) {
	if span == nil {
		return
	}
	outcome = strings.TrimSpace(outcome)
	if outcome == "" {
		outcome = "completed"
	}
	if err != nil || strings.TrimSpace(errorCode) != "" {
		outcome = "error"
		if strings.TrimSpace(errorCode) == "" {
			errorCode = TraceErrorCode(err)
		}
		span.SetStatus(codes.Error, errorCode)
		span.SetAttributes(attribute.String("domainry.error.code", errorCode), attribute.String("domainry.error.kind", "knowledge_pipeline"))
	}
	span.SetAttributes(attribute.String("domainry.outcome", outcome))
	span.End()
}

func TraceErrorCode(err error) string {
	code := "knowledge.pipeline_failed"
	if err == nil {
		return code
	}
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) {
		candidate := strings.TrimSpace(coded.ErrorCode())
		if traceErrorCodePattern.MatchString(candidate) {
			return candidate
		}
	}
	return code
}
