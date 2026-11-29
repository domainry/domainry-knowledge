package application

import (
	"context"
	"time"

	"github.com/domainry/domainry-knowledge/internal/monitoringmodel"
)

type knowledgeSearchRecorder interface {
	RecordKnowledgeSearch(time.Duration, error)
	RecordKnowledgeProviderCall(time.Duration, error)
}

func beginKnowledgeProviderObservation(repository any) func(error) {
	recorder, ok := repository.(knowledgeSearchRecorder)
	if !ok {
		return func(error) {}
	}
	started := time.Now()
	return func(err error) { recorder.RecordKnowledgeProviderCall(time.Since(started), err) }
}

type knowledgeSearchObservationKey struct{}

func beginKnowledgeSearchObservation(ctx context.Context, repository any) (context.Context, func(error)) {
	if ctx.Value(knowledgeSearchObservationKey{}) != nil {
		return ctx, func(error) {}
	}
	recorder, ok := repository.(knowledgeSearchRecorder)
	if !ok {
		return ctx, func(error) {}
	}
	started := time.Now()
	ctx = context.WithValue(ctx, knowledgeSearchObservationKey{}, struct{}{})
	return ctx, func(err error) { recorder.RecordKnowledgeSearch(time.Since(started), err) }
}

func (s *Service) MonitoringRuntimeSnapshot() monitoringmodel.RuntimeSnapshot {
	snapshot := monitoringmodel.RuntimeSnapshot{
		WorkerSlots:         int64(knowledgeDocumentWorkerConcurrency),
		KnowledgeConfigured: s.options.Knowledge != nil || len(s.options.LibraryKnowledge) > 0 || s.options.KnowledgeDatasources != nil,
		SecurityConfigured:  s.options.DocumentSecurity != nil,
		ObjectStorage: monitoringmodel.ObjectStorageSnapshot{
			Configured: s.options.DocumentStorage != nil,
			ErrorCode:  "knowledge_object_storage_capacity_unavailable",
		},
	}
	if source, ok := s.options.DocumentStorage.(monitoringmodel.ObjectStorageSource); ok {
		snapshot.ObjectStorage = source.KnowledgeMonitoringObjectStorage()
	}
	return snapshot
}
