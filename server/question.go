package server

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

// annQuestion keeps what the server waits for on the StatefulSet, so that
// neither a lost status nor the end of the Pod starts the server again.
const annQuestion = "qumine.io/world-question"

const maxQuestionMsg = 3072

// questionNobodyConfirms stands for the ID in the runtime's message.
const questionNobodyConfirms = "-"

var questionID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// A worldQuestion is what the runtime was asked before it opened the world
// (agentv1.ReasonWorldQuestion). It left the world as it was, and would ask the
// same at every further start.
type worldQuestion struct {
	v1alpha1.QuestionStatus
	// Content is what asked, and Requests the start and restart requests by
	// then. The server starts again once either differs.
	Content  string `json:"content"`
	Requests string `json:"requests"`
}

// questionContent identifies what decides on the question: the software, the
// mods, the volume with the world, and what was confirmed. The image and other
// settings, whose change is nobody's answer, are left out.
func questionContent(applied *resolve.Applied, claim string) string {
	out := resolve.ContentSHA256(applied.Server) + "/" + claim
	if q := applied.Server.ConfirmQuestion; q != nil {
		out += "/" + q.ID
		if q.Until != nil {
			out += "/" + q.Until.UTC().Format(time.RFC3339)
		}
	}
	return out
}

func questionRequests(srv *v1alpha1.MinecraftServer) string {
	return srv.Spec.StartRequest + "/" + srv.Spec.RestartRequest
}

// asked returns the question the server container of a Pod from tmpl ended
// with, and how it ended.
func asked(pod *corev1.Pod, tmpl appliedTemplate) (*v1alpha1.QuestionStatus, *corev1.ContainerStateTerminated) {
	cs := workload.ServerContainer(pod)
	if cs == nil || pod.DeletionTimestamp != nil || cs.State.Running != nil || pod.Annotations[AnnotationConfigHash] != tmpl.hash {
		return nil, nil
	}
	t := cs.State.Terminated
	if t == nil {
		t = cs.LastTerminationState.Terminated
	}
	if t == nil {
		return nil, nil
	}
	rest, ok := strings.CutPrefix(t.Message, agentv1.ReasonWorldQuestion+": ")
	id, text, _ := strings.Cut(rest, "\n")
	if !ok || id != questionNobodyConfirms && !questionID.MatchString(id) {
		return nil, nil
	}
	q := &v1alpha1.QuestionStatus{ID: strings.TrimPrefix(id, questionNobodyConfirms), Message: kube.Truncate(strings.TrimSpace(text), maxQuestionMsg)}
	if !t.FinishedAt.IsZero() {
		q.AskedTime = &metav1.Time{Time: t.FinishedAt.UTC()}
	}
	return q, t
}

// holdQuestion keeps a server that asked a question stopped until someone
// decides: they confirm it, change the software or the mods, restore a backup,
// start a new world, or ask for a start. Joins don't wake it meanwhile.
func (p *pass) holdQuestion(tmpl appliedTemplate) error {
	if p.spec.Accepted.RunStrategy == v1alpha1.RunStopped || tmpl.applied == nil {
		return nil // The next start asks again.
	}
	content, requests := questionContent(tmpl.applied, p.obs.claimName), questionRequests(p.srv)
	q := decodeAnnotation[worldQuestion](annotation(p.obs.sts, annQuestion))
	switch {
	case q == nil:
		now, end := asked(p.obs.pod, tmpl)
		if now == nil {
			return nil
		}
		now.ClaimName = v1alpha1.ObjectName(p.obs.claimName)
		q = &worldQuestion{QuestionStatus: *now, Content: content, Requests: requests}
		p.st.next.LastTermination = terminationStatus(end)
	case p.obs.pod == nil && (q.Content != content || q.Requests != requests && p.plan.backupGate == ""):
		// The Pod that asked is gone, so its end can't be taken for an answer
		// to the decision. While a backup holds a change back, or failed, a
		// start would only run the content that asked.
		return nil
	}
	raw, err := json.Marshal(q)
	if err != nil {
		return err
	}
	run := &p.run
	run.replicas, run.sleeping, run.goingToSleep, run.startWaits = 0, false, "", false
	run.annotations = map[string]string{
		annStartRequest: p.srv.Spec.StartRequest, annSleepRequest: p.srv.Spec.SleepRequest, annQuestion: string(raw),
	}
	if run.sleepRequested {
		run.sleepRequested, run.sleepIgnored = false, "the server waits for a decision about its world"
	}
	run.route = RouteOptions{State: RouteFailed, Drain: true}
	p.st.question = &q.QuestionStatus
	if p.plan.backupGate == gateRunning || p.plan.checkReason == v1alpha1.ServerReasonCheckingContent {
		return nil // A change is on its way, and says itself what it waits for.
	}
	p.st.startWait = ""
	return nil
}
