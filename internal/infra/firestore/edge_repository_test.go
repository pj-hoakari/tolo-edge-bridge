package firestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	gcpfirestore "cloud.google.com/go/firestore"
	"google.golang.org/api/option"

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
	mu                  sync.Mutex
	createSessionID     domain.SessionID
	createIDs           []domain.SessionID
	createCreatedAt     time.Time
	persistCreates      bool
	afterCreate         func()
	createErr           error
	createCalls         int
	sessionExistsResult bool
	sessionExistsErr    error
	sessionExistsArgs   []string
	sessions            []sessionDocument
	sessionListErr      error
	sessionListCalls    int
	sessionCutoffs      []time.Time
	sessionListLimits   []int
	sessionDeadline     time.Time
	signals             map[string][]string
	signalListErrs      map[string]error
	signalListCalls     []string
	signalListLimits    []int
	deleteBatches       [][]string
	deleteErr           error
	deleteErrs          map[string]error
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

func (f *fakeSessionBackend) sessionExists(_ context.Context, tenantID domain.TenantID, eventID domain.EventID, edgeID domain.EdgeID, sessionID domain.SessionID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.sessionExistsArgs = append(f.sessionExistsArgs, fmt.Sprintf("%s/%s/%s/%s", tenantID, eventID, edgeID, sessionID))

	if f.sessionExistsErr != nil {
		return false, f.sessionExistsErr
	}

	return f.sessionExistsResult, nil
}

func (f *fakeSessionBackend) sessionDocuments(ctx context.Context, _ domain.TenantID, _ domain.EventID, _ domain.EdgeID, olderThan time.Time, limit int) ([]sessionDocument, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.sessionListCalls++
	f.sessionCutoffs = append(f.sessionCutoffs, olderThan)
	f.sessionListLimits = append(f.sessionListLimits, limit)

	if deadline, ok := ctx.Deadline(); ok {
		f.sessionDeadline = deadline
	}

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

	sort.SliceStable(stale, func(i, j int) bool {
		return stale[i].createdAt.Before(stale[j].createdAt)
	})

	if len(stale) > limit {
		stale = stale[:limit]
	}

	return stale, nil
}

func (f *fakeSessionBackend) signalDocuments(_ context.Context, sessionPath string, limit int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.signalListCalls = append(f.signalListCalls, sessionPath)
	f.signalListLimits = append(f.signalListLimits, limit)

	if err := f.signalListErrs[sessionPath]; err != nil {
		return nil, err
	}

	signals := f.signals[sessionPath]
	if len(signals) > limit {
		signals = signals[:limit]
	}

	return append([]string(nil), signals...), nil
}

func (f *fakeSessionBackend) deleteDocuments(_ context.Context, paths []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if len(paths) > sessionCleanupBatchSize {
		return fmt.Errorf("batch of %d exceeds %d", len(paths), sessionCleanupBatchSize)
	}

	f.deleteBatches = append(f.deleteBatches, append([]string(nil), paths...))

	err := f.deleteErr
	if err == nil {
		for _, path := range paths {
			if pathErr := f.deleteErrs[path]; pathErr != nil {
				err = pathErr

				break
			}
		}
	}

	if err != nil {
		return err
	}

	deleted := make(map[string]bool, len(paths))
	for _, path := range paths {
		deleted[path] = true
	}

	remainingSessions := f.sessions[:0]
	for _, session := range f.sessions {
		if !deleted[session.path] {
			remainingSessions = append(remainingSessions, session)
		}
	}

	f.sessions = remainingSessions

	for sessionPath, signals := range f.signals {
		remainingSignals := signals[:0]
		for _, signalPath := range signals {
			if !deleted[signalPath] {
				remainingSignals = append(remainingSignals, signalPath)
			}
		}

		f.signals[sessionPath] = remainingSignals
	}

	return nil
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

func (f *fakeSessionBackend) remainingSessionIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	ids := make([]string, 0, len(f.sessions))
	for _, session := range f.sessions {
		ids = append(ids, session.id)
	}

	sort.Strings(ids)

	return ids
}

