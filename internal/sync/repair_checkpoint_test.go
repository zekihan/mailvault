package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zekihan/mailvault/internal/plugins"
)

func TestRepairDoesNotCheckpointUnreadableReplacement(t *testing.T) {
	ctx := t.Context()
	fixture := newEngineFixture(t)
	fixture.cfg.Pairs[0].Targets = []string{"first"}
	fixture.source.messages = fixture.source.messages[:1]
	msg := fixture.source.messages[0]
	msg.UIDScope = "generation-1"
	backup := &sameLocatorRepairTarget{name: "first", locator: "replacement", message: msg}
	fixture.registry.RegisterTarget("fixture", func(map[string]any) (plugins.Target, error) { return backup, nil })
	original := plugins.BackupMessage{
		Source: fixture.source.Name(), Target: backup.Name(), Scope: msg.UIDScope, Folder: msg.Folder,
		UID: msg.UID, Locator: "original", RawSHA256: msg.ContentHash,
	}
	if err := fixture.store.RecordBackupMessage(ctx, &original); err != nil {
		t.Fatal(err)
	}
	stats := fixture.run(t, WithRepair(true))
	if stats.TotalWritten != 1 || stats.TotalErrors == 0 {
		t.Fatalf("unreadable replacement: %+v", stats)
	}
	known, err := fixture.store.KnownUIDs(ctx, original.Source, original.Target, original.Scope, original.Folder)
	if err != nil || known[msg.UID] {
		t.Errorf("unreadable replacement recorded a UID receipt: %v, %v", known, err)
	}
	delivered, err := fixture.store.DeliveryExists(ctx, original.Target, "hash:"+msg.ContentHash)
	if err != nil || delivered {
		t.Errorf("unreadable replacement recorded a delivery: %v, %v", delivered, err)
	}
	entries, err := fixture.store.BackupMessages(ctx, original.Target)
	if err != nil || len(entries) != 1 || entries[0].Locator != original.Locator {
		t.Errorf("unreadable replacement changed the manifest: %+v, %v", entries, err)
	}
}

