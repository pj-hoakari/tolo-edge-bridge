package firestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pj-hoakari/tolo-edge-bridge/internal/domain"
	"github.com/pj-hoakari/tolo-edge-bridge/internal/logging"
)

const (
	testTenantID = domain.TenantID("tenant-1")
	testEventID  = domain.EventID("event-1")
	testEdgeID   = domain.EdgeID("edge-1")
	testSessions = "tenants/tenant-1/events/event-1/edgeDevices/edge-1/sessions"
)

var testNow = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

type fakeSessionBackend struct {
	mu               sync.Mutex
	createSessionID  domain.SessionID
	createIDs        []domain.SessionID
	createCreatedAt  time.Time
	persistCreates   bool
	afterCreate      func()
	createErr        error
	createCalls      int
	sessions         []sessionDocument
	sessionListErr   error
	sessionListCalls int
	sessionCutoffs   []time.Time
	signals          map[string][]string
	signalListErrs   map[string]error
	signalListCalls  []string
	deleteBatches    [][]string
	deleteErr        error
}

func (f *fakeSessionBackend) createSession(_ context.Context, _ domain.TenantID, _ domain.EventID, _ domain.EdgeID) (domain.SessionID, error) {
	f.mu.Lock()

	f.createCalls++

	if f.createErr != nil {
		err := f.createErr
		f.mu.Unlock()

		return "", err
	}

	sessionID := f.createSessionID
	if len(f.createIDs) > 0 {
		sessionID = f.createIDs[0]
		f.createIDs = f.createIDs[1:]
	}

	if f.persistCreates {
		path := testSessions + "/" + string(sessionID)
		f.sessions = append(f.sessions, sessionDocument{id: string(sessionID), path: path, createdAt: f.createCreatedAt})
	}

	afterCreate := f.afterCreate
	f.mu.Unlock()

	if afterCreate != nil {
		afterCreate()
	}

	return sessionID, nil
}

func (f *fakeSessionBackend) sessionExists(_ context.Context, _ domain.TenantID, _ domain.EventID, _ domain.EdgeID, _ domain.SessionID) (bool, error) {
	return false, nil
}

func (f *fakeSessionBackend) sessionDocuments(_ context.Context, _ domain.TenantID, _ domain.EventID, _ domain.EdgeID, olderThan time.Time) ([]sessionDocument, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.sessionListCalls++
	f.sessionCutoffs = append(f.sessionCutoffs, olderThan)

	if f.sessionListErr != nil {
		return nil, f.sessionListErr
	}

	stale := make([]sessionDocument, 0, len(f.sessions))
	for _, session := range f.sessions {
		// Firestore's `createdAt < cutoff` query excludes documents with a
		// missing or non-timestamp createdAt, so they are never treated as stale.
		if session.createdAt.IsZero() || !session.createdAt.Before(olderThan) {
			continue
		}

		stale = append(stale, session)
	}

	return stale, nil
}

func (f *fakeSessionBackend) signalDocuments(_ context.Context, sessionPath string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.signalListCalls = append(f.signalListCalls, sessionPath)

	if err := f.signalListErrs[sessionPath]; err != nil {
		return nil, err
	}

	return f.signals[sessionPath], nil
}

func (f *fakeSessionBackend) deleteDocuments(_ context.Context, paths []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if len(paths) > sessionCleanupBatchSize {
		return fmt.Errorf("batch of %d exceeds %d", len(paths), sessionCleanupBatchSize)
	}

	f.deleteBatches = append(f.deleteBatches, append([]string(nil), paths...))

	return f.deleteErr
}

func (f *fakeSessionBackend) snapshotDeleteBatches() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()

	batches := make([][]string, 0, len(f.deleteBatches))
	for _, batch := range f.deleteBatches {
		batches = append(batches, append([]string(nil), batch...))
	}

	return batches
}

func newTestRepository(backend sessionBackend) *EdgeRepository {
	return &EdgeRepository{backend: backend, now: func() time.Time { return testNow }}
}

