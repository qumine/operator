package server

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"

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

func newQuestionCase(t *testing.T) questionCase {
	c := scenario(t)
	c.Fixtures("asks", false)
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

// confirm accepts the question with the ID for the world the server has.
func (c questionCase) confirm(id string, until *metav1.Time) func(*v1alpha1.MinecraftServer) {
	claim := c.Server(c.name).Status.Question.ClaimName
	return func(s *v1alpha1.MinecraftServer) {
		s.Spec.ConfirmQuestion = &v1alpha1.QuestionConfirmation{ID: id, ClaimName: claim, Until: until}
	}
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
	if *sts.Spec.Replicas != 0 || st.Question == nil || st.Question.ID != strings.TrimPrefix(id, "-") || st.Question.ClaimName != st.Storage.ClaimName || !strings.HasPrefix(st.Question.Message, "Forge Mod Loader detected") || st.Phase != v1alpha1.ServerFailed {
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
	c := newQuestionCase(t)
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

	c.edit(c.confirm(questionA, nil))
	c.expect("confirmed", "")
	if got := c.appliedQuestion(); got == nil || got.ID != questionA || got.Until != nil {
		t.Errorf("the server starts with confirmQuestion %+v", got)
	}
	// The game goes on asking.
	c.ask(questionB)
	c.expect("asked more", questionB)
	c.podGone()
	c.edit(c.confirm(questionB, nil))
	c.expect("confirmed more", "")
}

func (c questionCase) appliedQuestion() *runtimev1.QuestionConfirmation {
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
			c := newQuestionCase(t)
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
		c := newQuestionCase(t)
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

// An answer is for one volume, and lapses. The runtime uses it up; the operator
// passes on none for another world.
func TestConfirmationIsForOneVolume(t *testing.T) {
	t.Parallel()
	c := newQuestionCase(t)
	c.ask(questionA)
	c.podGone()
	c.edit(func(s *v1alpha1.MinecraftServer) {
		s.Spec.ConfirmQuestion = &v1alpha1.QuestionConfirmation{ID: questionA, ClaimName: "another-world"}
	})
	c.expect("for another volume", questionA)
	if got := c.appliedQuestion(); got != nil {
		t.Errorf("passed on %+v", got)
	}

	// One that lapsed on its way leaves the same question. A new one counts.
	soon, later := metav1.Now().Rfc3339Copy(), metav1.NewTime(metav1.Now().Add(time.Hour)).Rfc3339Copy()
	for _, until := range []metav1.Time{soon, later} {
		c.edit(c.confirm(questionA, &until))
		c.expect("confirmed", "")
		if got := c.appliedQuestion(); got == nil || got.ID != questionA || !got.Until.Equal(until.Time) {
			t.Fatalf("passed on %+v, want until %s", got, until)
		}
		if until == soon {
			c.ask(questionA)
			c.expect("it lapsed", questionA)
			c.podGone()
		}
	}
	// Spent by a start that failed, it answers nothing any more.
	c.ask(questionB)
	c.podGone()
	c.expect("asked anew", questionB)
}

// A question without an ID holds the server too, and nobody can accept it.
func TestQuestionThatNobodyCanConfirm(t *testing.T) {
	t.Parallel()
	c := newQuestionCase(t)
	c.ask("-")
	c.expect("incomplete", "-")
	c.podGone()
	c.expect("without the Pod", "-")
	c.edit(func(s *v1alpha1.MinecraftServer) { s.Spec.StartRequest = "again" })
	c.expect("tried again", "")
}
