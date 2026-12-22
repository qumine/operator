package objectstore

import (
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

const expiryDir = ".expiry"

// StagingKey is where b's upload is staged: under the prefix its final key
// recorded when it started, which a later prefix change does not move.
// Namespaces cannot start with a dot, so staging keys never collide with
// final keys.
func StagingKey(loc *v1alpha1.MinecraftBackupLocation, b *v1alpha1.MinecraftBackup) string {
	prefix := loc.Spec.ObjectStore.Prefix
	if os := b.Status.ObjectStore; os != nil {
		prefix = strings.TrimSuffix(strings.TrimSuffix(os.Key, OwnKey(b)), "/")
	}
	return joinKey(prefix, ".staging", string(b.UID), "archive")
}

func FinalKey(loc *v1alpha1.MinecraftBackupLocation, b *v1alpha1.MinecraftBackup) string {
	return joinKey(loc.Spec.ObjectStore.Prefix, OwnKey(b))
}

// OwnKey is the end of b's final key.
func OwnKey(b *v1alpha1.MinecraftBackup) string {
	return b.Namespace + "/" + string(b.Spec.ServerUID) + "/" + string(b.UID)
}

func joinKey(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "/")
}

// KeyBelongsTo is the deletion guard: the key must end in the backup's own
// namespace, server UID and UID.
func KeyBelongsTo(key string, b *v1alpha1.MinecraftBackup) bool {
	_, ok := splitOwnKey(key, b)
	return ok
}

// KeyPrefix is the location prefix of the final key b recorded.
func KeyPrefix(b *v1alpha1.MinecraftBackup) (string, bool) {
	if b.Status.ObjectStore == nil {
		return "", false
	}
	return splitOwnKey(b.Status.ObjectStore.Key, b)
}

// Strip the components of OwnKey from the end to avoid building a full
// suffix for every backup at a shared location.
func splitOwnKey(key string, b *v1alpha1.MinecraftBackup) (string, bool) {
	for _, part := range [...]string{string(b.UID), "/", string(b.Spec.ServerUID), "/", b.Namespace} {
		var ok bool
		if key, ok = strings.CutSuffix(key, part); !ok {
			return "", false
		}
	}
	if key == "" {
		return "", true
	}
	if prefix, ok := strings.CutSuffix(key, "/"); ok {
		return prefix, true
	}
	return "", false
}

var uidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ArchiveKey reports whether a key below the prefix has the shape of the
// final keys the operator writes: <namespace>/<server UID>/<backup UID>.
func ArchiveKey(parts []string) bool {
	return len(parts) == 3 && len(validation.IsDNS1123Label(parts[0])) == 0 &&
		uidPattern.MatchString(parts[1]) && uidPattern.MatchString(parts[2])
}

// expiryKey is where an archive's expiry is recorded in a store without
// object tags: <prefix>/.expiry/<namespace>/<server UID>/<backup UID>. Like a
// staging key, it never collides with a final key.
func expiryKey(key string) (string, bool) {
	parts := strings.Split(key, "/")
	n := len(parts) - 3
	if n < 0 || !ArchiveKey(parts[n:]) || n > 0 && parts[n-1] == expiryDir {
		return "", false
	}
	return joinKey(strings.Join(parts[:n], "/"), expiryDir, strings.Join(parts[n:], "/")), true
}
