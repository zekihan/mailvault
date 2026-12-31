package sync

import (
	"context"
	"errors"
	"fmt"

	"github.com/zekihan/mailvault/internal/dedup"
	"github.com/zekihan/mailvault/internal/plugins"
)

type repairRecord struct {
	locator string
	hash    string
}

// The mbox listing includes a framing LF when the original message lacked a
// final newline. Use the recorded raw length only for a matching record extent.
func (engine *SyncEngine) repairRecordResolver(ctx context.Context, tgt plugins.Target) (func(string) repairRecord, error) {
	matcher, ok := tgt.(interface {
		CanonicalBackupLocator(locator string) string
		BackupLocatorsEquivalent(current, recorded string) bool
	})
	if !ok {
		return func(locator string) repairRecord { return repairRecord{locator: locator} }, nil
	}
	entries, err := engine.stateStore.BackupMessages(ctx, plugins.TargetStateKey(tgt))
	if err != nil {
		return nil, err
	}
	records := make(map[string]repairRecord, len(entries))
	for i := range entries {
		entry := &entries[i]
		key := matcher.CanonicalBackupLocator(entry.Locator)
		record := repairRecord{locator: entry.Locator, hash: entry.RawSHA256}
		if prior, exists := records[key]; exists && prior != record {
			record = repairRecord{}
		}
		records[key] = record
	}
	return func(current string) repairRecord {
		record, found := records[matcher.CanonicalBackupLocator(current)]
		if !found {
			return repairRecord{locator: current}
		}
		if !matcher.BackupLocatorsEquivalent(current, record.locator) {
			return repairRecord{}
		}
		return record
	}, nil
}

func checkRepairEntry(ctx context.Context, reader plugins.TargetBackupReader, entry *plugins.BackupMessage) error {
	msg, err := reader.ReadBackupMessage(ctx, entry.Locator)
	if err != nil {
		return fmt.Errorf("repair unresolved for %q (source folder %q, UID %s): %w", entry.Locator, entry.Folder, entry.UID, err)
	}
	if dedup.ComputeContentHash(msg.Raw) != entry.RawSHA256 {
		return fmt.Errorf("repair unresolved for %q (source folder %q, UID %s): %w: checksum mismatch (source may no longer contain the message)", entry.Locator, entry.Folder, entry.UID, plugins.ErrBackupMessageCorrupt)
	}
	return nil
}

// A message can return under a new UID after its last archived copy was
// damaged. Only reconnect the old UID to verified bytes delivered by this run.
func (engine *SyncEngine) reconcileRepairAlias(ctx context.Context, tgt plugins.Target, reader plugins.TargetBackupReader, entry *plugins.BackupMessage, issue error) error {
	missing := errors.Is(issue, plugins.ErrBackupMessageMissing)
	if !missing && !errors.Is(issue, plugins.ErrBackupMessageCorrupt) {
		return issue
	}
	delivery := engine.lockDelivery(tgt)
	if delivery == nil {
		return issue
	}
	delivery.mu.Lock()
	defer delivery.mu.Unlock()
	identity := targetDeliveryIdentity(tgt, &plugins.Message{Folder: entry.Folder}, "hash:"+entry.RawSHA256)
	if !delivery.seen[identity] {
		return issue
	}
	aliases, err := engine.stateStore.BackupMessagesByHash(ctx, entry.Target, entry.RawSHA256)
	if err != nil {
		return errors.Join(issue, err)
	}
	for i := range aliases {
		alias := &aliases[i]
		if alias.Source != entry.Source || alias.Locator == entry.Locator || !matchesBackupPlacement(tgt, entry, alias, identity, false) {
			continue
		}
		if err := checkRepairEntry(ctx, reader, alias); err != nil {
			continue
		}
		if err := engine.stateStore.RecordBackupReplacement(ctx, alias, entry.Locator, !missing); err != nil {
			return errors.Join(issue, fmt.Errorf("reconnect backup alias: %w", err))
		}
		return nil
	}
	return issue
}

func checkRepairLegacyEntry(ctx context.Context, engine *SyncEngine, tgt plugins.Target, entry *plugins.BackupMessage) error {
	_, found, err := engine.findBackupByHash(ctx, tgt, &plugins.Message{Folder: entry.Folder}, entry.RawSHA256)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("repair unresolved for legacy source folder %q UID %s: no matching backup or current source copy", entry.Folder, entry.UID)
	}
	return nil
}

func validateLegacyEntries(ctx context.Context, engine *SyncEngine, src plugins.Source, tgt plugins.Target, legacy []plugins.BackupMessage, failures []error) []error {
	for i := range legacy {
		entry := &legacy[i]
		if entry.Source != src.Name() {
			continue
		}
		if entry.RawSHA256 == "" {
			failures = append(failures, fmt.Errorf("repair unresolved for legacy source folder %q UID %s: no historical checksum or current source copy", entry.Folder, entry.UID))
			continue
		}
		if err := checkRepairLegacyEntry(ctx, engine, tgt, entry); err != nil {
			failures = append(failures, err)
		}
	}
	return failures
}

func (engine *SyncEngine) validateRepairedBackups(ctx context.Context, src plugins.Source, tgt plugins.Target) []error {
	reader, ok := tgt.(plugins.TargetBackupReader)
	if !ok {
		return []error{fmt.Errorf("target %q does not support verification", tgt.Name())}
	}
	stateTarget := plugins.TargetStateKey(tgt)
	entries, err := engine.stateStore.BackupMessages(ctx, stateTarget)
	if err != nil {
		return []error{err}
	}
	var failures []error
	checked := make(map[string]bool)
	for i := range entries {
		entry := &entries[i]
		if entry.Source != src.Name() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return append(failures, err)
		}
		key := entry.Locator + "\x00" + entry.RawSHA256
		if checked[key] {
			continue
		}
		checked[key] = true
		if issue := checkRepairEntry(ctx, reader, entry); issue != nil {
			if err := engine.reconcileRepairAlias(ctx, tgt, reader, entry, issue); err != nil {
				failures = append(failures, err)
			}
		}
	}
	legacy, err := engine.stateStore.LegacyBackupCandidates(ctx, stateTarget)
	if err != nil {
		return append(failures, err)
	}
	return validateLegacyEntries(ctx, engine, src, tgt, legacy, failures)
}