func newStaleSessionsBackend() *fakeSessionBackend {
	oldA := testSessions + "/old-a"
	oldB := testSessions + "/old-b"
	current := testSessions + "/new-session"
	freshOther := testSessions + "/fresh-other"
	boundary := testSessions + "/boundary-session"
	missingCreatedAt := testSessions + "/missing-created-at"

	return &fakeSessionBackend{
		createSessionID: "new-session",
		sessions: []sessionDocument{
			{id: "old-a", path: oldA, createdAt: testNow.Add(-10 * time.Minute)},
			{id: "new-session", path: current, createdAt: testNow.Add(-staleSessionAge)},
			{id: "fresh-other", path: freshOther, createdAt: testNow.Add(-time.Minute)},
			{id: "boundary-session", path: boundary, createdAt: testNow.Add(-staleSessionAge)},
			{id: "missing-created-at", path: missingCreatedAt},
			{id: "old-b", path: oldB, createdAt: testNow.Add(-6 * time.Minute)},
		},
		signals: map[string][]string{
			oldA: {
				oldA + "/signals/sig-1",
				oldA + "/signals/sig-2",
			},
			current: {
				current + "/signals/sig-new",
			},
			oldB: {
				oldB + "/signals/sig-3",
			},
			freshOther: {
				freshOther + "/signals/sig-fresh",
			},
			boundary: {
				boundary + "/signals/sig-boundary",
			},
		},
	}
}

func TestCreateSessionDeletesOnlyStaleSessionsAndSignals(t *testing.T) {
	t.Parallel()

	backend := newStaleSessionsBackend()
	repo := newTestRepository(backend)

	sessionID, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID)
	if err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}

	if want := domain.SessionID("new-session"); sessionID != want {
		t.Errorf("CreateSession() = %q, want %q", sessionID, want)
	}

	wantBatches := [][]string{{
		testSessions + "/old-a/signals/sig-1",
		testSessions + "/old-a/signals/sig-2",
		testSessions + "/old-b/signals/sig-3",
		testSessions + "/old-a",
		testSessions + "/old-b",
	}}
	if got := fmt.Sprint(backend.snapshotDeleteBatches()); got != fmt.Sprint(wantBatches) {
		t.Errorf("deleteBatches = %s, want %v", got, wantBatches)
	}

	// Fresh sessions (fresh-other), the boundary session exactly 5 minutes old,
	// the session with a missing createdAt, and the newly created session must
	// not have their signals listed or deleted.
	wantSignalCalls := []string{testSessions + "/old-a", testSessions + "/old-b"}
	if fmt.Sprint(backend.signalListCalls) != fmt.Sprint(wantSignalCalls) {
		t.Errorf("signalListCalls = %v, want %v", backend.signalListCalls, wantSignalCalls)
	}

	if len(backend.sessionCutoffs) != 1 || !backend.sessionCutoffs[0].Equal(testNow.Add(-staleSessionAge)) {
		t.Errorf("session cutoffs = %v, want [%v]", backend.sessionCutoffs, testNow.Add(-staleSessionAge))
	}
}

func TestCreateSessionBoundaryPreservesSessionExactlyFiveMinutesOld(t *testing.T) {
	t.Parallel()

	stale := testSessions + "/stale"
	boundary := testSessions + "/boundary"
	backend := &fakeSessionBackend{
		createSessionID: "new-session",
		sessions: []sessionDocument{
			{id: "stale", path: stale, createdAt: testNow.Add(-staleSessionAge - time.Nanosecond)},
			{id: "boundary", path: boundary, createdAt: testNow.Add(-staleSessionAge)},
			{id: "new-session", path: testSessions + "/new-session", createdAt: testNow},
		},
		signals: map[string][]string{
			stale:    {stale + "/signals/sig-1"},
			boundary: {boundary + "/signals/sig-boundary"},
		},
	}
	repo := newTestRepository(backend)

	if _, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID); err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}

	wantBatches := [][]string{{
		stale + "/signals/sig-1",
		stale,
	}}
	if got := fmt.Sprint(backend.snapshotDeleteBatches()); got != fmt.Sprint(wantBatches) {
		t.Errorf("deleteBatches = %s, want %v", got, wantBatches)
	}

	wantSignalCalls := []string{stale}
	if fmt.Sprint(backend.signalListCalls) != fmt.Sprint(wantSignalCalls) {
		t.Errorf("signalListCalls = %v, want %v", backend.signalListCalls, wantSignalCalls)
	}
}

