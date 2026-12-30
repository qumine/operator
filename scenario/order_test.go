package scenario

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/restore"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/workload"
)

// holdBackups keeps the captures of srv's agent running until release.
func (a *scenarioAgents) holdBackups(srv *v1alpha1.MinecraftServer) (release func()) {
	token := optest.Keyring.Token(srv)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.capturing[token] = true
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.capturing, token)
	}
}

func (a *scenarioAgents) GetBackup(ctx context.Context, ep agent.Endpoint, id string) (agentv1.BackupOperation, error) {
	op, err := a.Agents.GetBackup(ctx, ep, id)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil && a.capturing[ep.Token] {
		op.Phase = agentv1.PhaseRunning
	}
	return op, err
}

// request changes srv's spec and waits until a pass that saw it ended.
func request(t *testing.T, name string, f func(*v1alpha1.MinecraftServer)) {
	t.Helper()
	srv := getServer(t, name)
	update(t, srv, f)
	eventually(t, "the operator saw the request", func() error {
		if s := getServer(t, name); s.Status.ObservedGeneration != s.Generation {
			return fmt.Errorf("observedGeneration %d of %d", s.Status.ObservedGeneration, s.Generation)
		}
		return nil
	})
}

func statefulSet(t *testing.T, name string) *appsv1.StatefulSet {
	t.Helper()
	var sts appsv1.StatefulSet
	if err := k8s.Get(ctx, optest.Key(name), &sts); err != nil {
		t.Fatal(err)
	}
	return &sts
}

func wantReplicas(t *testing.T, name string, want int32, why string) {
	t.Helper()
	if got := *statefulSet(t, name).Spec.Replicas; got != want {
		t.Fatalf("replicas = %d, want %d: %s", got, want, why)
	}
}

func phaseIs(b *v1alpha1.MinecraftBackup, want v1alpha1.OperationPhase) error {
	if b.Status.Phase != want {
		return fmt.Errorf("phase %q, want %q: %+v", b.Status.Phase, want, b.Status.Conditions)
	}
	return nil
}

// Several servers are reconciled at once and requests overtake other work,
// so a request can arrive in the middle of any operation. It must never
// overtake the operation of its own server.
func TestRequestsKeepTheOrderOfTheirServer(t *testing.T) {
	const each, others = 2, 8
	cls := unique("order")
	fixtures(t, cls, true)
	createJavaGateway(t)

	// The other servers change all the time, 4 times a second together. When
	// requests take all of the operator's time, ordinary work waits for them to
	// end, also the later passes of the servers looked at here.
	busy, idle := context.WithCancel(ctx)
	var churn sync.WaitGroup
	defer churn.Wait()
	defer idle()
	for range others {
		srv := optest.NewServer(unique("other"), cls)
		mustCreate(t, srv)
		churn.Go(func() {
			for i := 0; busy.Err() == nil; i++ {
				strategy := []v1alpha1.RunStrategy{v1alpha1.RunStopped, v1alpha1.RunAlways}[i%2]
				if err := k8s.Patch(busy, &v1alpha1.MinecraftServer{Name: srv.Name, Namespace: srv.Namespace},
					client.RawPatch(client.Merge.Type(), fmt.Appendf(nil, `{"spec":{"runStrategy":%q}}`, strategy))); err != nil && busy.Err() == nil {
					t.Errorf("changing another server: %v", err)
					return
				}
				select {
				case <-busy.Done():
				case <-time.After(2 * time.Second):
				}
			}
		})
	}

	t.Run("servers", func(t *testing.T) {
		for range each {
			t.Run("a sleep and a stop during a backup", func(t *testing.T) { t.Parallel(); stopDuringBackup(t, cls) })
			t.Run("a start during the backup before an update", func(t *testing.T) { t.Parallel(); startDuringUpdateBackup(t, cls) })
			t.Run("a wake during a restore", func(t *testing.T) { t.Parallel(); wakeDuringRestore(t, cls) })
			t.Run("a deletion during a start", func(t *testing.T) { t.Parallel(); deleteDuringStart(t, cls) })
		}
	})
}

func onDemand(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunOnDemand }

