package store

import (
	"context"
	"database/sql"
	"reflect"
	"time"

	"github.com/domainry/domainry-foundation/entityid"
	agentsdk "github.com/domainry/domainry-knowledge-sdk"
	knowledgesdk "github.com/domainry/domainry-knowledge-sdk"
	"github.com/domainry/domainry-knowledge-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

func knowledgePageProjectionDocumentID(a agentsdk.Authority, pageID string) (string, error) {
	return entityid.Derive("kdoc", "knowledge.page_projection_document", a.RuntimeID, a.WorkspaceID, pageID)
}

func knowledgePageProjectionRemoteID(sourceID string, authority agentsdk.Authority, pageID string, version, accessRevision, generation int64, sha256 string) string {
	return "dka_" + conversationHash([]any{sourceID, libraryScope(authority), pageID, version, accessRevision, generation, sha256})
}

func knowledgePageProjectionRetryable(status string) bool {
	return status == "queued" || status == "failed"
}

func (s *Store) discardKnowledgePageProjectionJob(ctx context.Context, tx *sql.Tx, rowID, fence, version, notBefore, leaseUntil int64, job pageProjectionJob) error {
	q, args, err := query.NewDeleteBuilder(s.store.Renderer(), knowledgePageProjectionJobTable).
		Where(query.And(
			query.Equal("id", rowID),
			pageScope(job.Actor, job.PageID),
			query.Equal("fence", fence),
			query.Equal("version", version),
			query.Equal("not_before", notBefore),
			query.Equal("lease_until", leaseUntil),
		)).Build()
	return conversationCAS(ctx, tx, q, args, err)
}

func (s *Store) ClaimKnowledgePageProjection(ctx context.Context, runtimeID, owner string, now time.Time, ttl time.Duration) (out knowledgesdk.KnowledgePageProjectionWork, found bool, err error) {
	if !executionText(runtimeID, 255, true) || !personalMemoryKey(owner) || ttl < 100*time.Millisecond || ttl > knowledgeDocumentMaximumLease {
		return out, false, conversationError("bad_request", "page_projection_lease_invalid")
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		for {
			q, args, buildErr := query.NewSelectBuilder(s.store.Renderer(), knowledgePageProjectionJobTable).
				Columns("id", "fence", "version", "not_before", "lease_until", "payload_json").
				Where(query.And(query.Equal("runtime_id", runtimeID), query.LessThanOrEqual("not_before", now.UnixMilli()), query.LessThanOrEqual("lease_until", now.UnixMilli()))).
				OrderBy(query.Ascending("not_before"), query.Ascending("scope_key"), query.Ascending("page_id")).Limit(1).Build()
			if buildErr != nil {
				return buildErr
			}
			var rowID, rowFence, rowVersion, rowNotBefore, rowLeaseUntil int64
			var raw []byte
			if scanErr := tx.QueryRowContext(ctx, q, args...).Scan(&rowID, &rowFence, &rowVersion, &rowNotBefore, &rowLeaseUntil, &raw); scanErr == sql.ErrNoRows {
				return nil
			} else if scanErr != nil {
				return scanErr
			}
			var job pageProjectionJob
			if decodeErr := unmarshalDurableJSON(raw, &job); decodeErr != nil {
				return decodeErr
			}
			if job.Actor.RuntimeID != runtimeID || conversationAuthority(job.Actor) != nil || !validKnowledgePageID(job.PageID) || !validLibraryID(job.LibraryID) || job.Version < 1 || job.AccessRevision < 1 || job.Fence != rowFence || job.Version != rowVersion || job.NotBefore.UnixMilli() != rowNotBefore {
				return conversationError("unavailable", "page_projection_lease_invalid")
			}
			page, readErr := s.pageRecord(ctx, tx, job.LibraryID, job.PageID, job.Actor)
			if readErr != nil {
				return readErr
			}
			if page.State != "active" || page.PublishedVersion != job.Version {
				if discardErr := s.discardKnowledgePageProjectionJob(ctx, tx, rowID, rowFence, rowVersion, rowNotBefore, rowLeaseUntil, job); discardErr != nil {
					return discardErr
				}
				continue
			}
			version, readErr := s.pageVersion(ctx, tx, job.PageID, job.Version, job.Actor)
			if readErr != nil || version.Body.ContentSHA256 != job.ContentSHA256 {
				if readErr != nil {
					return readErr
				}
				return conversationError("unavailable", "page_projection_version_invalid")
			}
			access, readErr := s.knowledgePageAccessPolicy(ctx, tx, job.LibraryID, job.PageID, job.Actor)
			if readErr != nil {
				return readErr
			}
			if access.Revision > job.AccessRevision {
				if discardErr := s.discardKnowledgePageProjectionJob(ctx, tx, rowID, rowFence, rowVersion, rowNotBefore, rowLeaseUntil, job); discardErr != nil {
					return discardErr
				}
				continue
			}
			if access.Revision != job.AccessRevision {
				return conversationError("conflict", "page_projection_access_stale")
			}
			if access.ProjectionStatus == "ready" || access.ProjectionStatus == "none" {
				// A durable row is the unfinished projection intent. An older document
				// generation may have marked the same access revision ready while a
				// newer path-only projection was waiting in the queue. Requeue that
				// intent instead of dropping the path update.
				if statusErr := s.setPageProjectionStatus(ctx, tx, page, "queued", job.AccessRevision, job.Actor); statusErr != nil {
					return statusErr
				}
				page.ProjectionStatus, page.AccessStatus = "queued", "queued"
			} else if !knowledgePageProjectionRetryable(access.ProjectionStatus) {
				return conversationError("conflict", "page_projection_access_stale")
			}
			permissionID := knowledgePagePermissionToken(job.Actor, job.PageID)
			job.Fence = rowFence + 1
			job.LeaseUntil = now.UTC().Add(ttl).Truncate(time.Millisecond)
			lease := knowledgesdk.KnowledgePageProjectionLease{RuntimeID: runtimeID, WorkspaceID: job.Actor.WorkspaceID, LibraryID: job.LibraryID, PageID: job.PageID, Version: job.Version, AccessRevision: job.AccessRevision, PermissionID: permissionID, Owner: owner, Token: job.Fence, ExpiresAt: job.LeaseUntil, Actor: job.Actor}
			q, args, buildErr = query.NewUpdateBuilder(s.store.Renderer(), knowledgePageProjectionJobTable).
				Set("fence", job.Fence).Set("lease_until", job.LeaseUntil.UnixMilli()).Set("payload_json", conversationJSON(job)).
				Where(query.And(
					query.Equal("id", rowID),
					pageScope(job.Actor, job.PageID),
					query.Equal("fence", rowFence),
					query.Equal("version", rowVersion),
					query.Equal("not_before", rowNotBefore),
					query.Equal("lease_until", rowLeaseUntil),
				)).Build()
			if casErr := conversationCAS(ctx, tx, q, args, buildErr); casErr != nil {
				return casErr
			}
			q, args, buildErr = query.NewUpdateBuilder(s.store.Renderer(), knowledgePageTable).
				SetExpression("trace_attempt", query.Add(query.Column("trace_attempt"), query.Value(1))).
				Where(pageScope(job.Actor, job.PageID)).Build()
			if casErr := conversationCAS(ctx, tx, q, args, buildErr); casErr != nil {
				return casErr
			}
			out = knowledgesdk.KnowledgePageProjectionWork{Lease: lease, Page: page, Version: version}
			found = true
			return nil
		}
	})
	return out, found, err
}

