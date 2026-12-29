package server

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
)

const (
	questionA = "0123456789abcdef0123456789abcdef"
	questionB = "fedcba9876543210fedcba9876543210"
)

type questionCase struct {
	*optest.Cluster
	t    *testing.T
	srv  *v1alpha1.MinecraftServer
	name string
}

func newQuestionCase(t *testing.T, backups bool) questionCase {
	c := scenario(t)
	c.Fixtures("asks", backups)
	srv := c.RunningServer("asks", "asks", func(s *v1alpha1.MinecraftServer) {
		s.Spec.RunStrategy = v1alpha1.RunOnDemand
	})
	return questionCase{Cluster: c, t: t, srv: srv, name: "asks"}
}

// ask ends the server's container with a question. Kubernetes starts it again
// right away, so its last state may already be past.
func (c questionCase) ask(id string) {
	c.t.Helper()
	pod := &corev1.Pod{Namespace: "games", Name: c.name + "-0"}
	if !c.Exists(client.ObjectKeyFromObject(pod), pod) {
		pod = c.StartPod(c.name)
	}
	cs := &pod.Status.ContainerStatuses[0]
	cs.Ready, cs.State = false, corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", FinishedAt: metav1.Now(),
		Message: "WorldQuestion: " + id + "\nForge Mod Loader detected missing blocks/items.\n\ntest:gone"}}
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type == corev1.PodReady {
			pod.Status.Conditions[i].Status = corev1.ConditionFalse
		}
	}
	if err := c.Status().Update(c.t.Context(), pod); err != nil {
		c.t.Fatal(err)
	}
	c.Settle()
}

func (c questionCase) edit(f func(*v1alpha1.MinecraftServer)) {
	c.t.Helper()
	optest.Edit(c.Cluster, c.srv, f)
	c.Settle()
}

// expect checks whether the server waits for a decision, for id, or runs.
func (c questionCase) expect(when, id string) {
	c.t.Helper()
	st, sts := c.Server(c.name).Status, c.StatefulSet(c.name)
	if id == "" {
		if *sts.Spec.Replicas != 1 || st.Question != nil || st.Phase == v1alpha1.ServerFailed {
			c.t.Fatalf("%s: the server doesn't start: %d replicas, %s, %+v", when, *sts.Spec.Replicas, st.Phase, st.Question)
		}
		return
	}
	if *sts.Spec.Replicas != 0 || st.Question == nil || st.Question.ID != id || !strings.HasPrefix(st.Question.Message, "Forge Mod Loader detected") || st.Phase != v1alpha1.ServerFailed {
		c.t.Fatalf("%s: the server doesn't wait for %s: %d replicas, %s, %+v", when, id, *sts.Spec.Replicas, st.Phase, st.Question)
	}
	if err := optest.ExpectCondition(c.Server(c.name), v1alpha1.ServerConditionReady, metav1.ConditionFalse, "WorldQuestion"); err != nil {
		c.t.Fatalf("%s: %v", when, err)
	}
	route := &gatewayv1alpha1.MinecraftRoute{Namespace: "games", Name: RouteName(c.srv)}
	c.Read(route)
	if u := route.Spec.Unavailable; !route.Spec.Drain || u.WakeOnJoin || u.HoldTimeout != nil {
		c.t.Fatalf("%s: joins are held or wake the server: %+v", when, route.Spec)
	}
}

func (c questionCase) podGone() {
	c.t.Helper()
	c.StopPodWhenScaledDown(c.name)
	c.Settle()
}

func TestQuestionWaitsForADecision(t *testing.T) {
	t.Parallel()
	c := newQuestionCase(t, false)
	c.ask(questionA)
	c.expect("asked", questionA)
	c.podGone()
	c.expect("without the Pod", questionA)
	if lt := c.Server(c.name).Status.LastTermination; lt == nil || !strings.HasPrefix(lt.Message, "WorldQuestion: "+questionA) {
		t.Errorf("last termination %+v", lt)
	}

	// Nothing of this is a decision.
	route := &gatewayv1alpha1.MinecraftRoute{Namespace: "games", Name: RouteName(c.srv)}
	c.Read(route)
	route.Status.WakeRequests += 3
	if err := c.Status().Update(t.Context(), route); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	c.expect("after joins", questionA)
	c.edit(func(s *v1alpha1.MinecraftServer) { s.Spec.SleepRequest = "sleep-1" })
	c.expect("after a sleep request", questionA)
	c.edit(func(s *v1alpha1.MinecraftServer) {
		s.Spec.Game = &v1alpha1.GameSettings{MOTD: new(v1alpha1.MOTD("Back soon"))}
	})
	c.expect("after another setting", questionA)
	srv := c.Server(c.name)
	srv.Status = v1alpha1.MinecraftServerStatus{}
	if err := c.Status().Update(t.Context(), srv); err != nil {
		t.Fatal(err)
	}
	c.Settle()
	c.expect("after the status was lost", questionA)

	c.edit(func(s *v1alpha1.MinecraftServer) { s.Spec.ConfirmQuestion = questionA })
	c.expect("confirmed", "")
	if got := c.appliedQuestion(); got != questionA {
		t.Errorf("the server starts with confirmQuestion %q", got)
	}
	// The game goes on asking.
	c.ask(questionB)
	c.expect("asked more", questionB)
	c.podGone()
	c.edit(func(s *v1alpha1.MinecraftServer) { s.Spec.ConfirmQuestion = questionB })
	c.expect("confirmed more", "")
}

