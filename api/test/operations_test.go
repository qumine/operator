package test

import (
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	quminev1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

const (
	serverUID = "8f2b9a1e-4c3d-4e5f-9a6b-7c8d9e0f1a2b"
	backupUID = "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
)

// TestMinecraftBackupTriggerPolicy checks the shipped admission policy: only
// the operator's service account may create backups with a trigger other
// than Manual. TestMain waits until the policy is active.
func TestMinecraftBackupTriggerPolicy(t *testing.T) {
	scheduled := func(name string) string {
		return `
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackup
metadata:
  name: ` + name + `
  namespace: qumine-test
spec:
  serverName: srv-valid
  serverUID: ` + serverUID + `
  trigger: Scheduled
`
	}

	forged := object(t, scheduled("forged-scheduled"))
	err := k8s.Create(t.Context(), forged)
	if err == nil {
		_ = k8s.Delete(t.Context(), forged)
	}
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "only the QuMine operator may create backups") {
		t.Fatalf("expected the policy to forbid a Scheduled backup from a regular user, got: %v", err)
	}

	u := object(t, scheduled("operator-scheduled"))
	if err := operatorClient.Create(t.Context(), u); err != nil {
		t.Fatalf("the operator should be allowed to create a Scheduled backup: %v", err)
	}
	deleteWhenDone(t, u)

	mustCreate(t, object(t, `
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackup
metadata:
  name: user-manual
  namespace: qumine-test
spec:
  serverName: srv-valid
  serverUID: `+serverUID+`
`))
}

func TestMinecraftBackup(t *testing.T) {
	u := mustCreate(t, object(t, `
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackup
metadata:
  name: srv-valid-manual-1
  namespace: qumine-test
spec:
  serverName: srv-valid
  serverUID: `+serverUID+`
`))
	var b quminev1alpha1.MinecraftBackup
	get(t, u, &b)
	if b.Spec.Trigger != quminev1alpha1.BackupManual {
		t.Errorf("trigger default = %q, want Manual", b.Spec.Trigger)
	}

	expectInvalid(t, mutate(t, u, func(o map[string]any) {
		set(o, "other", "spec", "serverName")
	}), "serverName is immutable")
	expectInvalid(t, mutate(t, u, func(o map[string]any) {
		set(o, "00000000-0000-4000-8000-000000000000", "spec", "serverUID")
	}), "serverUID is immutable")
	expectInvalid(t, mutate(t, u, func(o map[string]any) {
		remove(o, "spec", "serverUID")
	}), "spec.serverUID cannot be removed")

	// Without a UID the operator pins the server when it first sees the
	// backup; the UID can then be set once and never changed.
	unpinned := mustCreate(t, object(t, `
apiVersion: qumine.io/v1alpha1
kind: MinecraftBackup
metadata:
  name: srv-valid-manual-unpinned
  namespace: qumine-test
spec:
  serverName: srv-valid
`))
	if err := mutate(t, unpinned, func(o map[string]any) { set(o, serverUID, "spec", "serverUID") }); err != nil {
		t.Fatalf("pinning the server later: %v", err)
	}
	expectInvalid(t, mutate(t, unpinned, func(o map[string]any) {
		set(o, "00000000-0000-4000-8000-000000000000", "spec", "serverUID")
	}), "serverUID is immutable")
	// The trigger policy only checks creates, so this rule is its update half.
	expectInvalid(t, mutate(t, u, func(o map[string]any) {
		set(o, "Scheduled", "spec", "trigger")
	}), "trigger is immutable")
	for _, ts := range []string{"2027-01-01T00:00:00Z", "2027-01-01T10:00:00.5+02:00"} {
		if err := mutate(t, u, func(o map[string]any) { set(o, ts, "spec", "retainUntil") }); err != nil {
			t.Fatalf("retainUntil %q should be accepted: %v", ts, err)
		}
		// Every accepted value must decode in typed clients (metav1.Time).
		get(t, u, &b)
		var list quminev1alpha1.MinecraftBackupList
		if err := k8s.List(t.Context(), &list, client.InNamespace(namespace)); err != nil {
			t.Fatalf("typed list after retainUntil %q: %v", ts, err)
		}
	}
	// The API server's date-time format accepts these, but metav1.Time
	// cannot decode them, which would break every typed list of backups.
	for _, ts := range []string{"2027-01-01t10:00:00z", "2027-01-01 10:00:00Z", "2027-01-01T10:00:00"} {
		expectInvalid(t, mutate(t, u, func(o map[string]any) { set(o, ts, "spec", "retainUntil") }), "spec.retainUntil")
	}

	// The operator records the location by name and the key of the archive,
	// whose server segment must be spec.serverUID.
	key := "eu-1/standard/qumine-test/" + serverUID + "/" + backupUID
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, map[string]any{
			"phase":       "Running",
			"objectStore": map[string]any{"key": "eu-1/standard/qumine-test/00000000-0000-4000-8000-000000000000/" + backupUID},
		}, "status")
	}), "status.objectStore.key must end in <server UID>/<backup UID> of spec.serverUID")
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, map[string]any{
			"phase":       "Running",
			"objectStore": map[string]any{"key": "eu-1/../tenant-other/" + serverUID + "/" + backupUID},
		}, "status")
	}), "key must not contain . or .. segments")
	if err := mutateStatus(t, u, func(o map[string]any) {
		set(o, map[string]any{
			"phase":          "Completed",
			"locationName":   "eu-s3",
			"method":         "ObjectStore",
			"capturedBy":     "Agent",
			"sizeBytes":      int64(123456789),
			"expirationTime": "2027-01-01T00:00:00Z",
			"objectStore":    map[string]any{"key": key, "checksum": sha256sum},
			"runtime":        map[string]any{"type": "Paper", "version": "1.21.4", "dataVersion": int64(4189)},
		}, "status")
	}); err != nil {
		t.Fatalf("writing backup status: %v", err)
	}
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		remove(o, "status", "objectStore", "checksum")
	}), "a completed object-store backup must record its location and verified checksum")
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, map[string]any{"phase": "Completed"}, "status")
	}), "a completed backup must record locationName, capturedBy and method")
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, "other-location", "status", "locationName")
	}), "the artifact of a completed backup cannot change")
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, "VolumeSnapshot", "status", "method")
	}), "a completed snapshot backup must record its VolumeSnapshot")
	// A completed backup is final: its phase and artifact cannot change.
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, "Running", "status", "phase")
	}), "the phase of a completed or failed backup is final")
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, "sha256:"+strings.Repeat("f", 64), "status", "objectStore", "checksum")
	}), "the artifact of a completed backup cannot change")
	// Restores check the world's format and size against these.
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, int64(3955), "status", "runtime", "dataVersion")
	}), "the artifact of a completed backup cannot change")
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, int64(1), "status", "sizeBytes")
	}), "the artifact of a completed backup cannot change")
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, map[string]any{}, "status")
	}), "the phase of a completed or failed backup is final")
	// Bookkeeping, including the expiration the operator derives from the
	// class, still works on a completed backup.
	if err := mutateStatus(t, u, func(o map[string]any) {
		set(o, int64(2), "status", "observedGeneration")
		set(o, "2026-12-31T00:00:00Z", "status", "expirationTime")
	}); err != nil {
		t.Fatalf("bookkeeping on a completed backup must still work: %v", err)
	}
}

