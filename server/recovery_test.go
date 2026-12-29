package server

import (
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentv1 "github.com/qumine/operator/api/agent/v1"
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

// A version outside the catalog passes the first look, because only its check
// Job reports the data version BlueMap needs. A recovery must ask again before
// it replaces the world, or the server could never start afterwards.
func TestRecoveryChecksTheMapBeforeReplacingTheWorld(t *testing.T) {
	t.Parallel()
	for version, tt := range map[v1alpha1.GameVersion]struct {
		data  int32
		phase v1alpha1.OperationPhase
	}{"26.1.1": {4788, v1alpha1.OperationFailed}, "26.4.1": {5025, v1alpha1.OperationRunning}} {
		t.Run(string(version), func(t *testing.T) {
			t.Parallel()
			c := scenario(t)
			c.Fixtures("maps", true)
			optest.Edit(c, &v1alpha1.MinecraftRuntimeCatalog{Name: "maps"}, func(k *v1alpha1.MinecraftRuntimeCatalog) {
				k.Spec.Images = append(k.Spec.Images, v1alpha1.RuntimeImage{Type: v1alpha1.SoftwareVanilla, Version: "26.4", Image: optest.PaperImage, DataVersion: 5023})
				k.Spec.JavaRuntimes = []v1alpha1.JavaRuntime{{JavaMajor: 25, Image: optest.PaperImage}}
			})
			srv := c.RunningServer("mapped", "maps", func(s *v1alpha1.MinecraftServer) {
				s.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareVanilla, Version: "26.4"}
				s.Spec.BlueMap = &v1alpha1.BlueMap{AcceptDownload: true}
			})
			optest.Edit(c, srv, func(s *v1alpha1.MinecraftServer) {
				s.Spec.Software.Version = version
				s.Spec.Recovery = &v1alpha1.RecoveryRequest{Name: "recover", NewWorld: true}
			})
			c.Settle()
			var checks batchv1.JobList
			if err := c.List(t.Context(), &checks); err != nil {
				t.Fatal(err)
			}
			if len(checks.Items) != 1 {
				t.Fatalf("%d check Jobs, recovery %+v", len(checks.Items), c.Server(srv.Name).Status.Recovery)
			}
			c.RunJob(checks.Items[0].Namespace, checks.Items[0].Name, true, agentv1.JobResult{Phase: agentv1.PhaseSucceeded, Runtime: &agentv1.RuntimeSelection{
				Type: "Vanilla", Version: string(version), JavaMajor: 25, DataVersion: tt.data, InstallSHA256: strings.Repeat("e", 64),
			}})
			c.Settle()
			if st := c.Server(srv.Name).Status.Recovery; st == nil || st.Phase != tt.phase {
				t.Fatalf("recovery %+v, want %s", st, tt.phase)
			}
			var restores v1alpha1.MinecraftRestoreList
			if err := c.List(t.Context(), &restores); err != nil {
				t.Fatal(err)
			}
			if replaces := len(restores.Items) != 0; replaces != (tt.phase == v1alpha1.OperationRunning) {
				t.Fatalf("replaces the world: %v", replaces)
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

// A backup taken on an older runtime image must still restore with its saved
// versions after a release bumps the catalog's digest for the identical game,
// loader, build, data version and installation (an approved successor). A real
// difference stays refused.
func TestRecoveryAcceptsCompatibleSuccessorImage(t *testing.T) {
	t.Parallel()
	successor := "ghcr.io/qumine/server@sha256:" + strings.Repeat("b", 64)
	for name, mutate := range map[string]func(*v1alpha1.RuntimeStatus){
		"successor image only": func(r *v1alpha1.RuntimeStatus) { r.Image = successor },
		"different data version": func(r *v1alpha1.RuntimeStatus) {
			r.Image = successor
			r.DataVersion++
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, srv, b := recoverable(t)
			if srv.Status.Runtime == nil || srv.Status.Runtime.Image == successor {
				t.Fatalf("fixture runtime unexpected: %+v", srv.Status.Runtime)
			}
			saved := *srv.Status.Runtime
			mutate(&saved)
			b.Status.Runtime = &saved
			if err := c.Status().Update(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			requestRecovery(c, srv, b)
			c.Settle()
			st := c.Server(srv.Name).Status.Recovery
			refused := st == nil || st.Phase == v1alpha1.OperationFailed
			wantRefused := name != "successor image only"
			if refused != wantRefused {
				t.Fatalf("%s: refused=%t want %t (recovery %+v)", name, refused, wantRefused, st)
			}
		})
	}
}
