package server

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/workload"
)

// bootstrap fills a new server's first volume from spec.bootstrap.backup.
func (r *Reconciler) bootstrap(ctx context.Context, srv *v1alpha1.MinecraftServer, p resolve.Result, st *statusBuilder) (ctrl.Result, error) {
	if err := r.applyJobPolicy(ctx, srv, ""); err != nil {
		return ctrl.Result{}, err
	}
	rs, err := r.bootstrapRestore(ctx, srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	st.violations(p.Violations)
	if string(rs.Spec.ServerUID) != string(srv.UID) {
		// A previous server's (this one was recreated under its name), or
		// one a user created; its deletion need not enqueue this server.
		if !rs.DeletionTimestamp.IsZero() {
			st.bootstrapping = fmt.Sprintf("waiting for MinecraftRestore %q of another server to be deleted", rs.Name)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, r.writeStatus(ctx, srv, st)
		}
		st.bootstrapFailed = fmt.Sprintf("MinecraftRestore %q belongs to another server; delete it to bootstrap this one", rs.Name)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, r.writeStatus(ctx, srv, st)
	}
	switch rs.Status.Phase {
	case v1alpha1.OperationFailed:
		msg := "restoring the bootstrap backup failed"
		if c := meta.FindStatusCondition(rs.Status.Conditions, v1alpha1.RestoreConditionSucceeded); c != nil {
			msg += ": " + c.Message
		}
		st.bootstrapFailed = msg
		return ctrl.Result{}, r.writeStatus(ctx, srv, st)
	case v1alpha1.OperationCompleted:
		// The cache can lag behind the restore's commit; an uncached read
		// tells that from a volume deleted since.
		vol, err := workload.Volumes(ctx, r.APIReader, srv)
		if err != nil {
			return ctrl.Result{}, err
		}
		if vol.Initialized() {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		st.bootstrapFailed = fmt.Sprintf("the bootstrapped volume no longer exists; delete MinecraftRestore %q to bootstrap again", rs.Name)
		return ctrl.Result{}, r.writeStatus(ctx, srv, st)
	default:
		st.bootstrapping = "restoring the bootstrap backup"
		return ctrl.Result{RequeueAfter: 5 * time.Second}, r.writeStatus(ctx, srv, st)
	}
}

func (r *Reconciler) bootstrapRestore(ctx context.Context, srv *v1alpha1.MinecraftServer) (*v1alpha1.MinecraftRestore, error) {
	rs := &v1alpha1.MinecraftRestore{}
	key := types.NamespacedName{Namespace: srv.Namespace, Name: srv.Name + "-bootstrap"}
	err := r.Get(ctx, key, rs)
	if apierrors.IsNotFound(err) {
		src := srv.Spec.Bootstrap.Backup
		rs = &v1alpha1.MinecraftRestore{
			Name: key.Name, Namespace: key.Namespace,
			Labels:          workload.Selector(srv),
			OwnerReferences: workload.OwnerReferences(srv),
			Spec: v1alpha1.MinecraftRestoreSpec{ServerName: v1alpha1.ServerName(srv.Name), ServerUID: v1alpha1.UID(srv.UID),
				Source: v1alpha1.DataSource{Backup: &v1alpha1.LocalBackupReference{Name: src.Name, UID: src.UID}}, SafetyBackup: new(false)},
		}
		return rs, r.Create(ctx, rs)
	}
	return rs, err
}
