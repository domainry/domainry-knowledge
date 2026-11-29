package monitoring

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/domainry/domainry-knowledge/internal/monitoringmodel"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
)

type monitoringPersistenceStub struct {
	snapshot monitoringmodel.PersistenceSnapshot
}

func (stub monitoringPersistenceStub) KnowledgeMonitoringSnapshot(context.Context, string, time.Time) (monitoringmodel.PersistenceSnapshot, error) {
	return stub.snapshot, nil
}

type traceDetailPersistenceStub struct {
	monitoringPersistenceStub
	request   monitoringcontract.TraceDetailRequest
	principal monitoringcontract.TraceDetailPrincipal
}

func (stub *traceDetailPersistenceStub) KnowledgeTraceDetail(_ context.Context, request monitoringcontract.TraceDetailRequest, principal monitoringcontract.TraceDetailPrincipal) (monitoringcontract.TraceDetail, error) {
	stub.request, stub.principal = request, principal
	content := json.RawMessage(`{"state":"indexing"}`)
	digest := sha256.Sum256(content)
	return monitoringcontract.TraceDetail{
		ContractVersion: monitoringcontract.TraceDetailContractVersion,
		Owner:           request.Owner, OwnerExecutionID: request.OwnerExecutionID, ContentReference: request.ContentReference,
		SpanKind: request.SpanKind, Title: "Knowledge document pipeline", Redacted: true, RetrievedAt: time.Now().UTC(),
		Sections: []monitoringcontract.TraceDetailSection{{
			Key: "state", Label: "State", MediaType: monitoringcontract.TraceDetailMediaTypeJSON, Content: content,
			PayloadSHA256: hex.EncodeToString(digest[:]), OriginalBytes: int64(len(content)),
		}},
	}, nil
}

func TestProviderPublishesExactKnowledgeInventoryAndSharedWorkerCapacity(t *testing.T) {
	now := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	provider, err := NewProvider(Sources{
		RuntimeID: "runtime-a",
		Persistence: monitoringPersistenceStub{snapshot: monitoringmodel.PersistenceSnapshot{
			ObservedAt: now, ActiveWork: 5,
			Ingest:     monitoringmodel.QueueSnapshot{Depth: 2, OldestRunnableAt: now.Add(-time.Minute)},
			Index:      monitoringmodel.QueueSnapshot{Depth: 4, Expired: 1, OldestRunnableAt: now.Add(-2 * time.Minute)},
			IndexTotal: 100, IndexGood: 98, IndexBad: 2,
			Search:   monitoringmodel.SearchSnapshot{Window: monitoringmodel.ObservationWindow, Total: 10, Good: 9, Bad: 1, LatencyTotal: 5 * time.Second},
			Provider: monitoringmodel.SearchSnapshot{Window: monitoringmodel.ObservationWindow, Total: 10, Good: 9, Bad: 1, Failures: 1, LatencyTotal: 5 * time.Second},
		}},
		Runtime: func() monitoringmodel.RuntimeSnapshot {
			return monitoringmodel.RuntimeSnapshot{
				WorkerRunning: true, WorkerSlots: 8, KnowledgeConfigured: true, SecurityConfigured: true,
				ObjectStorage: monitoringmodel.ObjectStorageSnapshot{Configured: true, Known: true, Current: 50, Limit: 100},
			}
		},
	}, "module")
	if err != nil {
		t.Fatal(err)
	}
	provider.now = func() time.Time { return now }
	descriptor := provider.Descriptor()
	if descriptor.Owner != "knowledge" || descriptor.Topology != "module" {
		t.Fatalf("unexpected descriptor: %+v", descriptor)
	}
	assertKeys(t, descriptor.CapacityKeys, []string{capacityIndexWorkers, capacityIngestWorkers, capacityModel, capacityObjectStorage, capacityVector})
	assertKeys(t, descriptor.QueueKeys, []string{queueIndex, queueIngest})
	assertKeys(t, descriptor.DependencyKeys, []string{dependencyModelProvider, dependencyObjectStore, dependencyVectorStore})
	assertKeys(t, descriptor.SLOKeys, []string{sloIndexCompletion, sloSearchLatency})
	assertKeys(t, descriptor.ControlKeys, []string{controlPause, controlResume, controlRetry})

	observation, err := provider.Observe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = observation.Validate(); err != nil {
		t.Fatalf("invalid observation: %v\n%+v", err, observation)
	}
	indexWorkers, ingestWorkers := observation.Capacities[0], observation.Capacities[1]
	if indexWorkers.Current == nil || ingestWorkers.Current == nil || *indexWorkers.Current != 5 || *ingestWorkers.Current != 5 || *indexWorkers.ConfiguredLimit != 8 || *ingestWorkers.ConfiguredLimit != 8 {
		t.Fatalf("ingest/index invented separate pools: index=%+v ingest=%+v", indexWorkers, ingestWorkers)
	}
	if observation.Queues[0].State != monitoringcontract.QueueStateNotConverging || observation.Status != monitoringcontract.OwnerStatusDegraded {
		t.Fatalf("expired index lease was not surfaced: %+v", observation)
	}
	if observation.Capacities[2].Meta.Availability != monitoringcontract.AvailabilityUnknown || observation.Capacities[4].Meta.Availability != monitoringcontract.AvailabilityUnknown {
		t.Fatalf("opaque model/vector capacity was fabricated: %+v", observation.Capacities)
	}
}

