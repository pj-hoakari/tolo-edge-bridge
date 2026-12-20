package firestore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	gcpfirestore "cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/pj-hoakari/tolo-edge-bridge/internal/domain"
)

const (
	tenantsCollection       = "tenants"
	eventsCollection        = "events"
	edgeDevicesCollection   = "edgeDevices"
	sessionsCollection      = "sessions"
	signalsCollection       = "signals"
	sessionStatusRequested  = "requested"
	sessionCleanupBatchSize = 500
	// staleSessionAge matches the firmware and edge-device mock freshness
	// threshold: sessions older than 5 minutes are ignored there and are safe
	// to clean up here. Exactly 5 minutes old is still considered fresh.
	staleSessionAge = 5 * time.Minute
	// Cleanup work is bounded per request so a large backlog of stale sessions
	// cannot make RequestConnection slow or unbounded. Any remaining stale
	// sessions are left for a later RequestConnection call.
	sessionCleanupMaxSessions       = 10
	sessionCleanupMaxSignalsPerCall = 1000
	sessionCleanupTimeout           = 10 * time.Second
)

type sessionDoc struct {
	Status    string    `firestore:"status"`
	CreatedAt time.Time `firestore:"createdAt,serverTimestamp"`
}

type sessionDocument struct {
	id        string
	path      string
	createdAt time.Time
}

type sessionBackend interface {
	createSession(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID) (domain.SessionID, error)
	sessionExists(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID, sessionID domain.SessionID) (bool, error)
	sessionDocuments(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID, olderThan time.Time, limit int) ([]sessionDocument, error)
	signalDocuments(ctx context.Context, sessionPath string, limit int) ([]string, error)
	deleteDocuments(ctx context.Context, paths []string) error
}

type EdgeRepository struct {
	backend sessionBackend
	now     func() time.Time
}

func NewEdgeRepository(client *gcpfirestore.Client) *EdgeRepository {
	return &EdgeRepository{backend: firestoreSessionBackend{client: client}, now: time.Now}
}

func (r *EdgeRepository) currentTime() time.Time {
	if r.now == nil {
		return time.Now()
	}

	return r.now()
}

func (r *EdgeRepository) CreateSession(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID) (domain.SessionID, error) {
	sessionID, err := r.backend.createSession(ctx, tenantID, eventID, edgeID)
	if err != nil {
		return "", err
	}

	if err := r.cleanupStaleSessions(ctx, tenantID, eventID, edgeID, sessionID); err != nil {
		slog.WarnContext(ctx, "cleaning up stale signaling sessions failed",
			"tenant_id", string(tenantID),
			"event_id", string(eventID),
			"edge_device_id", string(edgeID),
			"session_id", string(sessionID),
			"error", err,
		)
	}

	return sessionID, nil
}

func (r *EdgeRepository) SessionExists(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID, sessionID domain.SessionID) (bool, error) {
	return r.backend.sessionExists(ctx, tenantID, eventID, edgeID, sessionID)
}

// cleanupStaleSessions deletes the signals and session documents of up to
// sessionCleanupMaxSessions sessions for the edge device whose createdAt is
// older than staleSessionAge, oldest first. Fresh sessions, including
// concurrent sessions created by other clients and the newly created
// currentSessionID, are preserved. Work is bounded per call (sessions, signal
// documents, batch writes, and timeout) and remaining stale sessions are left
// for a later call.
//
// Each stale session is cleaned independently: its signals are deleted in
// batches before its session document, and the session document is never
// deleted if listing or deleting any of its signals failed. A failure on one
// session is logged and reported while the other eligible sessions continue.
func (r *EdgeRepository) cleanupStaleSessions(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID, currentSessionID domain.SessionID) error {
	ctx, cancel := context.WithTimeout(ctx, sessionCleanupTimeout)
	defer cancel()

	cutoff := r.currentTime().Add(-staleSessionAge)

	sessions, err := r.backend.sessionDocuments(ctx, tenantID, eventID, edgeID, cutoff, sessionCleanupMaxSessions)
	if err != nil {
		return fmt.Errorf("list stale sessions: %w", err)
	}

	var failures []error

	remainingSignals := sessionCleanupMaxSignalsPerCall

	for _, session := range sessions {
		if session.id == string(currentSessionID) {
			continue
		}

		if remainingSignals <= 0 {
			break
		}

		err := r.cleanupStaleSession(ctx, tenantID, eventID, edgeID, session, &remainingSignals)
		if err == nil {
			continue
		}

		if errors.Is(err, errCleanupDeferred) {
			// Leave this session and the rest for the next RequestConnection.
			break
		}

		slog.WarnContext(ctx, "cleaning up stale signaling session failed",
			"tenant_id", string(tenantID),
			"event_id", string(eventID),
			"edge_device_id", string(edgeID),
			"session_id", session.id,
			"error", err,
		)
		failures = append(failures, fmt.Errorf("session %q: %w", session.id, err))
	}

	if len(failures) > 0 {
		return fmt.Errorf("failed to clean up %d stale sessions: %w", len(failures), errors.Join(failures...))
	}

	return nil
}