func TestCreateSessionKeepsOnlyNewSessionWhenNoStaleSessionsExist(t *testing.T) {
	t.Parallel()

	current := testSessions + "/new-session"
	backend := &fakeSessionBackend{
		createSessionID: "new-session",
		sessions:        []sessionDocument{{id: "new-session", path: current, createdAt: testNow}},
		signals: map[string][]string{
			current: {current + "/signals/sig-new"},
		},
	}
	repo := newTestRepository(backend)

	sessionID, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID)
	if err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}

	if want := domain.SessionID("new-session"); sessionID != want {
		t.Errorf("CreateSession() = %q, want %q", sessionID, want)
	}

	if batches := backend.snapshotDeleteBatches(); len(batches) != 0 {
		t.Errorf("deleteBatches = %v, want none", batches)
	}

	if len(backend.signalListCalls) != 0 {
		t.Errorf("signalListCalls = %v, want none", backend.signalListCalls)
	}
}

func TestCreateSessionChunksCleanupBatches(t *testing.T) {
	t.Parallel()

	const (
		oldSessionCount   = 3
		signalsPerSession = 400
	)

	backend := &fakeSessionBackend{
		createSessionID: "new-session",
		signals:         map[string][]string{},
	}

	wantPaths := make([]string, 0, oldSessionCount*signalsPerSession+oldSessionCount)

	for i := range oldSessionCount {
		sessionPath := fmt.Sprintf("%s/old-%d", testSessions, i)
		backend.sessions = append(backend.sessions, sessionDocument{
			id:        fmt.Sprintf("old-%d", i),
			path:      sessionPath,
			createdAt: testNow.Add(-10 * time.Minute),
		})

		signals := make([]string, 0, signalsPerSession)
		for j := range signalsPerSession {
			signals = append(signals, fmt.Sprintf("%s/signals/sig-%d", sessionPath, j))
		}

		backend.signals[sessionPath] = signals
		wantPaths = append(wantPaths, signals...)
	}

	backend.sessions = append(backend.sessions, sessionDocument{
		id:        "new-session",
		path:      testSessions + "/new-session",
		createdAt: testNow,
	})

	for i := range oldSessionCount {
		wantPaths = append(wantPaths, fmt.Sprintf("%s/old-%d", testSessions, i))
	}

	repo := newTestRepository(backend)

	if _, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID); err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}

	batches := backend.snapshotDeleteBatches()
	if got, want := len(batches), 3; got != want {
		t.Fatalf("delete batch count = %d, want %d", got, want)
	}

	wantSizes := []int{500, 500, 203}
	gotPaths := make([]string, 0, len(wantPaths))

	for i, batch := range batches {
		if got, want := len(batch), wantSizes[i]; got != want {
			t.Errorf("batch %d size = %d, want %d", i, got, want)
		}

		gotPaths = append(gotPaths, batch...)
	}

	if fmt.Sprint(gotPaths) != fmt.Sprint(wantPaths) {
		t.Errorf("deleted paths = %v, want %v", gotPaths, wantPaths)
	}
}

func TestCreateSessionConcurrentCallsPreserveEachOthersFreshSessions(t *testing.T) {
	t.Parallel()

	var createdAt sync.WaitGroup
	createdAt.Add(2)

	backend := &fakeSessionBackend{
		createIDs:       []domain.SessionID{"session-a", "session-b"},
		createCreatedAt: testNow.Add(-time.Second),
		persistCreates:  true,
		afterCreate: func() {
			// Wait until both concurrent calls have created their session before
			// either lists stale sessions, so each call observes the other's fresh
			// session and must leave it untouched.
			createdAt.Done()
			createdAt.Wait()
		},
		signals: map[string][]string{},
	}
	repo := newTestRepository(backend)

	ids := make(chan domain.SessionID, 2)
	errs := make(chan error, 2)
	start := make(chan struct{})

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start

			sessionID, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID)
			ids <- sessionID
			errs <- err
		}()
	}

	close(start)
	wg.Wait()
	close(ids)
	close(errs)

	for err := range errs {
		if err != nil {
			t.Errorf("CreateSession() error = %v", err)
		}
	}

	gotIDs := make(map[domain.SessionID]bool, 2)
	for id := range ids {
		gotIDs[id] = true
	}

	if len(gotIDs) != 2 || !gotIDs["session-a"] || !gotIDs["session-b"] {
		t.Errorf("session IDs = %v, want session-a and session-b", gotIDs)
	}

	if batches := backend.snapshotDeleteBatches(); len(batches) != 0 {
		t.Errorf("deleteBatches = %v, want none", batches)
	}

	if len(backend.signalListCalls) != 0 {
		t.Errorf("signalListCalls = %v, want none", backend.signalListCalls)
	}
}

