package queue

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

// A running operation stays at the head of its server's queue: an older
// backup pinned late must not hide a running restore from the server
// controller, and a restore's safety backup never waits for the restore.
func TestOperationOrder(t *testing.T) {
	t0 := metav1.NewTime(time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	t1 := metav1.NewTime(t0.Add(time.Minute))
	op := func(name, kind string, created metav1.Time, phase v1alpha1.OperationPhase) Operation {
		var obj client.Object = &v1alpha1.MinecraftBackup{Name: name, CreationTimestamp: created, Status: v1alpha1.MinecraftBackupStatus{Phase: phase}}
		if kind == restoreKind {
			obj = &v1alpha1.MinecraftRestore{Name: name, CreationTimestamp: created, Status: v1alpha1.MinecraftRestoreStatus{Phase: phase}}
		}
		return Operation{obj: obj, kind: kind}
	}
	tests := []struct {
		name string
		ops  []Operation
		head string
	}{
		{"a running restore before an older pending backup",
			[]Operation{op("late-pinned", backupKind, t0, v1alpha1.OperationPending), op("restore", restoreKind, t1, v1alpha1.OperationRunning)}, "restore"},
		{"a restore before its safety backup created in the same second",
			[]Operation{op("restore-safety", backupKind, t0, v1alpha1.OperationPending), op("restore", restoreKind, t0, v1alpha1.OperationPending)}, "restore"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sortOperations(tt.ops)
			if got := tt.ops[0].obj.GetName(); got != tt.head {
				t.Errorf("head = %s, want %s", got, tt.head)
			}
		})
	}
}