func (s *Store) currentPageProjectionJob(ctx context.Context, tx *sql.Tx, lease knowledgesdk.KnowledgePageProjectionLease) (pageProjectionJob, error) {
	var job pageProjectionJob
	found, err := s.executionRead(ctx, tx, knowledgePageProjectionJobTable, pageScope(lease.Actor, lease.PageID), &job)
	if err != nil {
		return job, err
	}
	if !found || job.Fence != lease.Token || job.LeaseUntil != lease.ExpiresAt || job.PageID != lease.PageID || job.LibraryID != lease.LibraryID || job.Version != lease.Version || job.AccessRevision != lease.AccessRevision || !job.Actor.Equal(lease.Actor) || !job.LeaseUntil.After(time.Now().UTC()) {
		return job, conversationError("conflict", "page_projection_lease_lost")
	}
	return job, nil
}

func (s *Store) CompleteKnowledgePageProjection(ctx context.Context, lease knowledgesdk.KnowledgePageProjectionLease, bodyRef string, bytes int64, sha256, filename, accessPolicySHA256 string) error {
	if bodyRef == "" || bytes < 1 || bytes > knowledgePageMaximumBytes+1024 || !validArtifactSHA(sha256) || !executionText(filename, 255, true) || accessPolicySHA256 != "" && !validArtifactSHA(accessPolicySHA256) {
		return conversationError("bad_request", "page_projection_invalid")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.currentPageProjectionJob(ctx, tx, lease); err != nil {
			return err
		}
		page, err := s.pageRecord(ctx, tx, lease.LibraryID, lease.PageID, lease.Actor)
		if err != nil {
			return err
		}
		if page.State != "active" || page.PublishedVersion != lease.Version {
			return conversationError("conflict", "page_projection_stale")
		}
		access, err := s.knowledgePageAccessPolicy(ctx, tx, lease.LibraryID, lease.PageID, lease.Actor)
		if err != nil {
			return err
		}
		expectedPermission := knowledgePagePermissionToken(lease.Actor, lease.PageID)
		if access.Revision != lease.AccessRevision || !knowledgePageProjectionRetryable(access.ProjectionStatus) || expectedPermission != lease.PermissionID {
			return conversationError("conflict", "page_projection_access_stale")
		}
		version, err := s.pageVersion(ctx, tx, lease.PageID, lease.Version, lease.Actor)
		if err != nil {
			return err
		}
		library, err := s.libraryRecord(ctx, tx, lease.LibraryID, lease.Actor)
		if err != nil {
			return err
		}
		sourceID, err := s.documentLibrarySource(ctx, tx, lease.LibraryID, lease.Actor)
		if err != nil {
			return err
		}
		if sourceID == "" {
			return conversationError("unavailable", "document_management_unavailable")
		}
		publishedPage := page
		publishedPage.Title, publishedPage.ParentPageID, publishedPage.Rank = version.Title, version.ParentPageID, version.Rank
		breadcrumbs, err := s.pageBreadcrumbs(ctx, tx, publishedPage, true, lease.Actor)
		if err != nil {
			return err
		}
		documentID, err := knowledgePageProjectionDocumentID(lease.Actor, lease.PageID)
		if err != nil {
			return err
		}
		origin := persistence.KnowledgePageProjectionOrigin{
			PageID: lease.PageID, Version: lease.Version, AccessRevision: lease.AccessRevision, PermissionID: lease.PermissionID,
			Title: version.Title, ContentType: version.ContentType, LibraryKind: library.Kind, Breadcrumbs: breadcrumbs,
		}
		var record persistence.KnowledgeDocumentRecord
		found, err := s.executionRead(ctx, tx, knowledgeDocumentTable, documentScope(lease.Actor, documentID), &record)
		if err != nil {
			return err
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		if !found {
			remoteID := knowledgePageProjectionRemoteID(sourceID, lease.Actor, lease.PageID, lease.Version, lease.AccessRevision, 1, sha256)
			record = persistence.KnowledgeDocumentRecord{
				PageProjection: &origin,
				Document:       agentsdk.KnowledgeDocument{ID: documentID, LibraryID: lease.LibraryID, ProjectionKind: "page", OriginPageID: lease.PageID, OriginPageVersion: lease.Version, Filename: filename, ContentType: "text/markdown; charset=utf-8", Bytes: bytes, SHA256: sha256, ContentVersion: lease.Version, IndexGeneration: 1, CreatedByUserID: version.PublishedByUserID, State: "queued", ProcessingStage: "parse", SecurityStatus: "clean", SecurityScanner: "knowledge-page-schema", SecurityReportSHA256: sha256, Revision: 1, CreatedAt: now, UpdatedAt: now},
				Actor:          lease.Actor, RequestSHA256: conversationHash([]any{origin, sha256}), SourceID: sourceID, AccessPolicySHA256: accessPolicySHA256, RemoteID: remoteID, BodyRef: bodyRef, SecurityScanStarted: true, SecurityScanCompleted: true,
			}
			record.PutRequestID = knowledgeDocumentPutRequestID(record)
			q, args, buildErr := query.NewInsertBuilder(s.store.Renderer(), knowledgeDocumentTable).Columns("scope_key", "document_id", "runtime_id", "library_id", "projection_kind", "source_key", "remote_id", "state", "revision", "bytes", "updated_at", "payload_json").Values(libraryScope(lease.Actor), documentID, lease.RuntimeID, lease.LibraryID, "page", sourceID, remoteID, record.Document.State, 1, bytes, now.UnixMilli(), conversationJSON(record)).Build()
			if execErr := conversationExec(ctx, tx, q, args, buildErr); execErr != nil {
				return execErr
			}
		} else {
			if record.Document.ProjectionKind != "page" || record.PageProjection == nil || record.PageProjection.PageID != lease.PageID {
				return conversationError("conflict", "page_projection_identity_conflict")
			}
			if record.Document.State == "deleted" {
				generation := record.Document.IndexGeneration + 1
				remoteID := knowledgePageProjectionRemoteID(sourceID, lease.Actor, lease.PageID, lease.Version, lease.AccessRevision, generation, sha256)
				revision := record.Document.Revision
				record.PageProjection, record.Replacement = &origin, nil
				relocated := record.Document.LibraryID != lease.LibraryID || record.SourceID != sourceID
				record.Actor, record.BodyRef, record.RemoteID = lease.Actor, bodyRef, remoteID
				record.Document.LibraryID, record.SourceID = lease.LibraryID, sourceID
				record.AccessPolicySHA256 = accessPolicySHA256
				record.RequestSHA256 = conversationHash([]any{origin, sha256})
				record.PutRequestID = knowledgeDocumentPutRequestID(record)
				record.PutStarted, record.PutAcknowledged, record.IndexObserved, record.DeleteStarted, record.DeleteAcknowledged = false, false, false, false, false
				record.Reindex, record.RetiredRemoteID = nil, ""
				record.SecurityScanStarted, record.SecurityScanCompleted = true, true
				record.Document.Filename, record.Document.Bytes, record.Document.SHA256 = filename, bytes, sha256
				record.Document.ContentVersion, record.Document.OriginPageVersion = lease.Version, lease.Version
				record.Document.State, record.Document.ProcessingStage, record.Document.SecurityStatus = "queued", "parse", "clean"
				record.Document.IndexGeneration, record.Document.IndexStatus, record.Document.Reindexing = generation, "", false
				record.Document.SecurityScanner, record.Document.SecurityReportSHA256, record.Document.ErrorCode = "knowledge-page-schema", sha256, ""
				if relocated {
					if err = s.saveRelocatedPageProjection(ctx, tx, &record, revision); err != nil {
						return err
					}
				} else if err = s.saveDocumentRecord(ctx, tx, &record, revision); err != nil {
					return err
				}
			} else if record.Document.LibraryID != lease.LibraryID || record.SourceID != sourceID {
				// The old Library generation must finish durable deletion before a
				// stable page projection identity can be claimed by the target.
				return conversationError("conflict", "page_projection_busy")
			} else if reflect.DeepEqual(*record.PageProjection, origin) && record.Document.SHA256 == sha256 {
				// An acknowledgement may have been lost after the document intent
				// was committed. Treat only a live source-owned projection as
				// idempotent. A deleted record with the same page version is a
				// restore and must reset its provider lifecycle above.
			} else {
				if record.Document.State != "ready" || record.Reindex != nil || record.RetiredRemoteID != "" || record.DeleteStarted {
					return conversationError("conflict", "page_projection_busy")
				}
				record.Actor = lease.Actor
				record.Replacement = &persistence.KnowledgeDocumentReplacement{PageProjection: origin, Filename: filename, Bytes: bytes, SHA256: sha256, ContentVersion: lease.Version, BodyRef: bodyRef}
				generation := record.Document.IndexGeneration + 1
				remoteID := knowledgePageProjectionRemoteID(sourceID, lease.Actor, lease.PageID, lease.Version, lease.AccessRevision, generation, sha256)
				record.Reindex = &persistence.KnowledgeDocumentReindex{Generation: generation, RemoteID: remoteID, PutRequestID: "kput_" + conversationHash([]any{sourceID, remoteID, lease.Version, sha256})}
				record.Document.Reindexing = true
				if err = s.saveDocumentRecord(ctx, tx, &record, record.Document.Revision); err != nil {
					return err
				}
			}
		}
		if err = s.queueDocumentWork(ctx, tx, record); err != nil {
			return err
		}
		if err = s.setPageProjectionStatus(ctx, tx, page, "queued", lease.AccessRevision, lease.Actor); err != nil {
			return err
		}
		if err = s.reconcileDocumentPageAttachments(ctx, tx, page, lease.Actor); err != nil {
			return err
		}
		q, args, buildErr := query.NewDeleteBuilder(s.store.Renderer(), knowledgePageProjectionJobTable).Where(query.And(pageScope(lease.Actor, lease.PageID), query.Equal("fence", lease.Token))).Build()
		return conversationExec(ctx, tx, q, args, buildErr)
	})
}

