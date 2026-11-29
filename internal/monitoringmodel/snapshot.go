package monitoringmodel

import "time"

const ObservationWindow = 5 * time.Minute

type QueueSnapshot struct {
	Depth               int64
	Active              int64
	Expired             int64
	OldestRunnableAt    time.Time
	RecentFailureCount  int64
	SecurityRejectCount int64
}

type SearchSnapshot struct {
	Window       time.Duration
	Total        int64
	Good         int64
	Bad          int64
	Failures     int64
	LatencyTotal time.Duration
}

type PersistenceSnapshot struct {
	ObservedAt time.Time
	Ingest     QueueSnapshot
	Index      QueueSnapshot
	ActiveWork int64
	IndexTotal int64
	IndexGood  int64
	IndexBad   int64
	Search     SearchSnapshot
	Provider   SearchSnapshot
}

type ObjectStorageSnapshot struct {
	Configured bool
	Known      bool
	Current    int64
	Limit      int64
	ErrorCode  string
}

type RuntimeSnapshot struct {
	WorkerRunning       bool
	WorkerSlots         int64
	KnowledgeConfigured bool
	SecurityConfigured  bool
	ObjectStorage       ObjectStorageSnapshot
}

type ObjectStorageSource interface {
	KnowledgeMonitoringObjectStorage() ObjectStorageSnapshot
}