func (f *fakeSessionBackend) signalListCallsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.signalListCalls...)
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

	wantBatches := [][]string{
		{
			testSessions + "/old-a/signals/sig-1",
			testSessions + "/old-a/signals/sig-2",
		},
		{testSessions + "/old-a"},
		{testSessions + "/old-b/signals/sig-3"},
		{testSessions + "/old-b"},
	}
	if got := fmt.Sprint(backend.snapshotDeleteBatches()); got != fmt.Sprint(wantBatches) {
		t.Errorf("deleteBatches = %s, want %v", got, wantBatches)
	}

	// Fresh sessions (fresh-other), the boundary session exactly 5 minutes old,
	// the session with a missing createdAt, and the newly created session must
	// not have their signals listed or deleted.
	wantSignalCalls := []string{testSessions + "/old-a", testSessions + "/old-b"}
	if fmt.Sprint(backend.signalListCallsSnapshot()) != fmt.Sprint(wantSignalCalls) {
		t.Errorf("signalListCalls = %v, want %v", backend.signalListCallsSnapshot(), wantSignalCalls)
	}

	if len(backend.sessionCutoffs) != 1 || !backend.sessionCutoffs[0].Equal(testNow.Add(-staleSessionAge)) {
		t.Errorf("session cutoffs = %v, want [%v]", backend.sessionCutoffs, testNow.Add(-staleSessionAge))
	}

	if len(backend.sessionListLimits) != 1 || backend.sessionListLimits[0] != sessionCleanupMaxSessions {
		t.Errorf("session list limits = %v, want [%d]", backend.sessionListLimits, sessionCleanupMaxSessions)
	}

	if backend.sessionDeadline.IsZero() {
		t.Error("session list context has no deadline, want bounded cleanup timeout")
	}

	if got, want := fmt.Sprint(backend.remainingSessionIDs()), fmt.Sprint([]string{"boundary-session", "fresh-other", "missing-created-at", "new-session"}); got != want {
		t.Errorf("remaining sessions = %s, want %s", got, want)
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

	wantBatches := [][]string{
		{stale + "/signals/sig-1"},
		{stale},
	}
	if got := fmt.Sprint(backend.snapshotDeleteBatches()); got != fmt.Sprint(wantBatches) {
		t.Errorf("deleteBatches = %s, want %v", got, wantBatches)
	}

	wantSignalCalls := []string{stale}
	if fmt.Sprint(backend.signalListCallsSnapshot()) != fmt.Sprint(wantSignalCalls) {
		t.Errorf("signalListCalls = %v, want %v", backend.signalListCallsSnapshot(), wantSignalCalls)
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

	const signalsPerSession = 700

	sessionPath := testSessions + "/old-0"

	signals := make([]string, 0, signalsPerSession)
	for j := range signalsPerSession {
		signals = append(signals, fmt.Sprintf("%s/signals/sig-%d", sessionPath, j))
	}

	wantPaths := append(append([]string(nil), signals...), sessionPath)

	backend := &fakeSessionBackend{
		createSessionID: "new-session",
		sessions: []sessionDocument{
			{id: "old-0", path: sessionPath, createdAt: testNow.Add(-10 * time.Minute)},
			{id: "new-session", path: testSessions + "/new-session", createdAt: testNow},
		},
		signals: map[string][]string{
			sessionPath: signals,
		},
	}
	repo := newTestRepository(backend)

	if _, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID); err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}

	batches := backend.snapshotDeleteBatches()
	if got, want := len(batches), 3; got != want {
		t.Fatalf("delete batch count = %d, want %d", got, want)
	}

	wantSizes := []int{500, 200, 1}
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