// A sleep waits for the backup. A stop does not, and the backup it cuts
// short fails instead of storing half a world.
func stopDuringBackup(t *testing.T, cls string) {
	name := unique("stopping")
	srv := runningServer(t, name, cls, onDemand)
	release := agents.holdBackups(srv)
	defer release()
	b := &v1alpha1.MinecraftBackup{Name: name + "-manual", Namespace: "games",
		Spec: v1alpha1.MinecraftBackupSpec{ServerName: v1alpha1.ServerName(name), ServerUID: v1alpha1.UID(srv.UID)}}
	mustCreate(t, b)
	eventually(t, "the agent captures", func() error {
		if s := optest.GetBackupFrom(t, k8s, optest.Key(b.Name)); s.Status.CapturedBy != v1alpha1.BackupCapturedByAgent {
			return phaseIs(s, v1alpha1.OperationRunning)
		}
		return nil
	})

	request(t, name, func(s *v1alpha1.MinecraftServer) { s.Spec.SleepRequest = "during-backup" })
	eventually(t, "the sleep waits for the backup", func() error {
		return optest.ExpectCondition(getServer(t, name), v1alpha1.ServerConditionProgressing, metav1.ConditionTrue, v1alpha1.ServerReasonGoingToSleep)
	})
	wantReplicas(t, name, 1, "the agent still captures")

	request(t, name, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
	wantReplicas(t, name, 0, "a stop does not wait")
	stopPodWhenScaledDown(t, name)
	eventually(t, "the backup of the stopped server fails", func() error {
		return phaseIs(optest.GetBackupFrom(t, k8s, optest.Key(b.Name)), v1alpha1.OperationFailed)
	})
	if !optest.VolumeExists(t, k8s, name+"-data") {
		t.Error("the volume is gone")
	}
}

// The new version starts only once the backup of the world it opens is done.
func startDuringUpdateBackup(t *testing.T, cls string) {
	name := unique("updating")
	runningServer(t, name, cls, func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Version = "1.21.1" })
	request(t, name, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
	stopPodWhenScaledDown(t, name)
	old := templateHash(t, name)
	request(t, name, func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Version = "1.21.4" })

	var before *v1alpha1.MinecraftBackup
	eventually(t, "the backup before the update runs", func() error {
		completeCheck(t, name)
		var list v1alpha1.MinecraftBackupList
		if err := k8s.List(ctx, &list, client.InNamespace("games")); err != nil {
			return err
		}
		for i := range list.Items {
			if b := &list.Items[i]; string(b.Spec.ServerName) == name && b.Spec.Trigger == v1alpha1.BackupBeforeUpdate {
				before = b
				return phaseIs(b, v1alpha1.OperationRunning)
			}
		}
		return errors.New("it does not exist")
	})

	request(t, name, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunAlways })
	wantReplicas(t, name, 0, "the backup reads the volume")
	if templateHash(t, name) != old {
		t.Fatal("the update was applied before its backup")
	}
	completeObjectStoreBackup(t, optest.Key(before.Name), []byte("world before the update"))
	eventually(t, "the updated server starts", func() error {
		// The changed spec has its content checked again.
		completeCheck(t, name)
		if sts := statefulSet(t, name); *sts.Spec.Replicas != 1 || sts.Spec.Template.Annotations[server.AnnotationConfigHash] == old {
			return fmt.Errorf("replicas %d, template %s", *sts.Spec.Replicas, sts.Spec.Template.Annotations[server.AnnotationConfigHash])
		}
		return nil
	})
}

