package server

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/resolve"
)

// recoverable is a running server with a completed backup of its selection.
func recoverable(t *testing.T) (*optest.Cluster, *v1alpha1.MinecraftServer, *v1alpha1.MinecraftBackup) {
	t.Helper()
	c := scenario(t)
	c.Fixtures("recovery", true)
	srv := c.RunningServer("world", "recovery", nil)
	b := &v1alpha1.MinecraftBackup{Namespace: srv.Namespace, Name: "known-good",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: v1alpha1.ServerName(srv.Name), ServerUID: v1alpha1.UID(srv.UID), Trigger: v1alpha1.BackupManual}}
	c.MustCreate(b)
	b.Status = v1alpha1.MinecraftBackupStatus{Phase: v1alpha1.OperationCompleted, LocationName: "default",
		Runtime: srv.Status.Runtime, ContentSHA256: resolve.RequestedContentSHA256(&srv.Spec)}
	if err := c.Status().Update(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	return c, srv, b
}

func requestRecovery(c *optest.Cluster, srv *v1alpha1.MinecraftServer, b *v1alpha1.MinecraftBackup) {
	optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
		s.Spec.Recovery = &v1alpha1.RecoveryRequest{Name: "recover",
			Backup: &v1alpha1.LocalBackupReference{Name: v1alpha1.ObjectName(b.Name), UID: v1alpha1.UID(b.UID)}}
	})
}

func setRestorePhase(t *testing.T, c *optest.Cluster, rs *v1alpha1.MinecraftRestore, phase v1alpha1.OperationPhase) {
	t.Helper()
	c.Read(rs)
	rs.Status.Phase = phase
	if err := c.Status().Update(t.Context(), rs); err != nil {
		t.Fatal(err)
	}
	c.Settle()
}

// A recovery replaces the world, so it accepts only a finished backup of this
// very server, and never takes another restore's result for its own. Refusing
// one leaves the game running, and the user can still stop it.
func TestRecoveryRefusesAnotherWorld(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		prep func(*testing.T, *optest.Cluster, *v1alpha1.MinecraftBackup)
	}{
		{"backup of a deleted server with the same name", func(_ *testing.T, c *optest.Cluster, b *v1alpha1.MinecraftBackup) {
			optest.Edit(c, b, func(b *v1alpha1.MinecraftBackup) { b.Spec.ServerUID = "00000000-0000-4000-8000-000000000000" })
		}},
		{"backup recreated under the same name", func(_ *testing.T, _ *optest.Cluster, b *v1alpha1.MinecraftBackup) {
			b.UID = "00000000-0000-4000-8000-000000000000"
		}},
		{"backup being deleted", func(_ *testing.T, c *optest.Cluster, b *v1alpha1.MinecraftBackup) {
			optest.Edit(c, b, func(b *v1alpha1.MinecraftBackup) { b.Finalizers = []string{"example.com/archive"} })
			c.MustDelete(b)
		}},
		{"unfinished backup", func(t *testing.T, c *optest.Cluster, b *v1alpha1.MinecraftBackup) {
			b.Status.Phase = v1alpha1.OperationFailed
			if err := c.Status().Update(t.Context(), b); err != nil {
				t.Fatal(err)
			}
		}},
		{"name of a restore someone else completed", func(t *testing.T, c *optest.Cluster, b *v1alpha1.MinecraftBackup) {
			rs := &v1alpha1.MinecraftRestore{Namespace: b.Namespace, Name: "recover",
				Spec: v1alpha1.MinecraftRestoreSpec{ServerName: b.Spec.ServerName, ServerUID: b.Spec.ServerUID, ExpectedSelection: "forged",
					Source: v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: v1alpha1.ObjectName(b.Name), UID: v1alpha1.UID(b.UID)}}}}
			c.MustCreate(rs)
			setRestorePhase(t, c, rs, v1alpha1.OperationCompleted)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, srv, b := recoverable(t)
			tt.prep(t, c, b)
			requestRecovery(c, srv, b)
			c.Settle()
			if st := c.Server(srv.Name).Status.Recovery; st == nil || st.Phase != v1alpha1.OperationFailed {
				t.Fatalf("the recovery was not refused: %+v", st)
			}
			var restores v1alpha1.MinecraftRestoreList
			if err := c.List(t.Context(), &restores); err != nil {
				t.Fatal(err)
			}
			for _, rs := range restores.Items {
				if metav1.IsControlledBy(&rs, srv) {
					t.Fatalf("a refused recovery created restore %s", rs.Name)
				}
			}
			if *c.StatefulSet(srv.Name).Spec.Replicas != 1 {
				t.Fatal("a refused recovery stopped the game")
			}
			optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
			c.Settle()
			if *c.StatefulSet(srv.Name).Spec.Replicas != 0 {
				t.Fatal("a refused recovery keeps the server from stopping")
			}
		})
	}
}

// Replaying a restore would discard everything played since. A recovery whose
// restore object is gone keeps its result, whatever that was, and its name
// never serves another backup.
func TestRecoveryIsNeverReplayed(t *testing.T) {
	t.Parallel()
	for _, phase := range []v1alpha1.OperationPhase{v1alpha1.OperationRunning, v1alpha1.OperationCompleted, v1alpha1.OperationFailed} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			c, srv, b := recoverable(t)
			requestRecovery(c, srv, b)
			c.PassCheck(srv)
			rs := &v1alpha1.MinecraftRestore{}
			if !c.Exists(optest.Key("recover"), rs) {
				t.Fatalf("no restore: %+v", c.Server(srv.Name).Status.Recovery)
			}
			setRestorePhase(t, c, rs, phase)
			if st := c.Server(srv.Name).Status.Recovery; st.Phase != phase {
				t.Fatalf("recovery = %s, want its restore's phase %s", st.Phase, phase)
			}
			c.MustDelete(rs)
			c.Settle()
			want := phase
			if phase == v1alpha1.OperationRunning {
				want = v1alpha1.OperationFailed // nobody knows whether it replaced the world
			}
			expect := func(want v1alpha1.OperationPhase) {
				t.Helper()
				if c.Exists(optest.Key("recover"), &v1alpha1.MinecraftRestore{}) {
					t.Fatal("the restore was replayed")
				}
				if st := c.Server(srv.Name).Status.Recovery; st.Phase != want {
					t.Fatalf("recovery = %s (%s), want %s", st.Phase, st.Message, want)
				}
			}
			expect(want)

			other := b.DeepCopy()
			other.Name, other.UID, other.ResourceVersion = "other", "", ""
			status := other.Status
			c.MustCreate(other)
			other.Status = status
			if err := c.Status().Update(t.Context(), other); err != nil {
				t.Fatal(err)
			}
			requestRecovery(c, srv, other)
			c.Settle()
			expect(v1alpha1.OperationFailed)
		})
	}
}