func (s *Store) RetryKnowledgePageProjection(ctx context.Context, lease knowledgesdk.KnowledgePageProjectionLease, notBefore time.Time) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		job, err := s.currentPageProjectionJob(ctx, tx, lease)
		if err != nil {
			return err
		}
		page, err := s.pageRecord(ctx, tx, lease.LibraryID, lease.PageID, lease.Actor)
		if err != nil {
			return err
		}
		if page.State != "active" || page.PublishedVersion != lease.Version {
			return conversationError("conflict", "page_projection_stale")
		}
		access, err := s.knowledgePageAccessPolicy(ctx, tx, lease.LibraryID, lease.PageID, lease.Actor)
		if err != nil {
			return err
		}
		if access.Revision != lease.AccessRevision || !knowledgePageProjectionRetryable(access.ProjectionStatus) {
			return conversationError("conflict", "page_projection_access_stale")
		}
		if err = s.setPageProjectionStatus(ctx, tx, page, "failed", lease.AccessRevision, lease.Actor); err != nil {
			return err
		}
		job.LeaseUntil = time.Time{}
		job.NotBefore = notBefore.UTC().Truncate(time.Millisecond)
		q, args, buildErr := query.NewUpdateBuilder(s.store.Renderer(), knowledgePageProjectionJobTable).Set("lease_until", 0).Set("not_before", job.NotBefore.UnixMilli()).Set("payload_json", conversationJSON(job)).Where(query.And(pageScope(lease.Actor, lease.PageID), query.Equal("fence", lease.Token))).Build()
		return conversationCAS(ctx, tx, q, args, buildErr)
	})
}

