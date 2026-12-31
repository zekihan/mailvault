package sync

import (
	"strings"

	"github.com/zekihan/mailvault/internal/dedup"
	"github.com/zekihan/mailvault/internal/plugins"
)

func targetReceiptScope(target plugins.Target, scope string) string {
	if identity, ok := target.(plugins.TargetDestinationIdentity); ok && identity.DestinationIdentity() != "" {
		scope = "destination:" + identity.DestinationIdentity() + ":" + scope
	}
	if policy, ok := target.(interface{ ReceiptScope() string }); ok && policy.ReceiptScope() != "" {
		return "placement:" + dedup.ComputeContentHash([]byte(scope+"\x00"+policy.ReceiptScope()))
	}
	return scope
}

func targetDeliveryIdentity(target plugins.Target, msg *plugins.Message, identity string) string {
	if policy, ok := target.(interface {
		DeliveryIdentity(msg *plugins.Message, identity string) string
	}); ok {
		identity = policy.DeliveryIdentity(msg, identity)
	}
	var scopes []string
	if policy, ok := target.(interface{ ReceiptScope() string }); ok && policy.ReceiptScope() != "" {
		scopes = append(scopes, policy.ReceiptScope())
	}
	if destination, ok := target.(plugins.TargetDestinationIdentity); ok && destination.DestinationIdentity() != "" {
		scopes = append(scopes, destination.DestinationIdentity())
	}
	if len(scopes) > 0 {
		return "placement:" + dedup.ComputeContentHash([]byte(strings.Join(scopes, "\x00")+"\x00"+identity))
	}
	return identity
}

type backupFolderMatcher interface {
	BackupLocatorMatchesFolder(locator, folder string) bool
}

func matchesBackupPlacement(target plugins.Target, alias, candidate *plugins.BackupMessage, identity string, delivered bool) bool {
	if candidate.Locator == "" {
		return false
	}
	// A receipt proves delivery under the active policy even when the other
	// message belongs to a different mailbox generation. Without that receipt,
	// require the same scope before reusing a placement-specific checkpoint.
	if !delivered && candidate.Scope != alias.Scope &&
		(strings.HasPrefix(candidate.Scope, "placement:") || strings.HasPrefix(alias.Scope, "placement:")) {
		return false
	}
	if matcher, ok := target.(backupFolderMatcher); ok {
		if strings.HasPrefix(candidate.Scope, "placement:") != strings.HasPrefix(alias.Scope, "placement:") ||
			!matcher.BackupLocatorMatchesFolder(candidate.Locator, alias.Folder) {
			return false
		}
	}
	return targetDeliveryIdentity(target, &plugins.Message{Folder: candidate.Folder}, "hash:"+alias.RawSHA256) == identity
}