func TestCreateSessionBoundsStaleSessionsPerCall(t *testing.T) {
	t.Parallel()

	backend := &fakeSessionBackend{
		createSessionID: "new-session",
		signals:         map[string][]string{},
	}

	for i := range sessionCleanupMaxSessions + 2 {
		sessionPath := fmt.Sprintf("%s/old-%02d", testSessions, i)
		backend.sessions = append(backend.sessions, sessionDocument{
			id:        fmt.Sprintf("old-%02d", i),
			path:      sessionPath,
			createdAt: testNow.Add(-time.Duration(30-i) * time.Minute),
		})
	}

	repo := newTestRepository(backend)

	if _, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID); err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}

	wantSignalCalls := make([]string, 0, sessionCleanupMaxSessions)
	for i := range sessionCleanupMaxSessions {
		wantSignalCalls = append(wantSignalCalls, fmt.Sprintf("%s/old-%02d", testSessions, i))
	}

	if got := fmt.Sprint(backend.signalListCallsSnapshot()); got != fmt.Sprint(wantSignalCalls) {
		t.Errorf("signalListCalls = %s, want %v", got, wantSignalCalls)
	}

	// These stale sessions have no signals, so each cleanup deletes only its
	// session document.
	if got, want := len(backend.snapshotDeleteBatches()), sessionCleanupMaxSessions; got != want {
		t.Errorf("delete batch count = %d, want %d", got, want)
	}

	if got, want := fmt.Sprint(backend.remainingSessionIDs()), fmt.Sprint([]string{"old-10", "old-11"}); got != want {
		t.Errorf("remaining sessions after first call = %s, want %s", got, want)
	}

	// Remaining stale sessions are left for a later RequestConnection call.
	if _, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID); err != nil {
		t.Fatalf("second CreateSession() error = %v", err)
	}

	if got := backend.remainingSessionIDs(); len(got) != 0 {
		t.Errorf("remaining sessions after second call = %v, want none", got)
	}
}

func TestCreateSessionDefersStaleSessionsWhenSignalBudgetExhausted(t *testing.T) {
	t.Parallel()

	const signalsPerSession = 400

	backend := &fakeSessionBackend{
		createSessionID: "new-session",
		signals:         map[string][]string{},
	}

	for i := range 3 {
		sessionPath := fmt.Sprintf("%s/old-%d", testSessions, i)
		backend.sessions = append(backend.sessions, sessionDocument{
			id:        fmt.Sprintf("old-%d", i),
			path:      sessionPath,
			createdAt: testNow.Add(-time.Duration(30-i) * time.Minute),
		})

		signals := make([]string, 0, signalsPerSession)
		for j := range signalsPerSession {
			signals = append(signals, fmt.Sprintf("%s/signals/sig-%d", sessionPath, j))
		}

		backend.signals[sessionPath] = signals
	}

	repo := newTestRepository(backend)

	if _, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID); err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}

	// The first two sessions use 800 of the 1000-signal budget. The third
	// session does not fit in the remaining 200 and is deferred intact.
	batches := backend.snapshotDeleteBatches()
	if got, want := len(batches), 4; got != want {
		t.Fatalf("delete batch count = %d, want %d", got, want)
	}

	wantSizes := []int{400, 1, 400, 1}
	for i, batch := range batches {
		if got, want := len(batch), wantSizes[i]; got != want {
			t.Errorf("batch %d size = %d, want %d", i, got, want)
		}
	}

	if got, want := fmt.Sprint(backend.remainingSessionIDs()), fmt.Sprint([]string{"old-2"}); got != want {
		t.Errorf("remaining sessions = %s, want %s", got, want)
	}

	if got := len(backend.signals[testSessions+"/old-2"]); got != signalsPerSession {
		t.Errorf("deferred session signals were modified: %d signals remain, want %d", got, signalsPerSession)
	}

	if _, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID); err != nil {
		t.Fatalf("second CreateSession() error = %v", err)
	}

	if got := backend.remainingSessionIDs(); len(got) != 0 {
		t.Errorf("remaining sessions after second call = %v, want none", got)
	}
}