// SkipKnowledgePageProjection finalizes a published page for a local-only
// library. There is no remote document to create, so the page has no projection
// while its local access policy is immediately authoritative.
func (s *Store) SkipKnowledgePageProjection(ctx context.Context, lease knowledgesdk.KnowledgePageProjectionLease) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.currentPageProjectionJob(ctx, tx, lease); err != nil {
			return err
		}
		page, err := s.pageRecord(ctx, tx, lease.LibraryID, lease.PageID, lease.Actor)
		if err != nil {
			return err
		}
		access, err := s.knowledgePageAccessPolicy(ctx, tx, lease.LibraryID, lease.PageID, lease.Actor)
		if err != nil {
			return err
		}
		if page.State != "active" || page.PublishedVersion != lease.Version || access.Revision != lease.AccessRevision || !knowledgePageProjectionRetryable(access.ProjectionStatus) {
			return conversationError("conflict", "page_projection_stale")
		}
		// Source discovery happens before this transaction. A binding committed
		// in between must leave this job available for the normal worker retry.
		source, err := s.documentLibrarySource(ctx, tx, lease.LibraryID, lease.Actor)
		if err != nil {
			return err
		}
		if source != "" {
			return conversationError("conflict", "page_projection_source_changed")
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		page.ProjectionStatus, page.AccessStatus = "none", "ready"
		page.AccessRevision, page.AccessMode = access.Revision, access.Mode
		access.ProjectionStatus, access.UpdatedAt = "ready", now
		q, args, buildErr := query.NewUpdateBuilder(s.store.Renderer(), knowledgePageTable).
			Set("payload_json", conversationJSON(page)).
			Where(query.And(pageScope(lease.Actor, lease.PageID), query.Equal("published_version", lease.Version))).Build()
		if err = conversationCAS(ctx, tx, q, args, buildErr); err != nil {
			return err
		}
		q, args, buildErr = query.NewUpdateBuilder(s.store.Renderer(), knowledgePageAccessTable).
			Set("projection_status", "ready").Set("updated_at", now.UnixMilli()).Set("payload_json", conversationJSON(access)).
			Where(query.And(pageScope(lease.Actor, lease.PageID), query.Equal("revision", lease.AccessRevision))).Build()
		if err = conversationCAS(ctx, tx, q, args, buildErr); err != nil {
			return err
		}
		q, args, buildErr = query.NewDeleteBuilder(s.store.Renderer(), knowledgePageProjectionJobTable).
			Where(query.And(pageScope(lease.Actor, lease.PageID), query.Equal("fence", lease.Token))).Build()
		return conversationExec(ctx, tx, q, args, buildErr)
	})
}

