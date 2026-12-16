package firestore

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	gcpfirestore "cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/pj-hoakari/tolo-edge-bridge/internal/domain"
)

// TestEdgeRepositoryFirestoreEmulatorStaleSessionCleanup exercises the real
// Firestore backend (query filters, paths, batch commits) against the Firestore
// emulator. It is skipped unless FIRESTORE_EMULATOR_HOST is set.
func TestEdgeRepositoryFirestoreEmulatorStaleSessionCleanup(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("set FIRESTORE_EMULATOR_HOST (for example localhost:8081) to run the Firestore emulator integration test")
	}

	projectID := os.Getenv("GOOGLE_CLOUD_PROJECT")
	if projectID == "" {
		projectID = "demo-tolo"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := gcpfirestore.NewClient(ctx, projectID)
	if err != nil {
		t.Fatalf("create Firestore client: %v", err)
	}
	defer func() {
		if err := client.Close(); err != nil {
			t.Errorf("close Firestore client: %v", err)
		}
	}()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	tenantID := domain.TenantID("it-tenant-" + suffix)
	eventID := domain.EventID("it-event-" + suffix)
	edgeID := domain.EdgeID("it-edge-" + suffix)
	otherEdgeID := domain.EdgeID("it-other-edge-" + suffix)
	now := time.Now().UTC()

	sessionPath := func(edge domain.EdgeID, sessionID string) string {
		return fmt.Sprintf("tenants/%s/events/%s/edgeDevices/%s/sessions/%s",
			tenantID, eventID, edge, sessionID)
	}
	signalPath := func(edge domain.EdgeID, sessionID, signalID string) string {
		return sessionPath(edge, sessionID) + "/signals/" + signalID
	}

	setSession := func(edge domain.EdgeID, sessionID string, fields map[string]any) {
		t.Helper()

		if _, err := client.Doc(sessionPath(edge, sessionID)).Set(ctx, fields); err != nil {
			t.Fatalf("seed session %q: %v", sessionID, err)
		}
	}
	setSignal := func(edge domain.EdgeID, sessionID, signalID string) {
		t.Helper()

		if _, err := client.Doc(signalPath(edge, sessionID, signalID)).Set(ctx, map[string]any{
			"from":      "console",
			"payload":   "{}",
			"createdAt": now,
		}); err != nil {
			t.Fatalf("seed signal %q for %q: %v", signalID, sessionID, err)
		}
	}

	for _, sessionID := range []string{"stale-1", "stale-2"} {
		setSession(edgeID, sessionID, map[string]any{
			"status":    sessionStatusRequested,
			"createdAt": now.Add(-10 * time.Minute),
		})
		setSignal(edgeID, sessionID, "sig-1")
		setSignal(edgeID, sessionID, "sig-2")
	}

	setSession(edgeID, "stale-no-signals", map[string]any{
		"status":    sessionStatusRequested,
		"createdAt": now.Add(-6 * time.Minute),
	})

	for _, sessionID := range []string{"fresh-1", "fresh-2"} {
		setSession(edgeID, sessionID, map[string]any{
			"status":    sessionStatusRequested,
			"createdAt": now.Add(-time.Minute),
		})
		setSignal(edgeID, sessionID, "sig-fresh")
	}

	// Documents without createdAt are excluded by the `createdAt < cutoff`
	// query and must not be deleted.
	setSession(edgeID, "missing-created-at", map[string]any{
		"status": sessionStatusRequested,
	})

	// A stale session on another edge device must remain untouched.
	setSession(otherEdgeID, "other-edge-stale", map[string]any{
		"status":    sessionStatusRequested,
		"createdAt": now.Add(-10 * time.Minute),
	})
	setSignal(otherEdgeID, "other-edge-stale", "sig-other")

	repo := NewEdgeRepository(client)

	sessionID, err := repo.CreateSession(ctx, tenantID, eventID, edgeID)
	if err != nil {
		t.Fatalf("CreateSession() error = %v", err)
	}

	if sessionID == "" {
		t.Fatal("CreateSession() returned empty session ID")
	}

	assertDocExists(t, ctx, client, sessionPath(edgeID, string(sessionID)), true)

	for _, sessionID := range []string{"stale-1", "stale-2", "stale-no-signals"} {
		assertDocExists(t, ctx, client, sessionPath(edgeID, sessionID), false)
	}

	for _, sessionID := range []string{"stale-1", "stale-2"} {
		assertDocExists(t, ctx, client, signalPath(edgeID, sessionID, "sig-1"), false)
		assertDocExists(t, ctx, client, signalPath(edgeID, sessionID, "sig-2"), false)
	}

	for _, sessionID := range []string{"fresh-1", "fresh-2"} {
		assertDocExists(t, ctx, client, sessionPath(edgeID, sessionID), true)
		assertDocExists(t, ctx, client, signalPath(edgeID, sessionID, "sig-fresh"), true)
	}

	assertDocExists(t, ctx, client, sessionPath(edgeID, "missing-created-at"), true)
	assertDocExists(t, ctx, client, sessionPath(otherEdgeID, "other-edge-stale"), true)
	assertDocExists(t, ctx, client, signalPath(otherEdgeID, "other-edge-stale", "sig-other"), true)
}

func assertDocExists(t *testing.T, ctx context.Context, client *gcpfirestore.Client, path string, want bool) {
	t.Helper()

	_, err := client.Doc(path).Get(ctx)

	if want {
		if err != nil {
			t.Errorf("document %q error = %v, want it to exist", path, err)
		}

		return
	}

	if err == nil {
		t.Errorf("document %q exists, want it deleted", path)

		return
	}

	if status.Code(err) != codes.NotFound {
		t.Errorf("document %q error = %v, want NotFound", path, err)
	}
}