func (c questionCase) appliedQuestion() string {
	c.t.Helper()
	applied, _, err := AppliedConfig(c.t.Context(), c.Cluster, c.srv, c.StatefulSet(c.name))
	if err != nil || applied == nil {
		c.t.Fatal(applied, err)
	}
	return applied.Server.ConfirmQuestion
}

func TestQuestionEndsWithAnyDecision(t *testing.T) {
	t.Parallel()
	for name, decide := range map[string]func(*v1alpha1.MinecraftServer){
		"a start request":   func(s *v1alpha1.MinecraftServer) { s.Spec.StartRequest = "again" },
		"a restart request": func(s *v1alpha1.MinecraftServer) { s.Spec.RestartRequest = "again" },
		"another addon": func(s *v1alpha1.MinecraftServer) {
			s.Spec.Addons = []v1alpha1.Addon{{Name: "fix.jar", URL: "https://example.com/fix.jar", Checksum: v1alpha1.Checksum("sha256:" + strings.Repeat("a", 64))}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newQuestionCase(t, false)
			c.ask(questionA)
			// Decided at once, the end of the Pod that asked still counts for
			// nothing.
			optest.Edit(c.Cluster, c.srv, decide)
			c.Settle()
			if *c.StatefulSet(c.name).Spec.Replicas == 0 {
				c.podGone()
			}
			if name == "another addon" {
				c.PassCheck(c.srv)
			}
			c.expect("decided", "")
			c.Settle()
			c.expect("later", "")
		})
	}
	t.Run("stopped and started", func(t *testing.T) {
		t.Parallel()
		c := newQuestionCase(t, false)
		c.ask(questionA)
		c.edit(func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
		c.podGone()
		if st := c.Server(c.name).Status; st.Phase != v1alpha1.ServerStopped || st.Question != nil {
			t.Fatalf("stopped: %s, %+v", st.Phase, st.Question)
		}
		c.edit(func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunOnDemand })
		c.expect("started", "")
	})
}

// The game removes something from the world once it is confirmed, so there is a
// backup first. Without one, nothing changes.
func TestConfirmedQuestionTakesABackup(t *testing.T) {
	t.Parallel()
	c := newQuestionCase(t, true)
	c.ask(questionA)
	c.podGone()
	// Whoever confirms also asks for the start. That alone must not start it.
	confirm := func(token string) func(*v1alpha1.MinecraftServer) {
		return func(s *v1alpha1.MinecraftServer) { s.Spec.ConfirmQuestion, s.Spec.RestartRequest = questionA, token }
	}
	c.edit(confirm("go-1"))
	st, sts := c.Server(c.name), c.StatefulSet(c.name)
	if st.Status.Question == nil {
		t.Error("the question is gone while its backup runs")
	}
	if err := optest.ExpectCondition(st, v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, v1alpha1.ServerReasonBackupBeforeUpdate); err != nil {
		t.Fatal(err)
	}
	if *sts.Spec.Replicas != 0 || c.appliedQuestion() != "" || st.Status.Phase == v1alpha1.ServerFailed {
		t.Fatalf("the server went on before the backup: %d replicas, %s", *sts.Spec.Replicas, st.Status.Phase)
	}
	finish := func(phase v1alpha1.OperationPhase) {
		t.Helper()
		var list v1alpha1.MinecraftBackupList
		if err := c.List(t.Context(), &list); err != nil {
			t.Fatal(err)
		}
		for i := range list.Items {
			if b := &list.Items[i]; b.Spec.Trigger == v1alpha1.BackupBeforeUpdate && b.Status.Phase == "" {
				b.Status.Phase = phase
				if err := c.Status().Update(t.Context(), b); err != nil {
					t.Fatal(err)
				}
				c.Settle()
				return
			}
		}
		t.Fatal("no backup before the update")
	}
	finish(v1alpha1.OperationFailed)
	c.expect("the backup failed", questionA)
	if got := c.appliedQuestion(); got != "" {
		t.Errorf("confirmed %q without a backup", got)
	}
	// Deleting the failed backup tries again.
	var failed v1alpha1.MinecraftBackupList
	if err := c.List(t.Context(), &failed); err != nil {
		t.Fatal(err)
	}
	for i := range failed.Items {
		c.MustDelete(&failed.Items[i])
	}
	c.edit(confirm("go-2"))
	finish(v1alpha1.OperationCompleted)
	c.expect("backed up", "")
	if st := c.Server(c.name).Status; st.Upgrade == nil || st.Upgrade.Backup.Name == "" {
		t.Errorf("no way back is recorded: %+v", st.Upgrade)
	}
}