func (s *Store) setPageProjectionStatus(ctx context.Context, tx *sql.Tx, page knowledgesdk.KnowledgePage, status string, accessRevision int64, authority agentsdk.Authority) error {
	access, err := s.knowledgePageAccessPolicy(ctx, tx, page.LibraryID, page.ID, authority)
	if err != nil {
		return err
	}
	if access.Revision != accessRevision {
		return nil
	}
	page.ProjectionStatus, page.AccessStatus, page.AccessRevision, page.AccessMode = status, status, access.Revision, access.Mode
	access.ProjectionStatus, access.UpdatedAt = status, time.Now().UTC().Truncate(time.Millisecond)
	q, args, err := query.NewUpdateBuilder(s.store.Renderer(), knowledgePageTable).Set("payload_json", conversationJSON(page)).Where(query.And(pageScope(authority, page.ID), query.Equal("published_version", page.PublishedVersion))).Build()
	if err = conversationExec(ctx, tx, q, args, err); err != nil {
		return err
	}
	q, args, err = query.NewUpdateBuilder(s.store.Renderer(), knowledgePageAccessTable).Set("projection_status", status).Set("updated_at", access.UpdatedAt.UnixMilli()).Set("payload_json", conversationJSON(access)).Where(query.And(pageScope(authority, page.ID), query.Equal("revision", accessRevision))).Build()
	return conversationCAS(ctx, tx, q, args, err)
}