func TestCreateSessionReturnsNewSessionWhenCleanupFails(t *testing.T) {
	tests := []struct {
		name            string
		configure       func(*fakeSessionBackend)
		wantErrContains string
		wantDeleteCalls int
	}{
		{
			name: "list sessions fails",
			configure: func(f *fakeSessionBackend) {
				f.sessionListErr = errors.New("session list unavailable")
			},
			wantErrContains: "session list unavailable",
			wantDeleteCalls: 0,
		},
		{
			name: "list signals fails",
			configure: func(f *fakeSessionBackend) {
				f.signalListErrs = map[string]error{
					testSessions + "/old-b": errors.New("signal list unavailable"),
				}
			},
			wantErrContains: "signal list unavailable",
			wantDeleteCalls: 0,
		},
		{
			name: "delete batch fails",
			configure: func(f *fakeSessionBackend) {
				f.deleteErr = errors.New("delete unavailable")
			},
			wantErrContains: "delete unavailable",
			wantDeleteCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			backend := newStaleSessionsBackend()
			tt.configure(backend)
			repo := newTestRepository(backend)

			sessionID, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID)
			if err != nil {
				t.Fatalf("CreateSession() error = %v, want nil", err)
			}

			if want := domain.SessionID("new-session"); sessionID != want {
				t.Errorf("CreateSession() = %q, want %q", sessionID, want)
			}

			if got := len(backend.snapshotDeleteBatches()); got != tt.wantDeleteCalls {
				t.Errorf("delete batch count = %d, want %d", got, tt.wantDeleteCalls)
			}

			entry := decodeLogEntry(t, logs)

			if got, want := entry["severity"], "WARNING"; got != want {
				t.Errorf("severity = %v, want %q", got, want)
			}

			if got, want := entry["message"], "cleaning up stale signaling sessions failed"; got != want {
				t.Errorf("message = %v, want %q", got, want)
			}

			wantFields := map[string]string{
				"tenant_id":      string(testTenantID),
				"event_id":       string(testEventID),
				"edge_device_id": string(testEdgeID),
				"session_id":     "new-session",
			}
			for key, want := range wantFields {
				if got := entry[key]; got != want {
					t.Errorf("%s = %v, want %q", key, got, want)
				}
			}

			gotErr, _ := entry["error"].(string)
			if !strings.Contains(gotErr, tt.wantErrContains) {
				t.Errorf("error = %q, want it to contain %q", gotErr, tt.wantErrContains)
			}
		})
	}
}

func TestCreateSessionPropagatesCreateErrorWithoutCleanup(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("firestore unavailable")
	backend := &fakeSessionBackend{createErr: wantErr}
	repo := newTestRepository(backend)

	_, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID)
	if !errors.Is(err, wantErr) {
		t.Errorf("CreateSession() error = %v, want %v", err, wantErr)
	}

	if backend.sessionListCalls != 0 {
		t.Errorf("sessionListCalls = %d, want 0", backend.sessionListCalls)
	}
}

func TestFirestoreSessionBackendRejectsOversizedDeleteBatch(t *testing.T) {
	t.Parallel()

	paths := make([]string, sessionCleanupBatchSize+1)
	backend := firestoreSessionBackend{}

	if err := backend.deleteDocuments(context.Background(), paths); err == nil {
		t.Error("deleteDocuments() error = nil, want batch limit error")
	}

	if err := backend.deleteDocuments(context.Background(), nil); err != nil {
		t.Errorf("deleteDocuments() with no paths error = %v, want nil", err)
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()

	var logs bytes.Buffer

	previous := slog.Default()

	slog.SetDefault(logging.NewLogger(&logs, logging.Options{Level: slog.LevelDebug, AddSource: false, ProjectID: ""}))
	t.Cleanup(func() { slog.SetDefault(previous) })

	return &logs
}

func decodeLogEntry(t *testing.T, logs *bytes.Buffer) map[string]any {
	t.Helper()

	line := strings.TrimSpace(logs.String())
	if line == "" {
		t.Fatal("nothing was logged")
	}

	if strings.Contains(line, "\n") {
		t.Fatalf("log = %q, want a single record", line)
	}

	var entry map[string]any

	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		t.Fatalf("unmarshal %q: %v", line, err)
	}

	return entry
}
