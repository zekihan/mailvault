package sync

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/mailvault/internal/plugins"
)

func execCheckpointSQL(t *testing.T, path, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
}

func TestIncrementalResumesAfterFetchedMetadataFailure(t *testing.T) {
	ctx := t.Context()
	root := physicalTempDir(t)
	path := filepath.Join(physicalTempDir(t), "state.db")
	message := &plugins.Message{UID: "42", UIDScope: "generation-1", Folder: "Archive", Raw: []byte("Subject: checkpoint\r\n\r\nfixture\r\n")}
	source := &incrementalFixtureSource{&fixtureSource{name: "account", messages: []*plugins.Message{message}}}
	cfg, registry := repairReceiptFixture(root, source)
	store := openReceiptTestStore(ctx, t, path)
	execCheckpointSQL(t, path, `CREATE TRIGGER fail_metadata BEFORE INSERT ON messages
		BEGIN SELECT RAISE(ABORT, 'forced metadata failure'); END`)
	stats := runReceiptTestEngine(ctx, t, cfg, store, registry)
	assertStats(t, stats, 1, 0, 1)
	if !strings.Contains(stats.Results[0].Errors[0].Error(), "forced metadata failure") {
		t.Fatalf("unexpected failure: %v", stats.Results[0].Errors)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	execCheckpointSQL(t, path, "DROP TRIGGER fail_metadata")
	store = openReceiptTestStore(ctx, t, path)
	assertStats(t, runReceiptTestEngine(ctx, t, cfg, store, registry), 0, 1, 0)
	assertMaildirObjectCount(ctx, t, root, 1)
	assertRepairReceipts(ctx, t, store, root, message)
	if again := runReceiptTestEngine(ctx, t, cfg, store, registry); again.TotalFetched != 0 || again.TotalErrors != 0 {
		t.Fatalf("unexpected work after retry: %+v", again)
	}
}

type cancelAfterWriteTarget struct {
	*fixtureTarget

	cancel context.CancelFunc
}

func (target *cancelAfterWriteTarget) WriteMessage(ctx context.Context, message *plugins.Message) error {
	if err := target.fixtureTarget.WriteMessage(ctx, message); err != nil {
		return err
	}
	target.cancel()
	return nil
}

func (*cancelAfterWriteTarget) LastBackupLocator() string { return "new/fixture" }

func TestCancellationAfterWriteKeepsManifestCheckpoint(t *testing.T) {
	fixture := newEngineFixture(t)
	fixture.cfg.Pairs[0].Targets = []string{"first"}
	fixture.source.messages = fixture.source.messages[:1]
	fixture.source.messages[0].UIDScope = "generation-1"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	backup := &cancelAfterWriteTarget{fixture.targets["first"], cancel}
	fixture.registry.RegisterTarget("fixture", func(map[string]any) (plugins.Target, error) { return backup, nil })
	engine, err := NewSyncEngine(fixture.cfg, fixture.store, fixture.registry)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := engine.Run(ctx)
	if !errors.Is(err, context.Canceled) || stats == nil || stats.TotalWritten != 1 {
		t.Fatalf("interrupted run: %+v, %v", stats, err)
	}
	assertStats(t, fixture.run(t), 0, 1, 0)
	if backup.writes != 1 {
		t.Fatalf("target received %d writes across cancellation and retry", backup.writes)
	}
}

func TestUnstableUIDReceiptSurvivesMetadataCleanup(t *testing.T) {
	ctx := t.Context()
	fixture := newRepairFixture(t)
	msg := fixture.source.messages[0]
	msg.UIDScope = ""
	msg.UID = "sequence:1"
	assertStats(t, fixture.run(t), 1, 0, 0)
	execCheckpointSQL(t, fixture.statePath, "UPDATE messages SET fetched_at=datetime('now','-48 hours')")
	count, err := fixture.store.CleanOldMessages(ctx, 24*time.Hour)
	if err != nil || count != 1 {
		t.Fatalf("pruned %d metadata rows, %v", count, err)
	}
	key := fixture.targetKey(t)
	legacy, err := fixture.store.LegacyBackupCandidates(ctx, key)
	if err != nil || len(legacy) != 0 {
		t.Errorf("complete manifest misclassified after cleanup: %+v, %v", legacy, err)
	}
	for _, repair := range []bool{false, true} {
		// Older releases stored the transient sequence number in deliveries.
		execCheckpointSQL(t, fixture.statePath, "UPDATE deliveries SET uid='sequence:1'")
		msg.UID = "sequence:2"
		assertStats(t, fixture.run(t, WithRepair(repair)), 0, 1, 0)
		legacy, err = fixture.store.LegacyBackupCandidates(ctx, key)
		if err != nil || len(legacy) != 0 {
			t.Errorf("receipt unresolved after replay (repair=%t): %+v, %v", repair, legacy, err)
		}
	}
	assertMaildirObjectCount(ctx, t, fixture.root, 1)
}