// Neither a join nor a start request starts the server on the volume the
// restore replaces.
func wakeDuringRestore(t *testing.T, cls string) {
	name := unique("waking")
	srv := runningServer(t, name, cls, onDemand)
	request(t, name, func(s *v1alpha1.MinecraftServer) { s.Spec.SleepRequest = "before-restore" })
	eventually(t, "the server sleeps", func() error {
		if err := tryAcceptRoute(name); err != nil {
			return err
		}
		if s := getServer(t, name); *statefulSet(t, name).Spec.Replicas != 0 {
			return fmt.Errorf("phase %s", s.Status.Phase)
		}
		return nil
	})
	stopPodWhenScaledDown(t, name)
	eventually(t, "the server reports that it sleeps", func() error {
		if s := getServer(t, name); s.Status.Phase != v1alpha1.ServerSleeping {
			return fmt.Errorf("phase %s", s.Status.Phase)
		}
		return nil
	})

	rs := &v1alpha1.MinecraftRestore{Name: name + "-restore", Namespace: "games",
		Spec: v1alpha1.MinecraftRestoreSpec{ServerName: v1alpha1.ServerName(name), ServerUID: v1alpha1.UID(srv.UID), SafetyBackup: new(false),
			Source: v1alpha1.DataSource{Archive: &v1alpha1.ArchiveSource{URL: "https://example.com/world.tar.zst",
				Checksum: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}}}
	mustCreate(t, rs)
	eventually(t, "the restore holds the server", func() error {
		if s := getServer(t, name); s.Status.Phase != v1alpha1.ServerRestoring {
			return fmt.Errorf("phase %s", s.Status.Phase)
		}
		return nil
	})
	var route gatewayv1alpha1.MinecraftRoute
	if err := k8s.Get(ctx, optest.Key(name), &route); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Status().Patch(ctx, &route, client.RawPatch(client.Merge.Type(), []byte(`{"status":{"wakeRequests":7}}`))); err != nil {
		t.Fatal(err)
	}
	request(t, name, func(s *v1alpha1.MinecraftServer) { s.Spec.StartRequest = "during-restore" })
	wantReplicas(t, name, 0, "the restore holds the server")

	runJob(t, "games", restore.JobName(rs), agentv1.JobResult{Phase: agentv1.PhaseSucceeded,
		Restore: &agentv1.RestoreResult{World: agentv1.WorldInfo{DataVersion: 4189, SoftwareType: "Paper"}}})
	eventually(t, "the server wakes on the restored volume", func() error {
		sts := statefulSet(t, name)
		restored := name + "-data-" + string(rs.UID)[:8]
		if *sts.Spec.Replicas == 0 {
			return errors.New("it is still stopped")
		}
		if claim := workload.TemplateClaim(sts); claim != restored {
			t.Fatalf("the server starts on %s, want %s", claim, restored)
		}
		return nil
	})
}

// The deletion stops the start, and the volume stays until the final backup
// is stored.
func deleteDuringStart(t *testing.T, cls string) {
	name := unique("leaving")
	srv := runningServer(t, name, cls, nil)
	request(t, name, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
	stopPodWhenScaledDown(t, name)
	request(t, name, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunAlways })
	eventually(t, "the server starts", func() error {
		if *statefulSet(t, name).Spec.Replicas != 1 {
			return errors.New("replicas = 0")
		}
		return nil
	})
	podWithReadiness(t, name, false)

	if err := k8s.Delete(ctx, srv); err != nil {
		t.Fatal(err)
	}
	final := optest.Key(server.FinalBackupName(srv))
	eventually(t, "the final backup waits for the Pod", func() error {
		var b v1alpha1.MinecraftBackup
		if err := k8s.Get(ctx, final, &b); err != nil {
			return err
		}
		return phaseIs(&b, v1alpha1.OperationPending)
	})
	wantReplicas(t, name, 0, "the server is being deleted")
	stopPodWhenScaledDown(t, name)
	eventually(t, "the final backup runs", func() error {
		return phaseIs(optest.GetBackupFrom(t, k8s, final), v1alpha1.OperationRunning)
	})
	if !optest.VolumeExists(t, k8s, name+"-data") {
		t.Fatal("the volume is gone before the final backup is stored")
	}
	completeObjectStoreBackup(t, final, []byte("the last world"))
	eventually(t, "the server is gone", func() error {
		if err := k8s.Get(ctx, optest.Key(name), &v1alpha1.MinecraftServer{}); !apierrors.IsNotFound(err) {
			return fmt.Errorf("it still exists: %v", err)
		}
		return nil
	})
	if optest.VolumeExists(t, k8s, name+"-data") {
		t.Error("the volume of the deleted server stays")
	}
}

// completeCheck plays the content check Job of name's update once it exists.
func completeCheck(t *testing.T, name string) {
	t.Helper()
	srv := getServer(t, name)
	var jobs batchv1.JobList
	if err := k8s.List(ctx, &jobs, client.InNamespace("games")); err != nil {
		t.Fatal(err)
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		if metav1.IsControlledBy(j, srv) && len(j.Status.Conditions) == 0 && j.DeletionTimestamp == nil && j.Spec.Template.Spec.Containers[0].Args[0] == "check" {
			if err := optest.ReportJobResult(ctx, k8s, j, true, agentv1.JobResult{Phase: agentv1.PhaseSucceeded}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				t.Fatal(err)
			}
		}
	}
}
