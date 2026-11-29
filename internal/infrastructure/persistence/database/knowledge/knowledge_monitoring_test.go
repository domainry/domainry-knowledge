package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	knowledgesdk "github.com/domainry/domainry-knowledge-sdk"
	"github.com/domainry/domainry-knowledge/internal/infrastructure/documentstorage"
)

func TestKnowledgeMonitoringSnapshotUsesDurableJobsAndSecurityStage(t *testing.T) {
	store, _ := openSubjectKnowledgeStore(t)
	storage, err := documentstorage.NewFiles(filepath.Join(t.TempDir(), "documents"))
	if err != nil {
		t.Fatal(err)
	}
	authority := knowledgesdk.Authority{Known: true, RuntimeID: "runtime", WorkspaceID: "workspace", UserID: "alice", RoleKey: "member"}
	library, err := store.CreateKnowledgeLibrary(t.Context(), knowledgesdk.KnowledgeLibraryCreate{ClientID: "monitor-library", Kind: "shared", Name: "Monitor"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	record := reserveSubjectDocument(t, store, storage, library, "monitor-document", authority)
	now := time.Now().UTC()
	snapshot, err := store.KnowledgeMonitoringSnapshot(t.Context(), authority.RuntimeID, now)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Ingest.Depth != 1 || snapshot.Index.Depth != 0 || snapshot.ActiveWork != 0 {
		t.Fatalf("security-scan work was not classified as ingest: %+v", snapshot)
	}
	lease, claimed, err := store.ClaimKnowledgeDocumentWork(t.Context(), authority.RuntimeID, "monitor-worker", now, time.Minute)
	if err != nil || !claimed || lease.DocumentID != record.Document.ID {
		t.Fatalf("claim monitoring work: lease=%+v claimed=%t err=%v", lease, claimed, err)
	}
	snapshot, err = store.KnowledgeMonitoringSnapshot(t.Context(), authority.RuntimeID, now)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Ingest.Depth != 0 || snapshot.Ingest.Active != 1 || snapshot.ActiveWork != 1 {
		t.Fatalf("live lease was not removed from backlog and counted as active: %+v", snapshot)
	}
}

func TestKnowledgeMonitoringSearchWindowSeparatesLatencyAndFailures(t *testing.T) {
	store, _ := openSubjectKnowledgeStore(t)
	store.RecordKnowledgeSearch(100*time.Millisecond, nil)
	store.RecordKnowledgeSearch(3*time.Second, nil)
	store.RecordKnowledgeSearch(50*time.Millisecond, errors.New("provider unavailable"))
	store.RecordKnowledgeProviderCall(50*time.Millisecond, errors.New("provider unavailable"))
	snapshot, err := store.KnowledgeMonitoringSnapshot(t.Context(), "runtime", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Search.Total != 3 || snapshot.Search.Good != 1 || snapshot.Search.Bad != 2 {
		t.Fatalf("unexpected search SLO window: %+v", snapshot.Search)
	}
	if snapshot.Provider.Total != 1 || snapshot.Provider.Failures != 1 {
		t.Fatalf("unexpected provider observation window: %+v", snapshot.Provider)
	}
}
