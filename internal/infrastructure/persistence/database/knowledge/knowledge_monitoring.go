package store

import (
	"context"
	"sync"
	"time"

	"github.com/domainry/domainry-knowledge-sdk/persistence"
	"github.com/domainry/domainry-knowledge/internal/monitoringmodel"
	"github.com/domainry/domainry-orm/query"
)

const knowledgeSearchLatencyObjective = 2 * time.Second

type knowledgeSearchBucket struct {
	minute       int64
	total        int64
	good         int64
	bad          int64
	failures     int64
	latencyNanos int64
}

type knowledgeSearchMonitoring struct {
	mu      sync.Mutex
	buckets [6]knowledgeSearchBucket
}

func (monitoring *knowledgeSearchMonitoring) record(at time.Time, duration time.Duration, err error) {
	minute := at.UTC().Unix() / 60
	index := int(minute % int64(len(monitoring.buckets)))
	monitoring.mu.Lock()
	bucket := &monitoring.buckets[index]
	if bucket.minute != minute {
		*bucket = knowledgeSearchBucket{minute: minute}
	}
	bucket.total++
	bucket.latencyNanos += duration.Nanoseconds()
	if err == nil && duration <= knowledgeSearchLatencyObjective {
		bucket.good++
	} else {
		bucket.bad++
	}
	if err != nil {
		bucket.failures++
	}
	monitoring.mu.Unlock()
}

func (monitoring *knowledgeSearchMonitoring) snapshot(now time.Time) monitoringmodel.SearchSnapshot {
	cutoffMinute := now.UTC().Add(-monitoringmodel.ObservationWindow).Unix() / 60
	out := monitoringmodel.SearchSnapshot{Window: monitoringmodel.ObservationWindow}
	monitoring.mu.Lock()
	defer monitoring.mu.Unlock()
	for _, bucket := range monitoring.buckets {
		if bucket.minute < cutoffMinute {
			continue
		}
		out.Total += bucket.total
		out.Good += bucket.good
		out.Bad += bucket.bad
		out.Failures += bucket.failures
		out.LatencyTotal += time.Duration(bucket.latencyNanos)
	}
	return out
}

func (s *Store) RecordKnowledgeSearch(duration time.Duration, err error) {
	if s == nil || s.searchMonitoring == nil {
		return
	}
	s.searchMonitoring.record(time.Now().UTC(), duration, err)
}

func (s *Store) RecordKnowledgeProviderCall(duration time.Duration, err error) {
	if s == nil || s.providerMonitoring == nil {
		return
	}
	s.providerMonitoring.record(time.Now().UTC(), duration, err)
}

type knowledgeMonitoringDocument struct {
	record    persistence.KnowledgeDocumentRecord
	state     string
	updatedAt time.Time
}

func (s *Store) knowledgeMonitoringDocuments(ctx context.Context, runtimeID string) (map[string]knowledgeMonitoringDocument, error) {
	builder := query.NewSelectBuilder(s.store.Renderer(), knowledgeDocumentTable).
		Columns("document_id", "state", "updated_at", "payload_json").
		Where(query.Equal("runtime_id", runtimeID))
	statement, args, err := builder.Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]knowledgeMonitoringDocument{}
	for rows.Next() {
		var documentID, state string
		var updatedAt int64
		var payload []byte
		if err = rows.Scan(&documentID, &state, &updatedAt, &payload); err != nil {
			return nil, err
		}
		var record persistence.KnowledgeDocumentRecord
		if err = unmarshalDurableJSON(payload, &record); err != nil {
			return nil, err
		}
		out[documentID] = knowledgeMonitoringDocument{record: record, state: state, updatedAt: time.UnixMilli(updatedAt).UTC()}
	}
	return out, rows.Err()
}

func monitoringOldest(current, candidate time.Time) time.Time {
	if candidate.IsZero() || !current.IsZero() && !candidate.Before(current) {
		return current
	}
	return candidate
}

func (s *Store) KnowledgeMonitoringSnapshot(ctx context.Context, runtimeID string, now time.Time) (monitoringmodel.PersistenceSnapshot, error) {
	now = now.UTC()
	out := monitoringmodel.PersistenceSnapshot{ObservedAt: now, Search: s.searchMonitoring.snapshot(now), Provider: s.providerMonitoring.snapshot(now)}
	documents, err := s.knowledgeMonitoringDocuments(ctx, runtimeID)
	if err != nil {
		return out, err
	}
	windowStart := now.Add(-monitoringmodel.ObservationWindow)
	for _, document := range documents {
		if document.updatedAt.Before(windowStart) {
			continue
		}
		switch document.state {
		case "ready":
			out.IndexTotal++
			out.IndexGood++
		case "failed":
			out.IndexTotal++
			out.IndexBad++
			out.Index.RecentFailureCount++
			if document.record.Document.SecurityStatus == "rejected" {
				out.Ingest.SecurityRejectCount++
				out.Ingest.RecentFailureCount++
			}
		}
	}
	docStatement, docArgs, err := query.NewSelectBuilder(s.store.Renderer(), knowledgeDocumentJobTable).
		Columns("document_id", "not_before", "lease_until", "fence").
		Where(query.Equal("runtime_id", runtimeID)).Build()
	if err != nil {
		return out, err
	}
	rows, err := s.store.Database().QueryContext(ctx, docStatement, docArgs...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var documentID string
		var notBefore, leaseUntil, fence int64
		if err = rows.Scan(&documentID, &notBefore, &leaseUntil, &fence); err != nil {
			rows.Close()
			return out, err
		}
		document, found := documents[documentID]
		if !found {
			continue
		}
		queueSnapshot := &out.Index
		if !document.record.SecurityScanCompleted {
			queueSnapshot = &out.Ingest
		}
		if leaseUntil > now.UnixMilli() {
			queueSnapshot.Active++
			out.ActiveWork++
			continue
		}
		if notBefore > now.UnixMilli() {
			continue
		}
		queueSnapshot.Depth++
		queueSnapshot.OldestRunnableAt = monitoringOldest(queueSnapshot.OldestRunnableAt, document.updatedAt)
		if fence > 0 && leaseUntil > 0 {
			queueSnapshot.Expired++
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()
	pageStatement, pageArgs, err := query.NewSelectBuilder(s.store.Renderer(), knowledgePageProjectionJobTable).
		Columns("not_before", "lease_until", "fence").
		Where(query.Equal("runtime_id", runtimeID)).Build()
	if err != nil {
		return out, err
	}
	pageRows, err := s.store.Database().QueryContext(ctx, pageStatement, pageArgs...)
	if err != nil {
		return out, err
	}
	defer pageRows.Close()
	for pageRows.Next() {
		var notBefore, leaseUntil, fence int64
		if err = pageRows.Scan(&notBefore, &leaseUntil, &fence); err != nil {
			return out, err
		}
		if leaseUntil > now.UnixMilli() {
			out.Index.Active++
			out.ActiveWork++
			continue
		}
		if notBefore > now.UnixMilli() {
			continue
		}
		out.Index.Depth++
		out.Index.OldestRunnableAt = monitoringOldest(out.Index.OldestRunnableAt, time.UnixMilli(notBefore).UTC())
		if fence > 0 && leaseUntil > 0 {
			out.Index.Expired++
		}
	}
	return out, pageRows.Err()
}
