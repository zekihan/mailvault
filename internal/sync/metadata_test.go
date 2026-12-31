package sync

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zekihan/mailvault/internal/plugins"
)

func TestFailedForcedRefreshPreservesArchivedFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Maildir flag filenames are unsupported on Windows")
	}
	fixture := newRepairFixture(t)
	fixture.cfg.Targets[0].Config["preserve_flags"] = true
	msg := fixture.source.messages[0]
	msg.Flags = []string{"\\Seen"}
	assertStats(t, fixture.run(t), 1, 0, 0)
	if err := os.WriteFile(fixture.locator(t), []byte("damaged copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	msg.Flags = []string{"\\Flagged"}
	ctx := t.Context()
	stats := runReceiptTestEngine(ctx, t, fixture.cfg, fixture.store, fixture.registry, WithForceFetchAll(true), WithRefreshFlags(true))
	assertStats(t, stats, 0, 1, 1)
	entries, err := fixture.store.BackupMessages(ctx, fixture.targetKey(t))
	if err != nil || len(entries) != 1 || len(entries[0].Flags) != 1 || entries[0].Flags[0] != "\\Seen" {
		t.Fatalf("failed refresh replaced archived flags: %+v, %v", entries, err)
	}
}

func TestFlagRenameKeepsSharedCopyRepairable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Maildir flag filenames are unsupported on Windows")
	}
	fixture := newRepairFixture(t)
	fixture.cfg.Targets[0].Config["preserve_flags"] = true
	alias := *fixture.source.messages[0]
	alias.UID = "2"
	alias.Flags = []string{"custom"}
	fixture.source.messages = append(fixture.source.messages, &alias)
	assertStats(t, fixture.run(t), 1, 1, 0)
	fixture.source.messages = fixture.source.messages[:1]
	fixture.source.messages[0].Flags = []string{"\\Seen"}
	assertStats(t, fixture.run(t, WithForceFetchAll(true), WithRefreshFlags(true)), 0, 1, 0)
	entries, err := fixture.store.BackupMessages(t.Context(), fixture.targetKey(t))
	if err != nil || len(entries) != 2 || len(entries[1].Flags) != 1 || entries[1].Flags[0] != "custom" {
		t.Fatalf("aliases after refresh: %+v, %v", entries, err)
	}
	if !strings.HasSuffix(entries[0].Locator, ":2,S") || entries[0].Locator != entries[1].Locator ||
		len(entries[0].Flags) != 1 || entries[0].Flags[0] != "\\Seen" {
		t.Fatalf("expected both aliases to follow the renamed file: %+v", entries)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, filepath.FromSlash(entries[0].Locator)), []byte("damaged copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertStats(t, fixture.run(t, WithRepair(true)), 1, 0, 0)
}

func TestMetadataRefreshPersistsKeywordsAndHonorsDryRun(t *testing.T) {
	for _, dry := range []bool{false, true} {
		fixture := newEngineFixture(t)
		engine, err := NewSyncEngine(fixture.cfg, fixture.store, fixture.registry, WithDryRun(dry))
		if err != nil {
			t.Fatal(err)
		}
		msg := &plugins.Message{UIDScope: "scope", Folder: "INBOX", UID: "1", Flags: []string{"\\Seen", "custom"}}
		entry := plugins.BackupMessage{Source: fixture.source.Name(), Target: fixture.targets["first"].Name(), Scope: "scope", Folder: "INBOX", UID: "1", Locator: "locator", RawSHA256: "hash", Flags: []string{"\\Flagged"}}
		if err := fixture.store.RecordBackupMessage(t.Context(), &entry); err != nil {
			t.Fatal(err)
		}
		if err := engine.refreshMetadata(t.Context(), fixture.source, fixture.targets["first"], msg); err != nil {
			t.Fatal(err)
		}
		saved, found, err := fixture.store.FindBackupMessage(t.Context(), entry.Source, entry.Target, entry.Scope, entry.Folder, entry.UID)
		if err != nil || !found {
			t.Fatalf("manifest: %v", err)
		}
		if dry {
			if len(saved.Flags) != 1 || saved.Flags[0] != "\\Flagged" {
				t.Fatal("dry run changed flags")
			}
		} else if len(saved.Flags) != 2 || saved.Flags[1] != "custom" {
			t.Fatalf("flags: %v", saved.Flags)
		}
	}
}
