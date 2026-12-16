package firestore

import (
	"context"
	"fmt"
	"log/slog"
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
)

type sessionDoc struct {
	Status    string    `firestore:"status"`
	CreatedAt time.Time `firestore:"createdAt,serverTimestamp"`
}

type sessionDocument struct {
	id   string
	path string
}

type sessionBackend interface {
	createSession(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID) (domain.SessionID, error)
	sessionExists(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID, sessionID domain.SessionID) (bool, error)
	sessionDocuments(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID) ([]sessionDocument, error)
	signalDocuments(ctx context.Context, sessionPath string) ([]string, error)
	deleteDocuments(ctx context.Context, paths []string) error
}

type EdgeRepository struct {
	backend sessionBackend
}

func NewEdgeRepository(client *gcpfirestore.Client) *EdgeRepository {
	return &EdgeRepository{backend: firestoreSessionBackend{client: client}}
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

// cleanupStaleSessions deletes the signals and session documents of every
// session for the edge device except currentSessionID. Signals are collected
// before the session documents so a partial cleanup never deletes a parent
// before its children, and writes are split into Firestore-sized batches.
func (r *EdgeRepository) cleanupStaleSessions(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID, currentSessionID domain.SessionID) error {
	sessions, err := r.backend.sessionDocuments(ctx, tenantID, eventID, edgeID)
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}

	paths := make([]string, 0, len(sessions))
	staleSessions := make([]string, 0, len(sessions))

	for _, session := range sessions {
		if session.id == string(currentSessionID) {
			continue
		}

		signals, err := r.backend.signalDocuments(ctx, session.path)
		if err != nil {
			return fmt.Errorf("list signals for session %q: %w", session.id, err)
		}

		paths = append(paths, signals...)
		staleSessions = append(staleSessions, session.path)
	}

	paths = append(paths, staleSessions...)

	for start := 0; start < len(paths); start += sessionCleanupBatchSize {
		end := min(start+sessionCleanupBatchSize, len(paths))
		if err := r.backend.deleteDocuments(ctx, paths[start:end]); err != nil {
			return fmt.Errorf("delete stale sessions and signals: %w", err)
		}
	}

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

func (b firestoreSessionBackend) sessionDocuments(ctx context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID) ([]sessionDocument, error) {
	snapshots, err := b.sessionRef(tenantID, eventID, edgeID).Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("list session documents: %w", err)
	}

	documents := make([]sessionDocument, 0, len(snapshots))
	for _, snapshot := range snapshots {
		documents = append(documents, sessionDocument{id: snapshot.Ref.ID, path: snapshot.Ref.Path})
	}

	return documents, nil
}

func (b firestoreSessionBackend) signalDocuments(ctx context.Context, sessionPath string) ([]string, error) {
	snapshots, err := b.client.Doc(sessionPath).Collection(signalsCollection).Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("list signal documents: %w", err)
	}

	paths := make([]string, 0, len(snapshots))
	for _, snapshot := range snapshots {
		paths = append(paths, snapshot.Ref.Path)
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
		batch.Delete(b.client.Doc(path))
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
