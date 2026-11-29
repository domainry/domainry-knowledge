package monitoring

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/domainry/domainry-knowledge/internal/monitoringmodel"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
	monitoringmodulehost "github.com/domainry/domainry-monitoring-sdk/modulehost"
)

const (
	ownerKnowledge                = "knowledge"
	capacityIndexWorkers          = "knowledge.index_workers"
	capacityIngestWorkers         = "knowledge.ingest_workers"
	capacityModel                 = "knowledge.model"
	capacityObjectStorage         = "knowledge.object_storage"
	capacityVector                = "knowledge.vector"
	queueIndex                    = "knowledge.index"
	queueIngest                   = "knowledge.ingest"
	dependencyModelProvider       = "knowledge.model_provider"
	dependencyObjectStore         = "knowledge.object_store"
	dependencyVectorStore         = "knowledge.vector_store"
	sloIndexCompletion            = "knowledge.index_completion"
	sloSearchLatency              = "knowledge.search_latency"
	controlPause                  = "knowledge.pause"
	controlResume                 = "knowledge.resume"
	controlRetry                  = "knowledge.retry"
	freshnessSeconds        int64 = 30
)

type PersistenceSource interface {
	KnowledgeMonitoringSnapshot(context.Context, string, time.Time) (monitoringmodel.PersistenceSnapshot, error)
}

type TraceDetailSource interface {
	KnowledgeTraceDetail(context.Context, monitoringcontract.TraceDetailRequest, monitoringcontract.TraceDetailPrincipal) (monitoringcontract.TraceDetail, error)
}

type Sources struct {
	RuntimeID   string
	Persistence PersistenceSource
	Runtime     func() monitoringmodel.RuntimeSnapshot
}

type Provider struct {
	sources    Sources
	descriptor monitoringcontract.OwnerDescriptor
	now        func() time.Time
}

func NewProvider(sources Sources, topology string) (*Provider, error) {
	if sources.Persistence == nil || sources.RuntimeID == "" {
		return nil, fmt.Errorf("Knowledge monitoring persistence source and Runtime identity are required")
	}
	if topology != "module" && topology != "saas" {
		return nil, fmt.Errorf("Knowledge monitoring topology %q is invalid", topology)
	}
	descriptor := monitoringcontract.SealOwnerDescriptor(monitoringcontract.OwnerDescriptor{
		Owner: ownerKnowledge, Module: ownerKnowledge, Service: "domainry-knowledge", Topology: topology, FreshnessSeconds: freshnessSeconds,
		CapacityKeys:   []string{capacityIndexWorkers, capacityIngestWorkers, capacityModel, capacityObjectStorage, capacityVector},
		QueueKeys:      []string{queueIndex, queueIngest},
		DependencyKeys: []string{dependencyModelProvider, dependencyObjectStore, dependencyVectorStore},
		SLOKeys:        []string{sloIndexCompletion, sloSearchLatency},
		ControlKeys:    []string{controlPause, controlResume, controlRetry},
	})
	return &Provider{sources: sources, descriptor: descriptor, now: func() time.Time { return time.Now().UTC() }}, nil
}

func (provider *Provider) Descriptor() monitoringcontract.OwnerDescriptor { return provider.descriptor }

func (provider *Provider) ResolveTraceDetail(ctx context.Context, request monitoringcontract.TraceDetailRequest, principal monitoringcontract.TraceDetailPrincipal) (monitoringcontract.TraceDetail, error) {
	if err := request.Validate(); err != nil || request.Owner != ownerKnowledge {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorInvalid, err)
	}
	if err := principal.Validate(); err != nil {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorDenied, err)
	}
	source, ok := provider.sources.Persistence.(TraceDetailSource)
	if !ok || source == nil {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, nil)
	}
	detail, err := source.KnowledgeTraceDetail(ctx, request, principal)
	if err != nil {
		return monitoringcontract.TraceDetail{}, err
	}
	if err := detail.ValidateFor(request); err != nil {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	return detail, nil
}