func TestRepairKeepsAliasesWithNoRemainingSourceUID(t *testing.T) {
	for _, damage := range []string{"missing", "corrupt"} {
		t.Run(damage, func(t *testing.T) {
			fixture := newRepairFixture(t)
			msg := *fixture.source.messages[0]
			msg.UID = "2"
			msg.Flags = []string{"custom"}
			fixture.source.messages = append(fixture.source.messages, &msg)
			assertStats(t, fixture.run(t), 1, 1, 0)
			stateTarget := fixture.targetKey(t)
			entries, err := fixture.store.BackupMessages(t.Context(), stateTarget)
			if err != nil || len(entries) != 2 || entries[0].Locator != entries[1].Locator {
				t.Fatalf("initial manifest: %+v, %v", entries, err)
			}
			old := entries[0].Locator
			file := filepath.Join(fixture.root, filepath.FromSlash(old))
			if damage == "missing" {
				err = os.Remove(file)
			} else {
				err = os.WriteFile(file, []byte("damaged fixture"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			fixture.source.messages = fixture.source.messages[:1]
			assertStats(t, fixture.run(t, WithRepair(true)), 1, 0, 0)
			entries, err = fixture.store.BackupMessages(t.Context(), stateTarget)
			if err != nil || len(entries) != 2 || entries[0].Locator == old || entries[0].Locator != entries[1].Locator {
				t.Fatalf("repaired manifest: %+v, %v", entries, err)
			}
			if len(entries[1].Flags) != 1 || entries[1].Flags[0] != "custom" {
				t.Fatalf("alias metadata changed: %+v", entries[1])
			}
			assertStats(t, fixture.run(t, WithRepair(true)), 0, 1, 0)
		})
	}
}

func TestRepairCommitsHistoryAndManifestTogether(t *testing.T) {
	for _, table := range []string{"backup_messages", "superseded_backup_objects"} {
		t.Run(table, func(t *testing.T) {
			ctx := t.Context()
			fixture := newRepairFixture(t)
			assertStats(t, fixture.run(t), 1, 0, 0)
			original := fixture.locator(t)
			if err := os.WriteFile(original, []byte("damaged fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			key := fixture.targetKey(t)
			execCheckpointSQL(t, fixture.statePath, "CREATE TRIGGER fail_repair BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT, 'forced repair failure'); END")
			stats := runReceiptTestEngine(ctx, t, fixture.cfg, fixture.store, fixture.registry, WithRepair(true))
			if stats.TotalWritten != 1 || stats.TotalErrors == 0 {
				t.Fatalf("failed checkpoint lost the physical write or error: %+v", stats)
			}
			history, err := fixture.store.SupersededBackupObjects(ctx, key)
			if err != nil || len(history) != 0 || fixture.locator(t) != original {
				t.Fatalf("failed repair changed manifest or history: %+v, %v", history, err)
			}
			execCheckpointSQL(t, fixture.statePath, "DROP TRIGGER fail_repair")
			assertStats(t, fixture.run(t, WithRepair(true)), 0, 1, 0)
			assertMaildirObjectCount(ctx, t, fixture.root, 2)
			history, err = fixture.store.SupersededBackupObjects(ctx, key)
			if err != nil || len(history) != 1 || fixture.locator(t) == original {
				t.Fatalf("retry failed to adopt replacement: %+v, %v", history, err)
			}
		})
	}
}

func TestRepairReconcilesByteIdenticalMessageUnderNewUID(t *testing.T) {
	for _, damage := range []string{"missing", "corrupt"} {
		t.Run(damage, func(t *testing.T) {
			fixture := newRepairFixture(t)
			msg := fixture.source.messages[0]
			msg.Flags = []string{"before"}
			assertStats(t, fixture.run(t), 1, 0, 0)
			original := fixture.locator(t)
			var err error
			if damage == "missing" {
				err = os.Remove(original)
			} else {
				err = os.WriteFile(original, []byte("damaged fixture"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			msg.UID = "7"
			msg.Flags = []string{"after"}
			assertStats(t, fixture.run(t, WithRepair(true)), 1, 0, 0)
			ctx := t.Context()
			key := fixture.targetKey(t)
			entries, err := fixture.store.BackupMessages(ctx, key)
			if err != nil || len(entries) != 2 || entries[0].Locator != entries[1].Locator ||
				len(entries[0].Flags) != 1 || entries[0].Flags[0] != "before" || len(entries[1].Flags) != 1 || entries[1].Flags[0] != "after" {
				t.Fatalf("recovered aliases: %+v, %v", entries, err)
			}
			history, err := fixture.store.SupersededBackupObjects(ctx, key)
			wantHistory := 0
			if damage == "corrupt" {
				wantHistory = 1
			}
			if err != nil || len(history) != wantHistory {
				t.Fatalf("repair history: %+v, %v", history, err)
			}
			assertStats(t, fixture.run(t, WithRepair(true)), 0, 1, 0)
		})
	}
}

func TestRepairRejectsNewUIDInDifferentPreservedFolder(t *testing.T) {
	fixture := newRepairFixture(t)
	fixture.cfg.Targets[0].Config["preserve_folders"] = true
	fixture.cfg.Sources[0].Folders = []string{"INBOX", "Sent"}
	assertStats(t, fixture.run(t), 1, 0, 0)
	if err := os.Remove(fixture.locator(t)); err != nil {
		t.Fatal(err)
	}
	msg := fixture.source.messages[0]
	msg.UID, msg.Folder = "7", "Sent"
	stats := runReceiptTestEngine(t.Context(), t, fixture.cfg, fixture.store, fixture.registry, WithRepair(true))
	assertStats(t, stats, 1, 0, 1)
	entries, err := fixture.store.BackupMessages(t.Context(), fixture.targetKey(t))
	if err != nil || len(entries) != 2 || entries[0].Locator == entries[1].Locator {
		t.Fatalf("cross-folder aliases: %+v, %v", entries, err)
	}
}

func TestRepairResumesNewUIDAfterAliasCommitFailure(t *testing.T) {
	fixture := newRepairFixture(t)
	assertStats(t, fixture.run(t), 1, 0, 0)
	original := fixture.locator(t)
	if err := os.WriteFile(original, []byte("damaged fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.source.messages[0].UID = "7"
	execCheckpointSQL(t, fixture.statePath, "CREATE TRIGGER fail_history BEFORE INSERT ON superseded_backup_objects BEGIN SELECT RAISE(ABORT, 'forced history failure'); END")
	ctx := t.Context()
	stats := runReceiptTestEngine(ctx, t, fixture.cfg, fixture.store, fixture.registry, WithRepair(true))
	assertStats(t, stats, 1, 0, 1)
	key := fixture.targetKey(t)
	before, err := fixture.store.BackupMessages(ctx, key)
	if err != nil || len(before) != 2 || before[0].Locator == before[1].Locator {
		t.Fatalf("old alias moved before history committed: %+v, %v", before, err)
	}
	execCheckpointSQL(t, fixture.statePath, "DROP TRIGGER fail_history")
	assertStats(t, fixture.run(t, WithRepair(true)), 0, 1, 0)
	after, err := fixture.store.BackupMessages(ctx, key)
	if err != nil || len(after) != 2 || after[0].Locator != before[1].Locator || after[1].Locator != before[1].Locator {
		t.Fatalf("retry failed to reuse the first verified copy: %+v, %v", after, err)
	}
	assertMaildirObjectCount(ctx, t, fixture.root, 2)
}