func assertKeys(t *testing.T, actual, expected []string) {
	t.Helper()
	if len(actual) != len(expected) {
		t.Fatalf("keys mismatch: got=%v want=%v", actual, expected)
	}
	for index := range expected {
		if actual[index] != expected[index] {
			t.Fatalf("keys mismatch: got=%v want=%v", actual, expected)
		}
	}
}

func TestProviderKeepsUnconfiguredDependenciesExplicit(t *testing.T) {
	now := time.Now().UTC()
	provider, err := NewProvider(Sources{RuntimeID: "runtime-a", Persistence: monitoringPersistenceStub{snapshot: monitoringmodel.PersistenceSnapshot{Search: monitoringmodel.SearchSnapshot{Window: monitoringmodel.ObservationWindow}, Provider: monitoringmodel.SearchSnapshot{Window: monitoringmodel.ObservationWindow}}}, Runtime: func() monitoringmodel.RuntimeSnapshot { return monitoringmodel.RuntimeSnapshot{} }}, "saas")
	if err != nil {
		t.Fatal(err)
	}
	provider.now = func() time.Time { return now }
	observation, err := provider.Observe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if observation.Descriptor.Topology != "saas" || observation.Dependencies[0].State != monitoringcontract.DependencyNotConfigured || observation.Dependencies[1].State != monitoringcontract.DependencyNotConfigured || observation.Dependencies[2].State != monitoringcontract.DependencyNotConfigured {
		t.Fatalf("unconfigured dependencies were not explicit: %+v", observation.Dependencies)
	}
}

func TestProviderRoutesTraceDetailOnlyToKnowledgeSource(t *testing.T) {
	source := &traceDetailPersistenceStub{}
	provider, err := NewProvider(Sources{RuntimeID: "runtime-a", Persistence: source}, "module")
	if err != nil {
		t.Fatal(err)
	}
	attempt := 1
	request := monitoringcontract.TraceDetailRequest{
		ContractVersion: monitoringcontract.TraceDetailContractVersion, Owner: ownerKnowledge, OwnerExecutionID: "knowledgedocument-1",
		ContentReference: "document:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SpanKind:         "knowledge", OperationKey: monitoringmodel.KnowledgeDocumentProcessOperation, Attempt: &attempt,
	}
	principal := monitoringcontract.TraceDetailPrincipal{WorkspaceID: "workspace-a", SubjectID: "operator", RequestID: "0123456789abcdef0123456789abcdef"}
	detail, err := provider.ResolveTraceDetail(t.Context(), request, principal)
	if err != nil || detail.OwnerExecutionID != request.OwnerExecutionID {
		t.Fatalf("detail=%+v err=%v", detail, err)
	}
	if source.request != request || source.principal != principal {
		t.Fatalf("source request=%+v principal=%+v", source.request, source.principal)
	}
	request.Owner = "scheduler"
	if _, err = provider.ResolveTraceDetail(t.Context(), request, principal); monitoringcontract.TraceDetailErrorCodeOf(err) != monitoringcontract.TraceDetailErrorInvalid {
		t.Fatalf("foreign owner err=%v", err)
	}
}