func TestCreateSessionSkipsStaleSessionWithTooManySignals(t *testing.T) {
	big := testSessions + "/big"
	small := testSessions + "/small"

	bigSignals := make([]string, 0, sessionCleanupMaxSignalsPerCall+1)
	for i := range sessionCleanupMaxSignalsPerCall + 1 {
		bigSignals = append(bigSignals, fmt.Sprintf("%s/signals/sig-%d", big, i))
	}

	backend := &fakeSessionBackend{
		createSessionID: "new-session",
		sessions: []sessionDocument{
			{id: "big", path: big, createdAt: testNow.Add(-10 * time.Minute)},
			{id: "small", path: small, createdAt: testNow.Add(-6 * time.Minute)},
		},
		signals: map[string][]string{
			big:   bigSignals,
			small: {small + "/signals/sig-1"},
		},
	}
	logs := captureLog(t)
	repo := newTestRepository(backend)

	sessionID, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID)
	if err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}

	if want := domain.SessionID("new-session"); sessionID != want {
		t.Errorf("CreateSession() = %q, want %q", sessionID, want)
	}

	wantBatches := [][]string{
		{small + "/signals/sig-1"},
		{small},
	}
	if got := fmt.Sprint(backend.snapshotDeleteBatches()); got != fmt.Sprint(wantBatches) {
		t.Errorf("deleteBatches = %s, want %v", got, wantBatches)
	}

	if got, want := fmt.Sprint(backend.remainingSessionIDs()), fmt.Sprint([]string{"big"}); got != want {
		t.Errorf("remaining sessions = %s, want %s", got, want)
	}

	entries := decodeLogEntries(t, logs)

	perSession := findLogEntry(t, entries, "cleaning up stale signaling session failed")
	if got, want := perSession["session_id"], "big"; got != want {
		t.Errorf("per-session warning session_id = %v, want %q", got, want)
	}

	if got, _ := perSession["error"].(string); !strings.Contains(got, "more than 1000 signals") {
		t.Errorf("per-session warning error = %q, want it to mention the signal limit", got)
	}

	aggregate := findLogEntry(t, entries, "cleaning up stale signaling sessions failed")
	if got, want := aggregate["session_id"], "new-session"; got != want {
		t.Errorf("aggregate warning session_id = %v, want %q", got, want)
	}

	if got, _ := aggregate["error"].(string); !strings.Contains(got, `session "big"`) {
		t.Errorf("aggregate warning error = %q, want it to mention session big", got)
	}
}

func TestCreateSessionContinuesAfterPerSessionFailureAndRetriesLater(t *testing.T) {
	oldA := testSessions + "/old-a"
	oldB := testSessions + "/old-b"

	tests := []struct {
		name            string
		configure       func(*fakeSessionBackend)
		wantErrContains string
		wantBatches     [][]string
		wantOldBSignals int
	}{
		{
			name: "list signals fails",
			configure: func(f *fakeSessionBackend) {
				f.signalListErrs = map[string]error{oldB: errors.New("signal list unavailable")}
			},
			wantErrContains: "signal list unavailable",
			wantBatches: [][]string{
				{oldA + "/signals/sig-1", oldA + "/signals/sig-2"},
				{oldA},
			},
			wantOldBSignals: 1,
		},
		{
			name: "delete signals fails",
			configure: func(f *fakeSessionBackend) {
				f.deleteErrs = map[string]error{oldB + "/signals/sig-3": errors.New("delete unavailable")}
			},
			wantErrContains: "delete unavailable",
			wantBatches: [][]string{
				{oldA + "/signals/sig-1", oldA + "/signals/sig-2"},
				{oldA},
				{oldB + "/signals/sig-3"},
			},
			wantOldBSignals: 1,
		},
		{
			name: "delete session document fails",
			configure: func(f *fakeSessionBackend) {
				f.deleteErrs = map[string]error{oldB: errors.New("session delete unavailable")}
			},
			wantErrContains: "session delete unavailable",
			wantBatches: [][]string{
				{oldA + "/signals/sig-1", oldA + "/signals/sig-2"},
				{oldA},
				{oldB + "/signals/sig-3"},
				{oldB},
			},
			wantOldBSignals: 0,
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

			if got := fmt.Sprint(backend.snapshotDeleteBatches()); got != fmt.Sprint(tt.wantBatches) {
				t.Errorf("deleteBatches = %s, want %v", got, tt.wantBatches)
			}

			// old-b's session document must remain while its cleanup failed, so
			// the next request can retry it.
			remaining := backend.remainingSessionIDs()
			if !containsString(remaining, "old-b") {
				t.Errorf("remaining sessions = %v, want old-b preserved for retry", remaining)
			}

			if containsString(remaining, "old-a") {
				t.Errorf("remaining sessions = %v, want old-a cleaned", remaining)
			}

			if got := len(backend.signals[oldB]); got != tt.wantOldBSignals {
				t.Errorf("old-b remaining signals = %d, want %d", got, tt.wantOldBSignals)
			}

			entries := decodeLogEntries(t, logs)

			perSession := findLogEntry(t, entries, "cleaning up stale signaling session failed")
			if got, want := perSession["session_id"], "old-b"; got != want {
				t.Errorf("per-session warning session_id = %v, want %q", got, want)
			}

			if got, want := perSession["edge_device_id"], string(testEdgeID); got != want {
				t.Errorf("per-session warning edge_device_id = %v, want %q", got, want)
			}

			if got, _ := perSession["error"].(string); !strings.Contains(got, tt.wantErrContains) {
				t.Errorf("per-session warning error = %q, want it to contain %q", got, tt.wantErrContains)
			}

			aggregate := findLogEntry(t, entries, "cleaning up stale signaling sessions failed")
			if got, want := aggregate["severity"], "WARNING"; got != want {
				t.Errorf("aggregate severity = %v, want %q", got, want)
			}

			if got, want := aggregate["session_id"], "new-session"; got != want {
				t.Errorf("aggregate session_id = %v, want %q", got, want)
			}

			aggregateErr, _ := aggregate["error"].(string)
			for _, want := range []string{"failed to clean up 1 stale sessions", `session "old-b"`, tt.wantErrContains} {
				if !strings.Contains(aggregateErr, want) {
					t.Errorf("aggregate error = %q, want it to contain %q", aggregateErr, want)
				}
			}

			// Once the failure clears, a later RequestConnection retries and
			// removes the remaining part of old-b.
			backend.signalListErrs = nil
			backend.deleteErrs = nil

			if _, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID); err != nil {
				t.Fatalf("retry CreateSession() error = %v", err)
			}

			if remaining := backend.remainingSessionIDs(); containsString(remaining, "old-b") {
				t.Errorf("remaining sessions after retry = %v, want old-b removed", remaining)
			}
		})
	}
}

