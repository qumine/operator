// Package serverclass resolves a server's MinecraftServerClass, the named or
// the default one, and reports each class's readiness.
package serverclass

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
)

// ResolveCached uses the default annotation index registered on the manager.
// Use Resolve for uncached reads, including the final restore checks.
func ResolveCached(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer) (*v1alpha1.MinecraftServerClass, string, error) {
	if srv.Spec.ClassName != "" {
		return Resolve(ctx, c, srv)
	}
	return resolveDefault(ctx, c, defaultClasses)
}

// Resolve returns the named or default class, or nil and the reason it
// is missing.
func Resolve(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer) (*v1alpha1.MinecraftServerClass, string, error) {
	if name := string(srv.Spec.ClassName); name != "" {
		var class v1alpha1.MinecraftServerClass
		err := c.Get(ctx, types.NamespacedName{Name: name}, &class)
		if err == nil {
			return &class, "", nil
		}
		if apierrors.IsNotFound(err) {
			return nil, fmt.Sprintf("MinecraftServerClass %q does not exist", name), nil
		}
		return nil, "", err
	}
	return resolveDefault(ctx, c)
}

func resolveDefault(ctx context.Context, c client.Reader, opts ...client.ListOption) (*v1alpha1.MinecraftServerClass, string, error) {
	var list v1alpha1.MinecraftServerClassList
	if err := c.List(ctx, &list, opts...); err != nil {
		return nil, "", err
	}
	var defaults []*v1alpha1.MinecraftServerClass
	for i := range list.Items {
		if IsDefault(&list.Items[i]) {
			defaults = append(defaults, &list.Items[i])
		}
	}
	switch len(defaults) {
	case 0:
		return nil, fmt.Sprintf("spec.className is empty and no MinecraftServerClass is annotated %s: \"true\"", v1alpha1.AnnotationDefaultClass), nil
	case 1:
		return defaults[0], "", nil
	default:
		names := make([]string, 0, len(defaults))
		for _, d := range defaults {
			names = append(names, d.Name)
		}
		slices.Sort(names)
		return nil, "spec.className is empty and several classes are annotated as the default: " + strings.Join(names, ", "), nil
	}
}

// IsDefault identifies classes considered for servers without a class name.
func IsDefault(c *v1alpha1.MinecraftServerClass) bool {
	return c.Annotations[v1alpha1.AnnotationDefaultClass] == "true"
}

type Reconciler struct {
	client.Client
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var class v1alpha1.MinecraftServerClass
	if err := r.Get(ctx, req.NamespacedName, &class); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := class.Status.DeepCopy()
	class.Status.ObservedGeneration = class.Generation
	status, reason, msg := metav1.ConditionTrue, "Ready", "the catalog and backup location exist"
	found, err := kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Name: string(class.Spec.CatalogName)}, &v1alpha1.MinecraftRuntimeCatalog{})
	if err != nil {
		return ctrl.Result{}, err
	}
	if !found {
		status, reason, msg = metav1.ConditionFalse, v1alpha1.ClassReasonCatalogNotFound, fmt.Sprintf("MinecraftRuntimeCatalog %q does not exist", class.Spec.CatalogName)
	} else if b := class.Spec.Backups; b != nil {
		found, err := kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Name: string(b.LocationName)}, &v1alpha1.MinecraftBackupLocation{})
		if err != nil {
			return ctrl.Result{}, err
		}
		if !found {
			status, reason, msg = metav1.ConditionFalse, v1alpha1.ClassReasonBackupLocationNotFound, fmt.Sprintf("MinecraftBackupLocation %q does not exist", b.LocationName)
		}
	}
	kube.SetCondition(&class.Status.Conditions, class.Generation, v1alpha1.ClassConditionReady, status, reason, msg)
	if equality.Semantic.DeepEqual(before, &class.Status) {
		return ctrl.Result{}, nil
	}
	return kube.RequeueOnConflict(ctrl.Result{}, r.Status().Update(ctx, &class))
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	classesOf := func(field string) handler.EventHandler {
		return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			var list v1alpha1.MinecraftServerClassList
			if c.List(ctx, &list, client.MatchingFields{field: o.GetName()}, client.UnsafeDisableDeepCopy) != nil {
				return nil
			}
			reqs := make([]reconcile.Request, 0, len(list.Items))
			for _, cl := range list.Items {
				reqs = append(reqs, reconcile.Request{Name: cl.Name})
			}
			return reqs
		})
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.MinecraftServerClass{}).
		Watches(&v1alpha1.MinecraftRuntimeCatalog{}, classesOf(CatalogIndex)).
		Watches(&v1alpha1.MinecraftBackupLocation{}, classesOf(locationIndex)).
		Named("minecraftserverclass").
		Complete(r)
}

const (
	CatalogIndex  = "spec.catalogName"
	locationIndex = "spec.backups.locationName"
	defaultIndex  = "metadata.annotations." + v1alpha1.AnnotationDefaultClass
)

var defaultClasses = client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector(defaultIndex, "true")}

// Indexes are the class indexes Reconciler reads.
var Indexes = []kube.Index{
	{Object: &v1alpha1.MinecraftServerClass{}, Field: defaultIndex, Extract: func(o client.Object) []string {
		if IsDefault(o.(*v1alpha1.MinecraftServerClass)) {
			return []string{"true"}
		}
		return nil
	}},
	{Object: &v1alpha1.MinecraftServerClass{}, Field: CatalogIndex, Extract: func(o client.Object) []string {
		return []string{string(o.(*v1alpha1.MinecraftServerClass).Spec.CatalogName)}
	}},
	{Object: &v1alpha1.MinecraftServerClass{}, Field: locationIndex, Extract: func(o client.Object) []string {
		if b := o.(*v1alpha1.MinecraftServerClass).Spec.Backups; b != nil {
			return []string{string(b.LocationName)}
		}
		return nil
	}},
}