func (provider *Provider) Observe(ctx context.Context) (monitoringcontract.OwnerObservation, error) {
	observedAt := provider.now().UTC()
	persistence, err := provider.sources.Persistence.KnowledgeMonitoringSnapshot(ctx, provider.sources.RuntimeID, observedAt)
	if err != nil {
		return monitoringcontract.OwnerObservation{}, err
	}
	runtime := monitoringmodel.RuntimeSnapshot{}
	if provider.sources.Runtime != nil {
		runtime = provider.sources.Runtime()
	}
	observation := monitoringcontract.OwnerObservation{
		Descriptor: provider.descriptor,
		ObservedAt: observedAt,
		Capacities: []monitoringcontract.CapacityObservation{
			workerCapacity(capacityIndexWorkers, persistence, runtime, observedAt),
			workerCapacity(capacityIngestWorkers, persistence, runtime, observedAt),
			opaqueProviderCapacity(capacityModel, "model_quota", "requests", "knowledge.model", runtime.KnowledgeConfigured),
			objectStorageCapacity(runtime.ObjectStorage, observedAt),
			opaqueProviderCapacity(capacityVector, "vector_capacity", "vectors", "knowledge.vector", runtime.KnowledgeConfigured),
		},
		Queues: []monitoringcontract.QueueObservation{
			queueObservation(queueIndex, capacityIndexWorkers, persistence.Index, observedAt),
			queueObservation(queueIngest, capacityIngestWorkers, persistence.Ingest, observedAt),
		},
		Dependencies: []monitoringcontract.DependencyObservation{
			providerDependency(dependencyModelProvider, "model_provider", runtime.KnowledgeConfigured, persistence.Provider, observedAt),
			objectStoreDependency(runtime.ObjectStorage, observedAt),
			providerDependency(dependencyVectorStore, "vector_store", runtime.KnowledgeConfigured, persistence.Provider, observedAt),
		},
		SLOInputs: []monitoringcontract.SLOInput{
			indexCompletionSLO(persistence, observedAt), searchLatencySLO(persistence.Search, observedAt),
		},
		Controls: []monitoringcontract.ControlDescriptor{
			{Key: controlPause, Label: "Pause Knowledge pipeline", Effect: "write", Risk: "medium", Permission: "knowledge.operations.pause"},
			{Key: controlResume, Label: "Resume Knowledge pipeline", Effect: "write", Risk: "medium", Permission: "knowledge.operations.resume"},
			{Key: controlRetry, Label: "Retry failed Knowledge work", Effect: "write", Risk: "high", Permission: "knowledge.operations.retry"},
		},
	}
	observation.Status = knowledgeStatus(observation)
	return observation.Normalize(), nil
}

func workerCapacity(key string, persistence monitoringmodel.PersistenceSnapshot, runtime monitoringmodel.RuntimeSnapshot, observedAt time.Time) monitoringcontract.CapacityObservation {
	if runtime.WorkerSlots <= 0 {
		return notConfiguredCapacity(key, "shared_concurrency", "workers", key)
	}
	if !runtime.WorkerRunning {
		return unknownCapacity(key, "shared_concurrency", "workers", key, "knowledge_document_worker_not_running")
	}
	// Ingest and index are stages of the same document worker. Both catalog keys
	// intentionally expose the same underlying current/limit instead of claiming
	// two independent pools and doubling executable capacity.
	return boundedCapacity(key, "shared_concurrency", "document_worker_shared_pool", "workers", key, observedAt, float64(persistence.ActiveWork), float64(runtime.WorkerSlots), .70, .90)
}

func opaqueProviderCapacity(key, kind, unit, profile string, configured bool) monitoringcontract.CapacityObservation {
	if !configured {
		return notConfiguredCapacity(key, kind, unit, profile)
	}
	return unknownCapacity(key, kind, unit, profile, "knowledge_provider_capacity_not_exposed")
}

func objectStorageCapacity(storage monitoringmodel.ObjectStorageSnapshot, observedAt time.Time) monitoringcontract.CapacityObservation {
	if !storage.Configured {
		return notConfiguredCapacity(capacityObjectStorage, "storage", "bytes", "knowledge.object_storage")
	}
	if !storage.Known || storage.Limit <= 0 || storage.Current < 0 {
		code := storage.ErrorCode
		if code == "" {
			code = "knowledge_object_storage_capacity_unavailable"
		}
		return unknownCapacity(capacityObjectStorage, "storage", "bytes", "knowledge.object_storage", code)
	}
	return boundedCapacity(capacityObjectStorage, "storage", "filesystem_volume", "bytes", "knowledge.object_storage", observedAt, float64(storage.Current), float64(storage.Limit), .75, .90)
}