var errCleanupDeferred = errors.New("stale session cleanup deferred to a later call")

func (r *EdgeRepository) cleanupStaleSession(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID, session sessionDocument, remainingSignals *int) error {
	signals, err := r.backend.signalDocuments(ctx, session.path, sessionCleanupMaxSignalsPerCall+1)
	if err != nil {
		return fmt.Errorf("list signals: %w", err)
	}

	if len(signals) > sessionCleanupMaxSignalsPerCall {
		return fmt.Errorf("session has more than %d signals", sessionCleanupMaxSignalsPerCall)
	}

	if len(signals) > *remainingSignals {
		return errCleanupDeferred
	}

	for start := 0; start < len(signals); start += sessionCleanupBatchSize {
		end := min(start+sessionCleanupBatchSize, len(signals))
		if err := r.backend.deleteDocuments(ctx, signals[start:end]); err != nil {
			return fmt.Errorf("delete signals: %w", err)
		}
	}

	if err := r.backend.deleteDocuments(ctx, []string{session.path}); err != nil {
		return fmt.Errorf("delete session document: %w", err)
	}

	*remainingSignals -= len(signals)

	return nil
}

type firestoreSessionBackend struct {
	client *gcpfirestore.Client
}

func (b firestoreSessionBackend) createSession(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID) (domain.SessionID, error) {
	ref := b.sessionRef(tenantID, eventID, edgeID).NewDoc()

	if _, err := ref.Set(ctx, sessionDoc{Status: sessionStatusRequested, CreatedAt: time.Time{}}); err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}

	return domain.SessionID(ref.ID), nil
}

func (b firestoreSessionBackend) sessionExists(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID, sessionID domain.SessionID) (bool, error) {
	snapshot, err := b.sessionRef(tenantID, eventID, edgeID).Doc(string(sessionID)).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return false, nil
		}

		return false, fmt.Errorf("get session %q: %w", sessionID, err)
	}

	return snapshot.Exists(), nil
}

func (b firestoreSessionBackend) sessionDocuments(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID, olderThan time.Time, limit int) ([]sessionDocument, error) {
	snapshots, err := b.sessionRef(tenantID, eventID, edgeID).
		Where("createdAt", "<", olderThan).
		OrderBy("createdAt", gcpfirestore.Asc).
		Limit(limit).
		Documents(ctx).
		GetAll()
	if err != nil {
		return nil, fmt.Errorf("list session documents: %w", err)
	}

	documents := make([]sessionDocument, 0, len(snapshots))
	for _, snapshot := range snapshots {
		documents = append(documents, sessionDocument{id: snapshot.Ref.ID, path: documentPath(snapshot.Ref), createdAt: time.Time{}})
	}

	return documents, nil
}

func (b firestoreSessionBackend) signalDocuments(ctx context.Context, sessionPath string, limit int) ([]string, error) {
	session := b.client.Doc(sessionPath)
	if session == nil {
		return nil, fmt.Errorf("invalid session document path %q", sessionPath)
	}

	snapshots, err := session.Collection(signalsCollection).
		Limit(limit).
		Documents(ctx).
		GetAll()
	if err != nil {
		return nil, fmt.Errorf("list signal documents: %w", err)
	}

	paths := make([]string, 0, len(snapshots))
	for _, snapshot := range snapshots {
		paths = append(paths, documentPath(snapshot.Ref))
	}

	return paths, nil
}

func (b firestoreSessionBackend) deleteDocuments(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return nil
	}

	if len(paths) > sessionCleanupBatchSize {
		return fmt.Errorf("delete batch has %d writes, exceeds limit %d", len(paths), sessionCleanupBatchSize)
	}

	batch := b.client.Batch() //nolint:staticcheck // commit batches explicitly capped at Firestore's 500-write limit
	for _, path := range paths {
		doc := b.client.Doc(path)
		if doc == nil {
			return fmt.Errorf("invalid document path %q", path)
		}

		batch.Delete(doc)
	}

	if _, err := batch.Commit(ctx); err != nil {
		return fmt.Errorf("commit delete batch: %w", err)
	}

	return nil
}

func (b firestoreSessionBackend) sessionRef(tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID) *gcpfirestore.CollectionRef {
	return b.client.Collection(tenantsCollection).Doc(string(tenantID)).
		Collection(eventsCollection).Doc(string(eventID)).
		Collection(edgeDevicesCollection).Doc(string(edgeID)).
		Collection(sessionsCollection)
}

func documentPath(ref *gcpfirestore.DocumentRef) string {
	if _, path, ok := strings.Cut(ref.Path, "/documents/"); ok {
		return path
	}

	return ref.Path
}