func TestCreateSessionReturnsNewSessionWhenListingStaleSessionsFails(t *testing.T) {
	logs := captureLog(t)
	backend := newStaleSessionsBackend()
	backend.sessionListErr = errors.New("session list unavailable")
	repo := newTestRepository(backend)

	sessionID, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID)
	if err != nil {
		t.Fatalf("CreateSession() error = %v, want nil", err)
	}

	if want := domain.SessionID("new-session"); sessionID != want {
		t.Errorf("CreateSession() = %q, want %q", sessionID, want)
	}

	if batches := backend.snapshotDeleteBatches(); len(batches) != 0 {
		t.Errorf("deleteBatches = %v, want none", batches)
	}

	entries := decodeLogEntries(t, logs)
	if len(entries) != 1 {
		t.Fatalf("log entries = %d, want 1", len(entries))
	}

	entry := entries[0]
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
	if !strings.Contains(gotErr, "session list unavailable") {
		t.Errorf("error = %q, want it to contain %q", gotErr, "session list unavailable")
	}
}

func TestCreateSessionStopsSessionBatchFailureWithoutDeletingParents(t *testing.T) {
	t.Parallel()

	backend := newStaleSessionsBackend()
	backend.deleteErr = errors.New("delete unavailable")
	repo := newTestRepository(backend)

	if _, err := repo.CreateSession(context.Background(), testTenantID, testEventID, testEdgeID); err != nil {
		t.Fatalf("CreateSession() error = %v, want nil", err)
	}

	batches := backend.snapshotDeleteBatches()
	if len(batches) != 2 {
		t.Fatalf("delete batch count = %d, want 2 (one failed signals batch per session)", len(batches))
	}

	for _, batch := range batches {
		for _, path := range batch {
			if path == testSessions+"/old-a" || path == testSessions+"/old-b" {
				t.Errorf("session document %q was deleted even though its signals batch failed", path)
			}
		}
	}

	if got, want := fmt.Sprint(backend.remainingSessionIDs()), fmt.Sprint([]string{"boundary-session", "fresh-other", "missing-created-at", "new-session", "old-a", "old-b"}); got != want {
		t.Errorf("remaining sessions = %s, want %s", got, want)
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

func TestSessionExistsDelegatesToBackend(t *testing.T) {
	t.Parallel()

	t.Run("exists", func(t *testing.T) {
		t.Parallel()

		backend := &fakeSessionBackend{sessionExistsResult: true}
		repo := newTestRepository(backend)

		exists, err := repo.SessionExists(context.Background(), testTenantID, testEventID, testEdgeID, domain.SessionID("session-1"))
		if err != nil {
			t.Fatalf("SessionExists() error = %v", err)
		}

		if !exists {
			t.Error("SessionExists() = false, want true")
		}

		wantArgs := []string{"tenant-1/event-1/edge-1/session-1"}
		if fmt.Sprint(backend.sessionExistsArgs) != fmt.Sprint(wantArgs) {
			t.Errorf("sessionExistsArgs = %v, want %v", backend.sessionExistsArgs, wantArgs)
		}
	})

	t.Run("missing", func(t *testing.T) {
		t.Parallel()

		backend := &fakeSessionBackend{}
		repo := newTestRepository(backend)

		exists, err := repo.SessionExists(context.Background(), testTenantID, testEventID, testEdgeID, domain.SessionID("session-1"))
		if err != nil {
			t.Fatalf("SessionExists() error = %v", err)
		}

		if exists {
			t.Error("SessionExists() = true, want false")
		}
	})

	t.Run("backend error", func(t *testing.T) {
		t.Parallel()

		wantErr := errors.New("lookup unavailable")
		backend := &fakeSessionBackend{sessionExistsErr: wantErr}
		repo := newTestRepository(backend)

		exists, err := repo.SessionExists(context.Background(), testTenantID, testEventID, testEdgeID, domain.SessionID("session-1"))
		if !errors.Is(err, wantErr) {
			t.Errorf("SessionExists() error = %v, want %v", err, wantErr)
		}

		if exists {
			t.Error("SessionExists() = true, want false on error")
		}
	})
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

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}

	return false
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()

	var logs bytes.Buffer

	previous := slog.Default()

	slog.SetDefault(logging.NewLogger(&logs, logging.Options{Level: slog.LevelDebug, AddSource: false, ProjectID: ""}))
	t.Cleanup(func() { slog.SetDefault(previous) })

	return &logs
}

func decodeLogEntries(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()

	raw := strings.TrimSpace(logs.String())
	if raw == "" {
		t.Fatal("nothing was logged")
	}

	lines := strings.Split(raw, "\n")
	entries := make([]map[string]any, 0, len(lines))

	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}

		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("unmarshal %q: %v", line, err)
		}

		entries = append(entries, entry)
	}

	return entries
}

