package application

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/domainry/domainry-foundation/requestcontext"
	"github.com/domainry/domainry-foundation/telemetry"
	"github.com/domainry/domainry-knowledge/internal/monitoringmodel"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestKnowledgeConsumerTraceContinuesDurableProducerWithSafeSelector(t *testing.T) {
	recorder := knowledgeTraceRecorder(t)
	traceID, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	spanID, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	executionID := monitoringmodel.ExecutionID("document", "runtime-a", "workspace-a", "document-secret")
	producer := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled}))
	producer = requestcontext.WithOwnerExecutionID(producer, executionID)
	durable, err := json.Marshal(telemetry.CaptureAsyncLink(producer))
	if err != nil {
		t.Fatal(err)
	}
	_, span := startKnowledgeConsumerTrace(t.Context(), monitoringmodel.KnowledgeDocumentProcessOperation, "document", monitoringmodel.TraceWork{
		ExecutionID: executionID, TraceContext: string(durable), Attempt: 2, DueAt: time.Now().Add(-time.Second),
	})
	monitoringmodel.FinishSpan(span, "indexed", "", nil)
	ended := recorder.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans=%d", len(ended))
	}
	observed := ended[0]
	if observed.Name() != monitoringmodel.KnowledgeDocumentProcessOperation || observed.SpanKind() != trace.SpanKindConsumer || observed.Parent().TraceID() != traceID || observed.Parent().SpanID() != spanID {
		t.Fatalf("span name=%q kind=%v parent=%v", observed.Name(), observed.SpanKind(), observed.Parent())
	}
	attributes := knowledgeTraceAttributes(observed.Attributes())
	if attributes["domainry.execution_id"] != executionID || attributes["domainry.content.reference"] != monitoringmodel.ContentReference("document", executionID) || attributes["domainry.attempt"] != int64(2) || attributes["domainry.outcome"] != "indexed" {
		t.Fatalf("attributes=%v", attributes)
	}
	for _, forbidden := range []string{"document-secret", "payload", "filename", "content", "trace_context"} {
		for key, value := range attributes {
			if key == forbidden || value == forbidden {
				t.Fatalf("private value %q escaped into span: %v", forbidden, attributes)
			}
		}
	}
}

func knowledgeTraceRecorder(t *testing.T) *tracetest.SpanRecorder {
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

func knowledgeTraceAttributes(values []attribute.KeyValue) map[string]any {
	out := make(map[string]any, len(values))
	for _, value := range values {
		out[string(value.Key)] = value.Value.AsInterface()
	}
	return out
}