func TestMinecraftRestore(t *testing.T) {
	pinned := mustCreate(t, object(t, `
apiVersion: qumine.io/v1alpha1
kind: MinecraftRestore
metadata:
  name: restore-pack
  namespace: qumine-test
spec:
  serverName: srv-valid
  serverUID: `+serverUID+`
  expectedPackImportClaim: imports-a
  expectedSelection: "`+strings.Repeat("a", 64)+`"
  source:
    newWorld: {}
`))
	expectInvalid(t, mutate(t, pinned, func(o map[string]any) { set(o, "imports-b", "spec", "expectedPackImportClaim") }), "expectedPackImportClaim is immutable")

	u := mustCreate(t, object(t, `
apiVersion: qumine.io/v1alpha1
kind: MinecraftRestore
metadata:
  name: restore-1
  namespace: qumine-test
spec:
  resetDimension: nether
  serverName: srv-valid
  serverUID: `+serverUID+`
  source:
    backup:
      name: srv-valid-manual-1
      uid: `+backupUID+`
`))
	var r quminev1alpha1.MinecraftRestore
	get(t, u, &r)
	if r.Spec.ResetDimension != "nether" {
		t.Fatal("terrain reset request was pruned")
	}
	expectInvalid(t, mutate(t, u, func(o map[string]any) { set(o, "end", "spec", "resetDimension") }), "resetDimension is immutable")
	if r.Spec.SafetyBackup == nil || !*r.Spec.SafetyBackup {
		t.Errorf("safetyBackup should default to true")
	}

	expectInvalid(t, mutate(t, u, func(o map[string]any) {
		set(o, "other-backup", "spec", "source", "backup", "name")
	}), "spec is immutable")

	if err := mutateStatus(t, u, func(o map[string]any) {
		set(o, map[string]any{"phase": "Failed"}, "status")
	}); err != nil {
		t.Fatalf("failing a restore: %v", err)
	}
	expectInvalid(t, mutateStatus(t, u, func(o map[string]any) {
		set(o, "Running", "status", "phase")
	}), "the phase of a completed or failed restore is final")

	unpinned := mustCreate(t, object(t, `
apiVersion: qumine.io/v1alpha1
kind: MinecraftRestore
metadata:
  name: restore-unpinned-server
  namespace: qumine-test
spec:
  serverName: srv-valid
  source:
    newWorld: {}
`))
	if err := mutate(t, unpinned, func(o map[string]any) { set(o, serverUID, "spec", "serverUID") }); err != nil {
		t.Fatalf("pinning the server later: %v", err)
	}
	expectInvalid(t, mutate(t, unpinned, func(o map[string]any) {
		set(o, "00000000-0000-4000-8000-000000000000", "spec", "serverUID")
	}), "spec is immutable")
	expectInvalid(t, mutate(t, unpinned, func(o map[string]any) { remove(o, "spec", "serverUID") }), "spec is immutable")

	// Pre-signed URLs with session tokens can be long.
	presigned := "https://bucket.s3.amazonaws.com/world.zip?X-Amz-Security-Token="
	mustCreate(t, object(t, `
apiVersion: qumine.io/v1alpha1
kind: MinecraftRestore
metadata:
  name: restore-presigned
  namespace: qumine-test
spec:
  serverName: srv-valid
  serverUID: `+serverUID+`
  source:
    archive:
      url: `+presigned+strings.Repeat("A", 4096-len(presigned))+`
      checksum: `+sha256sum+`
`))
}