func findLogEntry(t *testing.T, entries []map[string]any, message string) map[string]any {
	t.Helper()

	var found map[string]any

	for _, entry := range entries {
		if entry["message"] != message {
			continue
		}

		if found != nil {
			t.Fatalf("multiple log entries with message %q", message)
		}

		found = entry
	}

	if found == nil {
		t.Fatalf("no log entry with message %q in %v", message, entries)
	}

	return found
}

func TestDocumentPathIsRelativeToTheDatabaseRoot(t *testing.T) {
	t.Parallel()

	client, err := gcpfirestore.NewClient(context.Background(), "project", option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	t.Cleanup(func() { _ = client.Close() })

	ref := client.Collection("tenants").Doc("t").Collection("sessions").Doc("s")

	got := documentPath(ref)
	if want := "tenants/t/sessions/s"; got != want {
		t.Fatalf("documentPath() = %q, want %q", got, want)
	}

	if client.Doc(ref.Path) != nil {
		t.Fatal("client.Doc() accepted the full resource name; the conversion is no longer needed")
	}

	if client.Doc(got) == nil {
		t.Fatalf("client.Doc(%q) = nil, want a document reference", got)
	}
}

func TestFirestoreSessionBackendRejectsInvalidPaths(t *testing.T) {
	t.Parallel()

	client, err := gcpfirestore.NewClient(context.Background(), "project", option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	t.Cleanup(func() { _ = client.Close() })

	backend := firestoreSessionBackend{client: client}
	invalid := "projects/project/databases/(default)/documents/tenants/t/sessions/s"

	if _, err := backend.signalDocuments(context.Background(), invalid, 1); err == nil {
		t.Error("signalDocuments() error = nil, want invalid path error")
	}

	if err := backend.deleteDocuments(context.Background(), []string{invalid}); err == nil {
		t.Error("deleteDocuments() error = nil, want invalid path error")
	}
}