func (s *Store) ValidateKnowledgePageProjection(ctx context.Context, origin persistence.KnowledgePageProjectionOrigin, libraryID string, authority agentsdk.Authority) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.libraryRecord(ctx, tx, libraryID, authority); err != nil {
			return err
		}
		page, err := s.pageRecord(ctx, tx, libraryID, origin.PageID, authority)
		if err != nil {
			return err
		}
		access, accessErr := s.evaluateKnowledgePageAccess(ctx, tx, libraryID, origin.PageID, authority)
		if accessErr != nil || !access.Allowed {
			return conversationError("forbidden", "knowledge_access_denied")
		}
		policy, accessErr := s.knowledgePageAccessPolicy(ctx, tx, libraryID, origin.PageID, authority)
		if accessErr != nil || policy.ProjectionStatus != "ready" || page.AccessRevision != policy.Revision || page.AccessStatus != "ready" {
			return conversationError("forbidden", "knowledge_access_denied")
		}
		expectedPermissionID := knowledgePagePermissionToken(authority, origin.PageID)
		if origin.AccessRevision != policy.Revision || origin.PermissionID != expectedPermissionID {
			return conversationError("forbidden", "knowledge_access_denied")
		}
		if page.State != "active" || page.PublishedVersion != origin.Version || page.ProjectionStatus != "ready" {
			return conversationError("forbidden", "knowledge_access_denied")
		}
		_, err = s.pageVersion(ctx, tx, origin.PageID, origin.Version, authority)
		return err
	})
}

var _ knowledgesdk.KnowledgePageProjectionRepository = (*Store)(nil)
