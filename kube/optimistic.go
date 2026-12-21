package kube

import (
	"context"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// SetFinalizer adds or removes a finalizer with a patch of the finalizers
// alone (guarded by the resourceVersion), so the operator never writes back
// a spec it read. Removing it from an object that is gone is done.
func SetFinalizer(ctx context.Context, c client.Client, obj client.Object, name string, present bool) error {
	if controllerutil.ContainsFinalizer(obj, name) == present {
		return nil
	}
	before := obj.DeepCopyObject().(client.Object)
	if present {
		controllerutil.AddFinalizer(obj, name)
	} else {
		controllerutil.RemoveFinalizer(obj, name)
	}
	err := c.Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if !present && apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// PatchAnnotations changes obj's annotations with a patch of them alone
// (guarded by the resourceVersion), so the operator never writes back a
// spec it read. mutate gets a map also when obj has none: users can clear
// them.
func PatchAnnotations(ctx context.Context, c client.Client, obj client.Object, mutate func(map[string]string)) error {
	before := obj.DeepCopyObject().(client.Object)
	a := obj.GetAnnotations()
	if a == nil {
		a = map[string]string{}
	}
	mutate(a)
	obj.SetAnnotations(a)
	return c.Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// RequeueOnConflict retries a pass that lost an optimistic-lock race with a
// fresher cache instead of reporting an error.
func RequeueOnConflict(res ctrl.Result, err error) (ctrl.Result, error) {
	if apierrors.IsConflict(err) {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return res, err
}
