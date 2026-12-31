package state

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/mailvault/internal/plugins"
)

func TestBackupMessageManifestPreservesSourceIdentityAndMetadata(t *testing.T) {
	store, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	want := plugins.BackupMessage{Source: "account", Target: "archive", Scope: "generation", Folder: "Sent", UID: "42", Locator: "new/message", RawSHA256: "abc", Flags: []string{"\\Seen"}, InternalDate: "2026-10-20T12:00:00Z"}
	if err := store.RecordBackupMessage(t.Context(), &want); err != nil {
		t.Fatal(err)
	}
	got, found, err := store.FindBackupMessage(t.Context(), want.Source, want.Target, want.Scope, want.Folder, want.UID)
	if err != nil || !found {
		t.Fatalf("find manifest: found=%t err=%v", found, err)
	}
	if got.Locator != want.Locator || got.RawSHA256 != want.RawSHA256 || got.InternalDate != want.InternalDate || len(got.Flags) != 1 || got.Flags[0] != want.Flags[0] {
		t.Fatalf("manifest = %+v", got)
	}
}

func TestBackupReplacementOnlyMovesMatchingAliases(t *testing.T) {
	ctx := t.Context()
	store, err := NewStore(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	original := plugins.BackupMessage{Source: "main", Target: "archive", UID: "1", Locator: "original", RawSHA256: "hash"}
	aliases := []plugins.BackupMessage{
		{Source: "alias", Target: "archive", UID: "2", Locator: "original", RawSHA256: "hash"},
		{Source: "alias", Target: "other", UID: "3", Locator: "original", RawSHA256: "hash"},
		{Source: "alias", Target: "archive", UID: "4", Locator: "distinct", RawSHA256: "hash"},
		{Source: "alias", Target: "archive", UID: "5", Locator: "original", RawSHA256: "other"},
	}
	for _, entry := range append(aliases, original) {
		if err := store.RecordBackupMessage(ctx, &entry); err != nil {
			t.Fatal(err)
		}
	}
	replacement := original
	replacement.Locator = "replacement"
	if err := store.RecordBackupReplacement(ctx, &replacement, original.Locator, true); err != nil {
		t.Fatal(err)
	}
	aliases[0].Locator = replacement.Locator
	for i := range aliases {
		want := &aliases[i]
		got, found, err := store.FindBackupMessage(ctx, want.Source, want.Target, want.Scope, want.Folder, want.UID)
		if err != nil || !found || got.Locator != want.Locator {
			t.Fatalf("alias %s: locator=%q found=%t err=%v, want %q", want.UID, got.Locator, found, err, want.Locator)
		}
	}
}

func TestBackupMessagesByHashFiltersOrdersAndUsesIndex(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := NewStore(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, item := range []plugins.BackupMessage{
		{Source: "z", Target: "archive", Scope: "b", Folder: "INBOX", UID: "2", Locator: "last", RawSHA256: "wanted"},
		{Source: "a", Target: "archive", Scope: "b", Folder: "Sent", UID: "1", Locator: "first", RawSHA256: "wanted"},
		{Source: "a", Target: "archive", Scope: "a", Folder: "Sent", UID: "9", Locator: "second", RawSHA256: "wanted"},
		{Source: "0", Target: "archive", Scope: "a", Folder: "INBOX", UID: "1", Locator: "unrelated", RawSHA256: "other"},
		{Source: "a", Target: "another-target", Scope: "a", Folder: "INBOX", UID: "1", Locator: "other-target", RawSHA256: "wanted"},
	} {
		if err := store.RecordBackupMessage(ctx, &item); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.BackupMessagesByHash(ctx, "archive", "wanted")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"second", "first", "last"}
	if len(got) != len(want) {
		t.Fatalf("matching rows = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Locator != want[i] {
			t.Fatalf("row %d locator = %q, want %q", i, got[i].Locator, want[i])
		}
	}

	rows, err := store.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+backupMessagesByHashQuery, "archive", "wanted")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "SEARCH backup_messages USING INDEX idx_backup_messages_target_hash_order (target_name=? AND raw_sha256=?)") || strings.Contains(joined, "USE TEMP B-TREE") {
		t.Fatalf("query plan does not use ordered composite index: %s", joined)
	}
}

func TestBackupHashIndexIsAddedToExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := NewStore(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(t.Context(), `DROP INDEX idx_backup_messages_target_hash_order`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewStore(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var exists bool
	if err := store.db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='idx_backup_messages_target_hash_order')`).Scan(&exists); err != nil || !exists {
		t.Fatalf("composite index exists=%t err=%v", exists, err)
	}
}

func TestLegacyBackupCandidatesRetainUnknownAndExcludeManifestedDeliveries(t *testing.T) {
	ctx := t.Context()
	store, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.UpsertSource(ctx, "src", "imap", "host", "user"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkMessageFetched(ctx, "src", "INBOX", "1", "<id>", "hash-one", 1, ""); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkDelivered(ctx, "target", "hash:hash-one", "src", "INBOX", "1"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordBackupMessage(ctx, &plugins.BackupMessage{Source: "src", Target: "target", Scope: "scope", Folder: "INBOX", UID: "1", Locator: "object-1", RawSHA256: "hash-one"}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkDelivered(ctx, "target", "mid:unknown", "src", "INBOX", "2"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE messages SET fetched_at=datetime('now','-48 hours')"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CleanOldMessages(ctx, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	candidates, err := store.LegacyBackupCandidates(ctx, "target")
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].UID != "2" || candidates[0].RawSHA256 != "" {
		t.Fatalf("legacy candidates = %+v; want only the unmatched delivery with no hash", candidates)
	}
}

func TestLegacyCandidatesRecognizeContentKeyedPOPManifest(t *testing.T) {
	ctx := t.Context()
	store, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.MarkDelivered(ctx, "target", "hash:original-hash", "pop", "INBOX", "sequence:1"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordBackupMessage(ctx, &plugins.BackupMessage{Source: "pop", Target: "target", Folder: "INBOX", UID: "content:original-hash", RawSHA256: "original-hash", Locator: "new/message"}); err != nil {
		t.Fatal(err)
	}
	candidates, err := store.LegacyBackupCandidates(ctx, "target")
	if err != nil || len(candidates) != 0 {
		t.Fatalf("content manifest treated as legacy: %+v %v", candidates, err)
	}
}

func recordBackupFixtures(t *testing.T, store *Store) {
	t.Helper()
	ctx := t.Context()
	items := []plugins.BackupMessage{
		{Source: "z", Target: "archive", UID: "2", Locator: "second", Flags: []string{"seen"}},
		{Source: "a", Target: "archive", UID: "1", Locator: "first"},
		{Source: "a", Target: "other", UID: "1", Locator: "hidden"},
	}
	for i := range items {
		if err := store.RecordBackupMessage(ctx, &items[i]); err != nil {
			t.Fatal(err)
		}
	}
}

func checkBackupManifest(t *testing.T, store *Store) {
	t.Helper()
	items, err := store.BackupMessages(t.Context(), "archive")
	if err != nil || len(items) != 2 || items[0].Locator != "first" || items[1].Locator != "second" || len(items[1].Flags) != 1 {
		t.Fatalf("manifest: %+v, %v", items, err)
	}
}

func checkSupersededObjects(t *testing.T, store *Store) {
	t.Helper()
	ctx := t.Context()
	if err := store.MarkBackupObjectSuperseded(ctx, "archive", "old", "new"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkBackupObjectSuperseded(ctx, "other", "hidden", "new"); err != nil {
		t.Fatal(err)
	}
	objects, err := store.SupersededBackupObjects(ctx, "archive")
	if err != nil || len(objects) != 1 || !objects["old"] {
		t.Fatalf("superseded: %v, %v", objects, err)
	}
}

func checkInvalidFlagsRejected(t *testing.T, store *Store) {
	t.Helper()
	if _, err := store.db.ExecContext(t.Context(), `UPDATE backup_messages SET flags_json='invalid' WHERE target_name='archive'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BackupMessages(t.Context(), "archive"); err == nil {
		t.Fatal("invalid flags accepted")
	}
}

func TestBackupManifestListingAndSupersededObjects(t *testing.T) {
	store, err := NewStore(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	recordBackupFixtures(t, store)
	checkBackupManifest(t, store)
	checkSupersededObjects(t, store)
	checkInvalidFlagsRejected(t, store)
}

func TestKnownUIDsAreScoped(t *testing.T) {
	ctx := t.Context()
	store, err := NewStore(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.MarkUIDDelivered(ctx, "source", "target", "scope", "folder", "1"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkUIDDelivered(ctx, "source", "target", "scope", "other", "2"); err != nil {
		t.Fatal(err)
	}
	got, err := store.KnownUIDs(ctx, "source", "target", "scope", "folder")
	if err != nil || len(got) != 1 || !got["1"] {
		t.Fatalf("known UIDs: %v, %v", got, err)
	}
}
