package sync

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/zekihan/mailvault/internal/plugins"
	"github.com/zekihan/mailvault/internal/state"
)

func TestRecordBackupAliasUsesHashMatchesAndPlacementOrder(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name   string
		target plugins.Target
		folder string
		want   string
	}{
		{name: "flat uses first deterministic candidate", target: &fixtureTarget{name: "first"}, folder: "Starred", want: "a-inbox"},
		{name: "preserved placement selects matching folder", target: &placementTarget{&fixtureTarget{name: "first"}}, folder: "Starred", want: "z-starred"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storePath := filepath.Join(physicalTempDir(t), "state.db")
			store, err := state.NewStore(ctx, storePath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			source := &fixtureSource{name: "account"}
			const hash = "same-hash"
			for _, row := range []struct{ source, folder, locator, target, rowHash string }{
				{source: "z-source", folder: "Starred", locator: "z-starred", target: "first", rowHash: hash},
				{source: "a-source", folder: "INBOX", locator: "a-inbox", target: "first", rowHash: hash},
				{source: "0-other-target", folder: "Starred", locator: "wrong-target", target: "second", rowHash: hash},
				{source: "0-unrelated", folder: "Starred", locator: "unrelated", target: "first", rowHash: "other-hash"},
			} {
				if err := store.RecordBackupMessage(ctx, &plugins.BackupMessage{Source: row.source, Target: row.target, Scope: "scope", Folder: row.folder, UID: "1", Locator: row.locator, RawSHA256: row.rowHash}); err != nil {
					t.Fatal(err)
				}
			}
			// A malformed unrelated row used to make loading the whole manifest fail.
			db, err := sql.Open("sqlite", storePath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(ctx, `INSERT INTO backup_messages(source_name,target_name,scope,folder,uid,locator,raw_sha256,flags_json) VALUES(?,?,?,?,?,?,?,?)`, "broken", "first", "scope", "INBOX", "2", "broken", "other-hash", "{"); err != nil {
				t.Fatal(err)
			}
			msg := &plugins.Message{UID: "2", UIDScope: "scope", Folder: tc.folder}
			if err := (&SyncEngine{stateStore: store}).recordBackupAlias(ctx, source, tc.target, msg, hash); err != nil {
				t.Fatalf("record alias: %v", err)
			}
			entry, found, err := store.FindBackupMessage(ctx, "account", plugins.TargetStateKey(tc.target), targetReceiptScope(tc.target, "scope"), tc.folder, "2")
			if err != nil || !found {
				t.Fatalf("find alias: found=%t err=%v", found, err)
			}
			if entry.Locator != tc.want {
				t.Fatalf("alias locator = %q, want %q", entry.Locator, tc.want)
			}
		})
	}
}

func TestRecordBackupAliasWithoutMatchingPlacementIsNoOp(t *testing.T) {
	ctx := t.Context()
	fixture := newEngineFixture(t)
	if err := fixture.store.RecordBackupMessage(ctx, &plugins.BackupMessage{Source: "account", Target: "first", Scope: "scope", Folder: "INBOX", UID: "1", Locator: "inbox", RawSHA256: "hash"}); err != nil {
		t.Fatal(err)
	}
	target := &placementTarget{&fixtureTarget{name: "first"}}
	if err := (&SyncEngine{stateStore: fixture.store}).recordBackupAlias(ctx, fixture.source, target, &plugins.Message{UID: "2", UIDScope: "scope", Folder: "Starred"}, "hash"); err != nil {
		t.Fatal(err)
	}
	entries, err := fixture.store.BackupMessages(ctx, "first")
	if err != nil || len(entries) != 1 {
		t.Fatalf("manifest after unmatched alias: %d entries, %v; want original only", len(entries), err)
	}
}

func TestBackupAliasStaysInActivePlacement(t *testing.T) {
	fixture := newRepairFixture(t)
	ctx := t.Context()
	assertStats(t, fixture.run(t), 1, 0, 0)
	flat := fixture.locator(t)
	fixture.cfg.Targets[0].Config["preserve_folders"] = true
	assertStats(t, fixture.run(t), 1, 0, 0)
	entries, err := fixture.store.BackupMessages(ctx, fixture.targetKey(t))
	if err != nil || len(entries) != 2 {
		t.Fatalf("manifest after switching layout: %+v, %v", entries, err)
	}
	var preserved string
	for i := range entries {
		if filepath.Join(fixture.root, filepath.FromSlash(entries[i].Locator)) != flat {
			preserved = entries[i].Locator
		}
	}
	if preserved == "" {
		t.Fatal("no preserved copy")
	}
	duplicate := *fixture.source.messages[0]
	duplicate.UID = "2"
	fixture.source.messages = append(fixture.source.messages, &duplicate)
	assertStats(t, fixture.run(t, WithForceFetchAll(true)), 0, 2, 0)
	duplicate.UIDScope = "another-generation"
	fixture.source.messages = []*plugins.Message{&duplicate}
	assertStats(t, fixture.run(t), 0, 1, 0)
	entries, err = fixture.store.BackupMessages(ctx, fixture.targetKey(t))
	if err != nil || len(entries) != 4 {
		t.Fatalf("manifest after redelivery: %+v, %v", entries, err)
	}
	var preservedCount int
	for i := range entries {
		if entries[i].Locator == preserved {
			preservedCount++
		}
	}
	if preservedCount != 3 {
		t.Fatalf("preserved copy referenced by %d UIDs, want 3", preservedCount)
	}
}

func TestIncrementalResumesManifestUnderNewUID(t *testing.T) {
	fixture := newRepairFixture(t)
	ctx := t.Context()
	addDeliveryFailureTrigger(ctx, t, fixture.statePath)
	stats := runReceiptTestEngine(ctx, t, fixture.cfg, fixture.store, fixture.registry)
	assertStats(t, stats, 1, 0, 1)
	execCheckpointSQL(t, fixture.statePath, "DROP TRIGGER fail_delivery_receipt")
	fixture.source.messages[0].UID = "2"
	if preview := fixture.run(t, WithDryRun(true)); preview.TotalWritten != 0 || preview.TotalSkipped != 1 {
		t.Errorf("preview predicted %d additional copies, want none", preview.TotalWritten)
	}
	assertStats(t, fixture.run(t), 0, 1, 0)
	assertMaildirObjectCount(ctx, t, fixture.root, 1)
	entries, err := fixture.store.BackupMessages(ctx, fixture.targetKey(t))
	if err != nil || len(entries) != 2 || entries[0].Locator != entries[1].Locator {
		t.Fatalf("retry aliases: %+v, %v", entries, err)
	}
}

func TestRepairDoesNotAdoptPreservedFolderAsFlatBackup(t *testing.T) {
	fixture := newRepairFixture(t)
	fixture.cfg.Targets[0].Config["preserve_folders"] = true
	assertStats(t, fixture.run(t), 1, 0, 0)
	fixture.cfg.Targets[0].Config["preserve_folders"] = false
	assertStats(t, fixture.run(t, WithRepair(true)), 1, 0, 0)
	if got := storedMessageCount(t, fixture.root); got != 1 {
		t.Fatalf("flat copies = %d, want 1", got)
	}
	assertMaildirObjectCount(t.Context(), t, fixture.root, 2)
	assertStats(t, fixture.run(t, WithRepair(true)), 0, 1, 0)
}
