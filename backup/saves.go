package backup

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/workload"
)

// readPause reads b's pause and the server's operation Lease (nil when
// there is none, or b pauses no saves), uncached: the cache holds no Leases.
func (r *Reconciler) readPause(ctx context.Context, b *v1alpha1.MinecraftBackup) (*coordinationv1.Lease, queue.SavePause, error) {
	if !queue.PausesSaves(b) {
		return nil, queue.SavePause{}, nil
	}
	lease := &coordinationv1.Lease{}
	srv := &v1alpha1.MinecraftServer{Name: string(b.Spec.ServerName)}
	found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: b.Namespace, Name: queue.LeaseName(srv)}, lease)
	if err != nil || !found {
		return nil, queue.SavePause{}, err
	}
	return lease, queue.PauseOf(lease, b), nil
}

var errReservationLost = errors.New("another operation holds the server")

// recordPause records p on lease, the server's operation Lease, while b
// holds it, and creates the Lease for b when lease is nil.
func (r *Reconciler) recordPause(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer,
	lease *coordinationv1.Lease, p queue.SavePause) (*coordinationv1.Lease, error) {
	if lease == nil {
		lease = queue.Lease(srv, string(b.UID))
	} else if ptr.Deref(lease.Spec.HolderIdentity, "") != string(b.UID) {
		return lease, errReservationLost
	}
	if lease.Annotations == nil {
		lease.Annotations = map[string]string{}
	}
	lease.Annotations[queue.AnnotationSavesPaused] = p.Session
	delete(lease.Annotations, queue.AnnotationSavesExpired)
	delete(lease.Annotations, queue.AnnotationSavesGone)
	if p.Expired {
		lease.Annotations[queue.AnnotationSavesExpired] = "true"
	}
	if p.Gone {
		lease.Annotations[queue.AnnotationSavesGone] = "true"
	}
	for k, t := range map[string]time.Time{queue.AnnotationSavesPauseDeadline: p.Deadline, queue.AnnotationSavesFlushConfirmed: p.Flushed, queue.AnnotationSavesResumed: p.Resumed} {
		if t.IsZero() {
			delete(lease.Annotations, k)
		} else {
			lease.Annotations[k] = t.UTC().Format(time.RFC3339)
		}
	}
	if lease.ResourceVersion != "" {
		return lease, r.Update(ctx, lease)
	}
	err := r.Create(ctx, lease)
	if apierrors.IsAlreadyExists(err) {
		return lease, apierrors.NewConflict(coordinationv1.Resource("leases"), lease.Name, err)
	}
	return lease, err
}

// pauseSaves asks the agent of pod, the server's current Pod, to pause its
// saves, and returns once it answered them paused and flushed, or
// errSaveUnanswered. A flush counts only for the process it was sent to: a
// replacement Pod or a restarted container saves until it is paused itself.
func (r *Reconciler) pauseSaves(ctx context.Context, b *v1alpha1.MinecraftBackup, srv *v1alpha1.MinecraftServer,
	lease *coordinationv1.Lease, pod *corev1.Pod, ep agent.Endpoint) (queue.SavePause, error) {
	session, p := workload.Session(pod), queue.PauseOf(lease, b)
	var err error
	if p.Session != session || p.Deadline.IsZero() {
		if p.Session != session {
			p = queue.SavePause{Deadline: p.Deadline}
		}
		p.Session = session
		if p.Deadline.IsZero() {
			p.Deadline = time.Now().Add(maxSavePause)
		}
		if lease, err = r.recordPause(ctx, b, srv, lease, p); err != nil {
			return p, err
		}
	}
	if p.Flushed.IsZero() {
		// The agent's deadline ends after the operator's, which fails an
		// uncut snapshot first. A repeated pause keeps the first deadline.
		req := agentv1.PauseRequest{ID: string(b.UID), MaxSeconds: int((time.Until(p.Deadline) + pauseGrace) / time.Second)}
		if err := ask(ctx, p, func(ctx context.Context) error { _, err := r.AgentClient.PauseSaves(ctx, ep, req); return err }); err != nil {
			return p, err
		}
		p.Flushed = time.Now()
		_, err = r.recordPause(ctx, b, srv, lease, p)
	}
	return p, err
}

