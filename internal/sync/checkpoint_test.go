package sync

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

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
