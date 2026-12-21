package server

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

const defaultKeep = 7

type scheduleResult struct {
	next          *metav1.Time
	lastScheduled string
	violation     *resolve.Violation
	degraded      bool
	// refused is why the API server refused the due backup, which stays due.
	refused string
	requeue time.Duration
}

func (r *Reconciler) scheduleBackups(ctx context.Context, srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, backups []v1alpha1.MinecraftBackup,
	lastScheduled string, initialized bool) (scheduleResult, error) {
	res := scheduleResult{lastScheduled: lastScheduled}
	policy := srv.Spec.Backups
	if policy == nil || policy.Schedule == "" || class.Spec.Backups == nil {
		return res, nil
	}
	sched, err := cron.ParseStandard(policy.Schedule)
	if err != nil {
		res.violation = &resolve.Violation{Path: "spec.backups.schedule", Reason: v1alpha1.ServerReasonInvalidSchedule,
			Message: fmt.Sprintf("cannot parse the schedule: %v", err)}
		return res, nil
	}
	now := time.Now().UTC()
	next := sched.Next(now)
	if next.IsZero() {
		res.violation = &resolve.Violation{Path: "spec.backups.schedule", Reason: v1alpha1.ServerReasonInvalidSchedule,
			Message: "the schedule has no future occurrence"}
		return res, nil
	}
	last, err := time.Parse(time.RFC3339, lastScheduled)
	if err != nil {
		// A new schedule starts with its next slot, not immediately.
		last = now
		res.lastScheduled = now.Format(time.RFC3339)
	}
	if due, ok := dueSlot(sched, last, now); ok {
		if initialized && !scheduledBackupWaiting(backups) {
			b := &v1alpha1.MinecraftBackup{
				Name: fmt.Sprintf("%s-scheduled-%d", srv.Name, due.Unix()), Namespace: srv.Namespace,
				Labels: workload.Selector(srv),
				Spec: v1alpha1.MinecraftBackupSpec{ServerName: v1alpha1.ServerName(srv.Name), ServerUID: v1alpha1.UID(srv.UID),
					Trigger: v1alpha1.BackupScheduled},
			}
			err := r.Create(ctx, b)
			if kube.Refused(err) && !apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
				res.refused = err.Error()
			} else if err != nil && !apierrors.IsAlreadyExists(err) {
				return res, fmt.Errorf("creating the scheduled backup: %w", err)
			}
		}
		if res.refused == "" {
			res.lastScheduled = due.Format(time.RFC3339)
		}
	}
	res.next = new(metav1.NewTime(next))
	res.requeue = next.Sub(now) + time.Second
	if res.refused != "" {
		res.requeue = min(res.requeue, 30*time.Second)
	}

	keep := int32(defaultKeep)
	if policy.Keep != nil {
		keep = *policy.Keep
	}
	degraded, err := r.pruneScheduled(ctx, backups, int(keep))
	res.degraded = degraded
	return res, err
}

// dueSlot is the newest slot after last that is due at now. Older missed
// slots are skipped, so downtime is never replayed one slot per pass. Next
// returns the zero time when it finds no occurrence.
func dueSlot(sched cron.Schedule, last, now time.Time) (time.Time, bool) {
	due := sched.Next(last)
	if due.IsZero() || now.Before(due) {
		return time.Time{}, false
	}
	for next := sched.Next(due); !next.IsZero() && !now.Before(next); next = sched.Next(due) {
		due = next
	}
	return due, true
}

// scheduledBackupWaiting keeps slots from piling up while a scheduled
// backup waits, for example for a Folia server to stop.
func scheduledBackupWaiting(backups []v1alpha1.MinecraftBackup) bool {
	return slices.ContainsFunc(backups, func(b v1alpha1.MinecraftBackup) bool {
		return b.Spec.Trigger == v1alpha1.BackupScheduled && !queue.Done(b.Status.Phase) && b.DeletionTimestamp.IsZero()
	})
}

// pruneScheduled deletes completed scheduled backups beyond keep and
// reports whether the newest finished one failed.
func (r *Reconciler) pruneScheduled(ctx context.Context, backups []v1alpha1.MinecraftBackup, keep int) (bool, error) {
	// Sort references only. Backup status can contain a full runtime manifest.
	scheduled := make([]*v1alpha1.MinecraftBackup, 0, len(backups))
	for i := range backups {
		b := &backups[i]
		if b.Spec.Trigger == v1alpha1.BackupScheduled && b.DeletionTimestamp.IsZero() {
			scheduled = append(scheduled, b)
		}
	}
	slices.SortFunc(scheduled, func(a, b *v1alpha1.MinecraftBackup) int { return b.CreationTimestamp.Compare(a.CreationTimestamp.Time) })
	degraded := false
	for _, b := range scheduled {
		if queue.Done(b.Status.Phase) {
			degraded = b.Status.Phase == v1alpha1.OperationFailed
			break
		}
	}
	kept := 0
	for _, b := range scheduled {
		if b.Status.Phase != v1alpha1.OperationCompleted {
			continue
		}
		if kept < keep {
			kept++
			continue
		}
		if err := r.Delete(ctx, b); client.IgnoreNotFound(err) != nil {
			return degraded, err
		}
	}
	return degraded, nil
}

func lastBackup(backups []v1alpha1.MinecraftBackup) *v1alpha1.BackupReferenceStatus {
	var last *v1alpha1.MinecraftBackup
	for i := range backups {
		b := &backups[i]
		if b.Status.Phase != v1alpha1.OperationCompleted || b.Status.CompletionTime == nil || !b.DeletionTimestamp.IsZero() {
			continue
		}
		if last == nil || b.Status.CompletionTime.After(last.Status.CompletionTime.Time) {
			last = b
		}
	}
	if last == nil {
		return nil
	}
	return &v1alpha1.BackupReferenceStatus{Name: v1alpha1.ObjectName(last.Name), UID: v1alpha1.UID(last.UID),
		CompletionTime: last.Status.CompletionTime.DeepCopy()}
}