// ask waits for the answer to send at most saveStepWait of this pass, and
// never past p's deadline. Short of a refusal, a later pass asks again.
func ask(ctx context.Context, p queue.SavePause, send func(context.Context) error) error {
	wait, cancel := context.WithTimeout(ctx, min(saveStepWait, time.Until(p.Deadline)))
	defer cancel()
	err := send(wait)
	_, refused := errors.AsType[*agent.StatusError](err)
	switch {
	case err == nil:
		return nil
	case refused || errors.Is(err, agent.ErrNotFound) || ctx.Err() != nil:
		return fmt.Errorf("pausing saves: %w", err)
	case !timedOut(err):
		logf.FromContext(ctx).Error(err, "pausing saves")
	}
	return fmt.Errorf("%w: %w", errSaveUnanswered, err)
}

var errSaveUnanswered = errors.New("the server has not answered yet")

// timedOut reports a request whose answer did not come in time: within the
// pass's wait, or the agent client's header timeout.
func timedOut(err error) bool {
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}

func pauseExpired(p queue.SavePause) bool {
	return !p.Deadline.IsZero() && p.Resumed.IsZero() && !time.Now().Before(p.Deadline)
}

var errSavesPending = errors.New("the server's agent cannot be reached to resume saving")

// resumeSaves asks the agent of the process whose saves b paused to resume
// them, and returns the pause as it ended: expired as the agent answered, or
// gone when the process is gone (its Pod deleted or replaced, its container
// restarted; read uncached), which took its pause with it unanswered. One
// that cannot be reached, or does not answer in time, is errSavesPending.
// An agent without the endpoint (404) is resumed, as expired: it cannot
// have answered the pause.
func (r *Reconciler) resumeSaves(ctx context.Context, b *v1alpha1.MinecraftBackup) (queue.SavePause, error) {
	lease, p, err := r.readPause(ctx, b)
	if err != nil || !p.Owed() {
		return p, err
	}
	srv := &v1alpha1.MinecraftServer{}
	found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: b.Namespace, Name: string(b.Spec.ServerName)}, srv)
	if err != nil {
		return queue.SavePause{}, err
	}
	p.Gone = true
	if found && string(srv.UID) == string(b.Spec.ServerUID) {
		pod, err := workload.ServerPod(ctx, r.APIReader, srv)
		if err != nil {
			return queue.SavePause{}, err
		}
		if pod != nil && workload.Session(pod) == p.Session {
			ep, err := agent.EndpointFor(pod, r.Agents.Token(srv))
			if err != nil || !workload.Ready(pod) {
				return queue.SavePause{}, errSavesPending
			}
			res, err := r.AgentClient.ResumeSaves(ctx, ep, string(b.UID))
			if timedOut(err) {
				return queue.SavePause{}, fmt.Errorf("%w: %w", errSavesPending, err)
			}
			if err != nil && !errors.Is(err, agent.ErrNotFound) {
				return queue.SavePause{}, fmt.Errorf("resuming saves: %w", err)
			}
			p.Expired, p.Gone = res.Expired || errors.Is(err, agent.ErrNotFound), false
		}
	}
	p.Resumed = time.Now()
	_, err = r.recordPause(ctx, b, srv, lease, p)
	return p, err
}

// pauseRefusal is why err, from pauseSaves, ends the backup, "" when a later
// pass may ask again.
func pauseRefusal(err error) string {
	refused, ok := errors.AsType[*agent.StatusError](err)
	switch {
	case errors.Is(err, errReservationLost):
		return "another operation holds the server"
	case errors.Is(err, agent.ErrNotFound):
		return "the server's agent predates the save pause API (POST " + agentv1.PathPause + "), so a running server cannot be snapshotted; update its runtime image, or stop the server to back it up"
	case ok:
		return "the server's agent did not pause its saves: " + refused.Message
	}
	return ""
}