func queueObservation(key, capacityKey string, snapshot monitoringmodel.QueueSnapshot, observedAt time.Time) monitoringcontract.QueueObservation {
	out := monitoringcontract.QueueObservation{
		Key: key, Owner: ownerKnowledge, Meta: monitoringcontract.AvailableMeta(observedAt, "durable_pipeline_jobs", "jobs", 0),
		Depth: monitoringcontract.Number(float64(snapshot.Depth)), CapacityKey: capacityKey, State: monitoringcontract.QueueStateStable,
	}
	if !snapshot.OldestRunnableAt.IsZero() {
		out.OldestAgeSeconds = monitoringcontract.Number(math.Max(observedAt.Sub(snapshot.OldestRunnableAt).Seconds(), 0))
	}
	if snapshot.Expired > 0 || snapshot.RecentFailureCount > 0 || snapshot.SecurityRejectCount > 0 {
		out.State = monitoringcontract.QueueStateNotConverging
	}
	return out
}

func providerDependency(key, kind string, configured bool, search monitoringmodel.SearchSnapshot, observedAt time.Time) monitoringcontract.DependencyObservation {
	if !configured {
		return monitoringcontract.DependencyObservation{Key: key, Owner: ownerKnowledge, Kind: kind, Required: true, Meta: monitoringcontract.NotConfiguredMeta("knowledge_provider", "state"), State: monitoringcontract.DependencyNotConfigured}
	}
	if search.Total == 0 {
		return monitoringcontract.DependencyObservation{Key: key, Owner: ownerKnowledge, Kind: kind, Required: true, Meta: monitoringcontract.UnknownMeta("provider_search_calls", "state", "knowledge_provider_not_observed"), State: monitoringcontract.DependencyUnknown}
	}
	errorRatio := float64(search.Failures) / float64(search.Total)
	state := monitoringcontract.DependencyAvailable
	if errorRatio > .01 {
		state = monitoringcontract.DependencyDegraded
	}
	out := monitoringcontract.DependencyObservation{
		Key: key, Owner: ownerKnowledge, Kind: kind, Required: true,
		Meta:  monitoringcontract.AvailableMeta(observedAt, "provider_search_calls", "state", int64(search.Window.Seconds())),
		State: state, ErrorRatio: monitoringcontract.Number(errorRatio),
	}
	if search.LatencyTotal > 0 {
		out.LatencySeconds = monitoringcontract.Number(search.LatencyTotal.Seconds() / float64(search.Total))
	}
	return out
}

func objectStoreDependency(storage monitoringmodel.ObjectStorageSnapshot, observedAt time.Time) monitoringcontract.DependencyObservation {
	if !storage.Configured {
		return monitoringcontract.DependencyObservation{Key: dependencyObjectStore, Owner: ownerKnowledge, Kind: "object_store", Required: true, Meta: monitoringcontract.NotConfiguredMeta("document_storage", "state"), State: monitoringcontract.DependencyNotConfigured}
	}
	if !storage.Known {
		code := storage.ErrorCode
		if code == "" {
			code = "knowledge_object_storage_not_observed"
		}
		return monitoringcontract.DependencyObservation{Key: dependencyObjectStore, Owner: ownerKnowledge, Kind: "object_store", Required: true, Meta: monitoringcontract.UnknownMeta("document_storage", "state", code), State: monitoringcontract.DependencyUnknown}
	}
	return monitoringcontract.DependencyObservation{Key: dependencyObjectStore, Owner: ownerKnowledge, Kind: "object_store", Required: true, Meta: monitoringcontract.AvailableMeta(observedAt, "filesystem_stat", "state", 0), State: monitoringcontract.DependencyAvailable}
}

