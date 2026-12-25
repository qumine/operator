package objectstore

import (
	"testing"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

// The deletion guard only lets a backup delete the archive under its own
// namespace, server UID and UID.
func TestKeyBelongsTo(t *testing.T) {
	b := &v1alpha1.MinecraftBackup{Namespace: "games", UID: "b1", Spec: v1alpha1.MinecraftBackupSpec{ServerUID: "s1"}}
	tests := []struct {
		key    string
		prefix string
		want   bool
	}{
		{"backups/games/s1/b1", "backups", true},
		{"a/b/games/s1/b1", "a/b", true},
		{"games/s1/b1", "", true},
		{"backups/games/s1/b2", "", false},
		{"backups/games/xs1/b1", "", false},
		{"backups/xgames/s1/b1", "", false},
		{"games/s1/b1/more", "", false},
	}
	for _, tt := range tests {
		b.Status.ObjectStore = &v1alpha1.BackupObjectStatus{Key: tt.key}
		if prefix, ok := KeyPrefix(b); ok != tt.want || prefix != tt.prefix {
			t.Errorf("KeyPrefix(%q) = %q, %t, want %q, %t", tt.key, prefix, ok, tt.prefix, tt.want)
		}
		if got := KeyBelongsTo(tt.key, b); got != tt.want {
			t.Errorf("KeyBelongsTo(%q) = %v, want %v", tt.key, got, tt.want)
		}
	}
}