func indexCompletionSLO(snapshot monitoringmodel.PersistenceSnapshot, observedAt time.Time) monitoringcontract.SLOInput {
	return monitoringcontract.SLOInput{
		Key: sloIndexCompletion, Owner: ownerKnowledge,
		Meta:      monitoringcontract.AvailableMeta(observedAt, "document_terminal_states", "documents", int64(monitoringmodel.ObservationWindow.Seconds())),
		Objective: monitoringcontract.Number(.99), Total: monitoringcontract.Number(float64(snapshot.IndexTotal)),
		Good: monitoringcontract.Number(float64(snapshot.IndexGood)), Bad: monitoringcontract.Number(float64(snapshot.IndexBad)),
	}
}

func searchLatencySLO(snapshot monitoringmodel.SearchSnapshot, observedAt time.Time) monitoringcontract.SLOInput {
	return monitoringcontract.SLOInput{
		Key: sloSearchLatency, Owner: ownerKnowledge,
		Meta:      monitoringcontract.AvailableMeta(observedAt, "search_observations", "searches", int64(snapshot.Window.Seconds())),
		Objective: monitoringcontract.Number(.95), Total: monitoringcontract.Number(float64(snapshot.Total)),
		Good: monitoringcontract.Number(float64(snapshot.Good)), Bad: monitoringcontract.Number(float64(snapshot.Bad)),
	}
}

func boundedCapacity(key, kind, source, unit, profile string, observedAt time.Time, current, limit, warning, critical float64) monitoringcontract.CapacityObservation {
	state := monitoringcontract.CapacityStateNormal
	ratio := current / limit
	if ratio >= 1 {
		state = monitoringcontract.CapacityStateExhausted
	} else if ratio >= critical {
		state = monitoringcontract.CapacityStateCritical
	} else if ratio >= warning {
		state = monitoringcontract.CapacityStateWarning
	}
	return monitoringcontract.CapacityObservation{Key: key, Owner: ownerKnowledge, ResourceKind: kind, Meta: monitoringcontract.AvailableMeta(observedAt, source, unit, 0), Current: monitoringcontract.Number(current), ConfiguredLimit: monitoringcontract.Number(limit), State: state, ThresholdProfile: profile}
}

func unknownCapacity(key, kind, unit, profile, code string) monitoringcontract.CapacityObservation {
	return monitoringcontract.CapacityObservation{Key: key, Owner: ownerKnowledge, ResourceKind: kind, Meta: monitoringcontract.UnknownMeta("knowledge_snapshot", unit, code), State: monitoringcontract.CapacityStateUnknown, ThresholdProfile: profile}
}

func notConfiguredCapacity(key, kind, unit, profile string) monitoringcontract.CapacityObservation {
	return monitoringcontract.CapacityObservation{Key: key, Owner: ownerKnowledge, ResourceKind: kind, Meta: monitoringcontract.NotConfiguredMeta("knowledge_snapshot", unit), State: monitoringcontract.CapacityStateUnknown, ThresholdProfile: profile}
}

func knowledgeStatus(observation monitoringcontract.OwnerObservation) monitoringcontract.OwnerStatus {
	status := monitoringcontract.OwnerStatusHealthy
	for _, dependency := range observation.Dependencies {
		if dependency.Required && dependency.State == monitoringcontract.DependencyUnavailable {
			return monitoringcontract.OwnerStatusUnavailable
		}
		if dependency.Required && dependency.State != monitoringcontract.DependencyAvailable && dependency.State != monitoringcontract.DependencyNotConfigured {
			status = monitoringcontract.OwnerStatusDegraded
		}
	}
	for _, capacity := range observation.Capacities {
		if capacity.Meta.Availability == monitoringcontract.AvailabilityUnknown || capacity.State == monitoringcontract.CapacityStateWarning || capacity.State == monitoringcontract.CapacityStateCritical || capacity.State == monitoringcontract.CapacityStateExhausted {
			status = monitoringcontract.OwnerStatusDegraded
		}
	}
	for _, queue := range observation.Queues {
		if queue.State == monitoringcontract.QueueStateNotConverging {
			status = monitoringcontract.OwnerStatusDegraded
		}
	}
	for _, slo := range observation.SLOInputs {
		if slo.Total != nil && slo.Bad != nil && *slo.Total > 0 && *slo.Bad / *slo.Total > .01 {
			status = monitoringcontract.OwnerStatusDegraded
		}
	}
	return status
}

var _ monitoringmodulehost.Provider = (*Provider)(nil)
var _ monitoringmodulehost.TraceDetailResolver = (*Provider)(nil)
