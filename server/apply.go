package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/csaupgrade"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/workload"
)

func (r *Reconciler) apply(ctx context.Context, obj client.Object) error {
	_, err := r.send(ctx, obj)
	return err
}

// send records the revision returned by server-side apply.
func (r *Reconciler) send(ctx context.Context, obj client.Object) (appliedObject, error) {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return appliedObject{}, err
	}
	unstructured.RemoveNestedField(u, "status")
	sent := &unstructured.Unstructured{Object: u}
	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(sent), client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		return appliedObject{}, err
	}
	return appliedObject{resourceVersion: sent.GetResourceVersion(), uid: sent.GetUID(), generation: sent.GetGeneration()}, nil
}

// matches reports that live still is what the apply answered. The gateway
// writes its activity to a route's status, and Kubernetes the Pod's progress to
// a StatefulSet's, which changes the resourceVersion but not the generation.
// Labels and ownership are outside the spec, so check them separately before
// skipping a write.
func (a appliedObject) matches(live, desired client.Object) bool {
	if live.GetResourceVersion() == a.resourceVersion {
		return true
	}
	switch desired.(type) {
	case *gatewayv1alpha1.MinecraftRoute, *appsv1.StatefulSet:
	default:
		return false
	}
	if live.GetUID() != a.uid || live.GetGeneration() != a.generation {
		return false
	}
	return containsAll(live.GetLabels(), desired.GetLabels()) && equality.Semantic.DeepEqual(live.GetOwnerReferences(), desired.GetOwnerReferences())
}

// ensure skips an unchanged apply only while the cache confirms its revision.
// Use apply for Secrets, which the manager does not cache.
func (r *Reconciler) ensure(ctx context.Context, srv *v1alpha1.MinecraftServer, obj client.Object) error {
	_, err := r.ensureVersion(ctx, srv, obj)
	return err
}

func (r *Reconciler) ensureVersion(ctx context.Context, srv *v1alpha1.MinecraftServer, obj client.Object) (string, error) {
	key := obj.GetObjectKind().GroupVersionKind().Kind + "/" + obj.GetName()
	sum, err := digest(obj)
	if err != nil {
		return "", err
	}
	if prev := r.lastApplied(srv, key, sum); prev.resourceVersion != "" {
		live := reflect.New(reflect.TypeOf(obj).Elem()).Interface().(client.Object)
		if err := r.Get(ctx, client.ObjectKeyFromObject(obj), live); err == nil && prev.matches(live, obj) {
			return live.GetResourceVersion(), nil
		}
	}
	sent, err := r.send(ctx, obj)
	r.recordApply(srv, key, sum, sent, err)
	return sent.resourceVersion, err
}

// digest identifies what an apply of obj sends, without the resourceVersion
// and UID that only make it conditional.
func digest(obj any) ([sha256.Size]byte, error) {
	if o, ok := obj.(metav1.Object); ok {
		rv, uid := o.GetResourceVersion(), o.GetUID()
		o.SetResourceVersion("")
		o.SetUID("")
		defer func() { o.SetResourceVersion(rv); o.SetUID(uid) }()
	}
	h := sha256.New()
	if err := json.NewEncoder(h).Encode(obj); err != nil {
		return [sha256.Size]byte{}, err
	}
	return [sha256.Size]byte(h.Sum(nil)), nil
}

// lastApplied returns the revision only for an identical desired object.
func (r *Reconciler) lastApplied(srv *v1alpha1.MinecraftServer, key string, sum [sha256.Size]byte) appliedObject {
	var prev appliedObject
	r.mem.with(srv.UID, func(m *serverMemory) {
		if a, ok := m.applied[key]; ok && a.digest == sum {
			prev = a
		}
	})
	return prev
}

// recordApply remembers an apply of key, and forgets one that failed.
func (r *Reconciler) recordApply(srv *v1alpha1.MinecraftServer, key string, sum [sha256.Size]byte, applied appliedObject, err error) {
	r.mem.with(srv.UID, func(m *serverMemory) {
		if err != nil {
			delete(m.applied, key)
			return
		}
		if m.applied == nil {
			m.applied = map[string]appliedObject{}
		}
		applied.digest = sum
		m.applied[key] = applied
	})
}

func (r *Reconciler) scaleToZero(ctx context.Context, sts *appsv1.StatefulSet) error {
	next := sts.DeepCopy()
	next.Spec.Replicas = new(int32)
	if err := r.Patch(ctx, next, client.MergeFromWithOptions(sts, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	*sts = *next
	return nil
}

// stateFieldOwner owns the StatefulSet's replicas and run annotations apart
// from the Pod template, so updating them never touches a running server's
// template, and annotations it stops setting are removed.
const stateFieldOwner = "qumine-operator-state"

// applyRunState with a resourceVersion fails on a stale read instead of
// reverting newer state. Like ensure, it sends nothing when it applied the
// same state last and resourceVersion is the one that apply answered, or live,
// at that version, still has the state.
func (r *Reconciler) applyRunState(ctx context.Context, srv *v1alpha1.MinecraftServer, live *appsv1.StatefulSet, replicas int32, annotations map[string]string, resourceVersion string) error {
	// The server UID already scopes the cache. Only replicas and run
	// annotations can vary within it.
	const key = "StatefulSet run state"
	sum, err := digest(struct {
		Replicas    int32
		Annotations map[string]string
	}{replicas, annotations})
	if err != nil {
		return err
	}
	if prev := r.lastApplied(srv, key, sum); resourceVersion != "" && prev.resourceVersion != "" {
		if prev.resourceVersion == resourceVersion {
			return nil
		}
		if live != nil && live.ResourceVersion == resourceVersion && live.UID == prev.uid && live.Generation == prev.generation &&
			ptr.Deref(live.Spec.Replicas, 0) == replicas && containsAll(live.Annotations, annotations) {
			return nil
		}
	}
	ann := make(map[string]any, len(annotations))
	for k, v := range annotations {
		ann[k] = v
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": map[string]any{"name": workload.StatefulSetName(srv), "namespace": srv.Namespace, "annotations": ann},
		"spec":     map[string]any{"replicas": int64(replicas)},
	}}
	u.SetResourceVersion(resourceVersion)
	err = r.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(stateFieldOwner), client.ForceOwnership)
	r.recordApply(srv, key, sum, appliedObject{resourceVersion: u.GetResourceVersion(), uid: u.GetUID(), generation: u.GetGeneration()}, err)
	return err
}

func containsAll(m, want map[string]string) bool {
	for k, v := range want {
		if got, ok := m[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func stsAnnotations(gen int64, class *v1alpha1.AppliedClassStatus) (map[string]string, error) {
	a := map[string]string{AnnotationAppliedGeneration: strconv.FormatInt(gen, 10)}
	if class != nil {
		classRaw, err := json.Marshal(class)
		if err != nil {
			return nil, err
		}
		a[AnnotationAppliedClass] = string(classRaw)
	}
	return a, nil
}

// unstickPod deletes a Pod that is not ready and runs an outdated template.
// A StatefulSet does not replace such a Pod (one stuck pulling a missing
// image, say), so a corrected spec would never reach it.
func (r *Reconciler) unstickPod(ctx context.Context, pod *corev1.Pod, tmpl appliedTemplate) error {
	if pod == nil || pod.DeletionTimestamp != nil || workload.Ready(pod) ||
		(pod.Annotations[AnnotationConfigHash] == tmpl.hash && pod.Annotations[AnnotationRestartRequest] == tmpl.token) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, pod))
}

func (r *Reconciler) reconcileVolume(ctx context.Context, srv *v1alpha1.MinecraftServer, obs *observed, size resource.Quantity) error {
	if obs.pvc == nil {
		pvc := workload.PersistentVolumeClaim(srv, size, (*string)(obs.class.Spec.StorageClassName))
		pvc.Name = obs.claimName
		return r.apply(ctx, pvc)
	}
	if obs.volumeSize != nil && size.Cmp(*obs.volumeSize) > 0 {
		patch := client.MergeFromWithOptions(obs.pvc, client.MergeFromWithOptimisticLock{})
		obs.pvc = obs.pvc.DeepCopy()
		obs.pvc.Spec.Resources.Requests[corev1.ResourceStorage] = size
		if err := r.Patch(ctx, obs.pvc, patch); err != nil {
			return fmt.Errorf("growing volume: %w", err)
		}
	}
	return nil
}

func (r *Reconciler) reconcileSupporting(ctx context.Context, p *pass) error {
	srv, obs := p.srv, p.obs
	access, generation, err := r.accessConfigMap(ctx, srv)
	if err != nil {
		return err
	}
	svc := Service(srv, obs.class, obs.svc, false)
	if obs.svc != nil && IsHeadless(obs.svc) != IsHeadless(svc) {
		// The cluster IP is immutable: switching exposure recreates the
		// Service.
		if err := r.Delete(ctx, obs.svc, client.Preconditions{UID: &obs.svc.UID}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("replacing the Service: %w", err)
		}
		obs.svc = nil
	}
	if err := r.ensure(ctx, srv, access); err != nil {
		return fmt.Errorf("applying access ConfigMap: %w", err)
	}
	if err := r.ensureToken(ctx, p); err != nil {
		return fmt.Errorf("applying the agent token Secret: %w", err)
	}
	if p.unprotected != nil && !p.stopsOnly {
		return p.unprotected
	}
	if obs.svcNameTaken, err = r.ensureService(ctx, srv, obs.svc, func(live *corev1.Service, keepOnly bool) *corev1.Service {
		return Service(srv, obs.class, live, keepOnly)
	}); err != nil {
		return fmt.Errorf("applying the Service: %w", err)
	}
	obs.accessGeneration = generation
	return r.reconcilePortsService(ctx, srv, obs)
}

// The manager never caches Secrets, so nothing shows a pass that the agent's
// token was deleted or edited, and a Pod that can't mount it brings no event
// either. A start applies it, and until the server's process runs a pass looks
// after it every tokenRepair. A process that runs has it mounted, so only the
// operator's own access to the agent waits for the repair.
const (
	tokenRepair        = 10 * time.Second
	tokenRepairRunning = 5 * time.Minute
)

func (r *Reconciler) ensureToken(ctx context.Context, p *pass) error {
	secret := AgentTokenSecret(p.srv, r.Agents.Token(p.srv))
	if r.oneByOne() {
		return r.apply(ctx, secret)
	}
	key := "Secret/" + secret.Name
	sum, err := digest(secret)
	if err != nil {
		return err
	}
	starts := p.run.replicas > 0 && (p.obs.sts == nil || ptr.Deref(p.obs.sts.Spec.Replicas, 0) == 0)
	repair, running := tokenRepair, workload.Started(p.obs.pod)
	if running {
		repair = tokenRepairRunning
	}
	next := repair
	if prev := r.lastApplied(p.srv, key, sum); !starts && !prev.at.IsZero() && time.Since(prev.at) < repair {
		next -= time.Since(prev.at)
	} else {
		sent, err := r.send(ctx, secret)
		sent.at = time.Now()
		r.recordApply(p.srv, key, sum, sent, err)
		if err != nil {
			return err
		}
	}
	if p.run.replicas > 0 && !running {
		p.run.after(next)
	}
	return nil
}

// reconcilePortsService applies the Service that publishes spec.ports
// beside a gateway, and deletes it once the server needs none. A port
// removed from spec.ports leaves the Service at once.
func (r *Reconciler) reconcilePortsService(ctx context.Context, srv *v1alpha1.MinecraftServer, obs *observed) error {
	svc := PortsService(srv, obs.class, obs.portsSvc, false)
	if svc == nil {
		if obs.portsSvc == nil {
			return nil
		}
		err := r.Delete(ctx, obs.portsSvc, client.Preconditions{UID: &obs.portsSvc.UID})
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting the ports Service: %w", err)
		}
		obs.portsSvc = nil
		return nil
	}
	// Another server can be named <server>-ports.
	var err error
	if obs.portsNameTaken, err = r.ensureService(ctx, srv, obs.portsSvc, func(live *corev1.Service, keepOnly bool) *corev1.Service {
		return PortsService(srv, obs.class, live, keepOnly)
	}); err != nil {
		return fmt.Errorf("applying the ports Service: %w", err)
	}
	return nil
}

// ensureService applies svc, and when the API server refuses it as invalid
// while it asks for new node ports (one is taken, or outside the cluster's
// range), applies keepOnly instead: the cluster then allocates them, and
// later passes keep what it allocated.
func (r *Reconciler) ensureService(ctx context.Context, srv *v1alpha1.MinecraftServer, live *corev1.Service,
	build func(live *corev1.Service, keepOnly bool) *corev1.Service) (taken bool, err error) {
	send := func(keepOnly bool) error {
		if live == nil {
			if live, taken, err = r.createOwned(ctx, srv, build(nil, keepOnly)); err != nil || live == nil {
				return err
			}
		}
		if err := r.ownByApply(ctx, live); err != nil {
			return err
		}
		svc := build(live, keepOnly)
		svc.UID = live.UID
		return r.ensure(ctx, srv, svc)
	}
	err = send(false)
	if !apierrors.IsInvalid(err) || equality.Semantic.DeepEqual(build(live, true).Spec.Ports, build(live, false).Spec.Ports) {
		return taken, err
	}
	err = send(true)
	return taken, err
}

var errDeletedMeanwhile = errors.New("it was deleted meanwhile")

// createOwned creates svc. Another server or a user can have a Service of the
// name, which an apply would take over, and only one of two servers can create
// it. taken reports that another has it, and live is the server's own one, if
// that exists though the cache did not show it.
func (r *Reconciler) createOwned(ctx context.Context, srv *v1alpha1.MinecraftServer, svc *corev1.Service) (live *corev1.Service, taken bool, err error) {
	sum, err := digest(svc)
	if err != nil {
		return nil, false, err
	}
	err = r.Create(ctx, svc, client.FieldOwner(fieldOwner))
	if apierrors.IsAlreadyExists(err) {
		live, taken, err = ownService(ctx, r.APIReader, srv, svc.Name)
		if err == nil && live == nil && !taken {
			err = apierrors.NewConflict(corev1.Resource("services"), svc.Name, errDeletedMeanwhile)
		}
		return live, taken, err
	}
	if err != nil {
		return nil, false, err
	}
	if err := r.ownByApply(ctx, svc); err != nil {
		return nil, false, err
	}
	r.recordApply(srv, "Service/"+svc.Name, sum, appliedObject{resourceVersion: svc.ResourceVersion, uid: svc.UID, generation: svc.Generation}, nil)
	return nil, false, nil
}

// ownByApply hands what a create wrote to live to the operator's applies, so
// that a later one, also an older operator's, removes what it leaves out.
func (r *Reconciler) ownByApply(ctx context.Context, live client.Object) error {
	patch, err := csaupgrade.UpgradeManagedFieldsPatch(live, sets.New(fieldOwner), fieldOwner)
	if err != nil || patch == nil {
		return err
	}
	return r.Patch(ctx, live, client.RawPatch(types.JSONPatchType, patch))
}

func (r *Reconciler) ensurePolicies(ctx context.Context, srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass) error {
	for _, policy := range []*networkingv1.NetworkPolicy{
		NetworkPolicy(srv, class, r.Network), JobNetworkPolicy(srv, r.Network), FilesNetworkPolicy(srv, r.Network),
	} {
		if err := r.ensurePolicy(ctx, srv, policy); err != nil {
			return err
		}
	}
	return nil
}

// protect applies the policies a server needs before it starts, and then opens
// the way to the download cache if it is to use that, or closes it. That way is
// no condition for a start: a Pod that has the cache's address without it goes on
// without the cache. So it comes last, and takes no place in a quota that a
// policy of the server needs.
func (r *Reconciler) protect(ctx context.Context, srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass, desired *resolve.Applied) error {
	err := r.ensurePolicies(ctx, srv, class)
	if desired.Pod.DownloadCache != "" && err == nil {
		r.openCache(ctx, srv)
		return nil
	}
	// A quota refuses with Forbidden. The next pass finds the place free.
	if desired.Pod.DownloadCache == "" || apierrors.IsForbidden(err) {
		if err := r.closeCache(ctx, srv); err != nil {
			logf.FromContext(ctx).Error(err, "closing the way to the download cache")
		}
	}
	return err
}

// classUsesCache reports whether servers of the class may use the download
// cache at all.
func (r *Reconciler) classUsesCache(class *v1alpha1.MinecraftServerClass) bool {
	d := class.Spec.Downloads
	return r.Network.CacheService != "" && d != nil && d.Cache == v1alpha1.DownloadCachePrefer
}

// closeCache deletes the server's own CacheNetworkPolicy, if there is one.
func (r *Reconciler) closeCache(ctx context.Context, srv *v1alpha1.MinecraftServer) error {
	live, err := cached[networkingv1.NetworkPolicy](ctx, r.Client, types.NamespacedName{Namespace: srv.Namespace, Name: PolicyName(srv, "cache")})
	if err != nil || live == nil || !metav1.IsControlledBy(live, srv) {
		return err
	}
	return client.IgnoreNotFound(r.Delete(ctx, live, client.Preconditions{UID: &live.UID, ResourceVersion: &live.ResourceVersion}))
}

// openCache lets the server's Pods with the cache's address reach it.
func (r *Reconciler) openCache(ctx context.Context, srv *v1alpha1.MinecraftServer) {
	if err := r.applyCachePolicy(ctx, srv); err != nil {
		logf.FromContext(ctx).Error(err, "opening the way to the download cache: the server downloads directly")
	}
}

// applyCachePolicy creates the policy, or applies it to the server's own one. An
// apply alone would take over somebody else's of that name.
func (r *Reconciler) applyCachePolicy(ctx context.Context, srv *v1alpha1.MinecraftServer) error {
	policy := CacheNetworkPolicy(srv, r.Network)
	key := client.ObjectKeyFromObject(policy)
	live, err := cached[networkingv1.NetworkPolicy](ctx, r.Client, key)
	if err != nil {
		return err
	}
	if live != nil {
		// The operator's cache can be late, so a conflict is worth another look.
		if err := r.reapplyOwn(ctx, srv, policy, live); !apierrors.IsConflict(err) {
			return err
		}
	} else {
		created := policy.DeepCopy()
		err := r.Create(ctx, created, client.FieldOwner(fieldOwner))
		if err == nil {
			return r.ownByApply(ctx, created)
		}
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	live = &networkingv1.NetworkPolicy{}
	if err := r.APIReader.Get(ctx, key, live); err != nil {
		return err
	}
	return r.reapplyOwn(ctx, srv, policy, live)
}

// reapplyOwn applies policy to live, if that is the server's and still as it was
// read.
func (r *Reconciler) reapplyOwn(ctx context.Context, srv *v1alpha1.MinecraftServer, policy, live *networkingv1.NetworkPolicy) error {
	if !metav1.IsControlledBy(live, srv) {
		return fmt.Errorf("the NetworkPolicy %s belongs to somebody else", live.Name)
	}
	policy.UID, policy.ResourceVersion = live.UID, live.ResourceVersion
	return r.ensure(ctx, srv, policy)
}

// ensurePolicy applies policy under its own name (PolicyName), or under the
// name older operators gave it while the server has that one: server fox's
// fox-jobs is also the name of server fox-jobs' policy.
func (r *Reconciler) ensurePolicy(ctx context.Context, srv *v1alpha1.MinecraftServer, policy *networkingv1.NetworkPolicy) error {
	own := client.ObjectKeyFromObject(policy)
	older := types.NamespacedName{Namespace: srv.Namespace, Name: olderPolicyName(srv, policy.Labels[kube.LabelComponent])}
	live, err := cached[networkingv1.NetworkPolicy](ctx, r.Client, older)
	if err != nil {
		return err
	}
	if live == nil || !metav1.IsControlledBy(live, srv) {
		return r.ensure(ctx, srv, policy)
	}
	policy.Name, policy.UID = older.Name, live.UID
	if err := r.ensure(ctx, srv, policy); err != nil {
		return err
	}
	// Left when an older operator ran in between.
	extra, err := cached[networkingv1.NetworkPolicy](ctx, r.Client, own)
	if err != nil || extra == nil || !metav1.IsControlledBy(extra, srv) {
		return err
	}
	return client.IgnoreNotFound(r.Delete(ctx, extra, client.Preconditions{UID: &extra.UID}))
}

// HeldFor reports whether srv is held for the restore, as recorded on the
// policy of its Jobs.
func HeldFor(ctx context.Context, c client.Reader, srv *v1alpha1.MinecraftServer, restore types.UID) (bool, error) {
	for _, name := range []string{olderPolicyName(srv, "job"), PolicyName(srv, "job")} {
		np := &networkingv1.NetworkPolicy{}
		found, err := kube.Get(ctx, c, types.NamespacedName{Namespace: srv.Namespace, Name: name}, np)
		if err != nil {
			return false, err
		}
		if found && metav1.IsControlledBy(np, srv) && np.Annotations[queue.AnnotationRestoreHold] == string(restore) {
			return true, nil
		}
	}
	return false, nil
}

// applyJobPolicy applies the NetworkPolicy of the server's Jobs on the
// paths that hold the server for a restore and end before
// reconcileSupporting: the restore's Job must never run without it.
func (r *Reconciler) applyJobPolicy(ctx context.Context, srv *v1alpha1.MinecraftServer, restore string) error {
	np := JobNetworkPolicy(srv, r.Network)
	if restore != "" {
		np.Annotations = map[string]string{queue.AnnotationRestoreHold: restore}
	}
	if err := r.ensurePolicy(ctx, srv, np); err != nil {
		return fmt.Errorf("applying the Jobs' NetworkPolicy: %w", err)
	}
	return nil
}

// applyRoute sends the PROXY protocol the target configuration expects.
func (r *Reconciler) applyRoute(ctx context.Context, srv *v1alpha1.MinecraftServer, obs *observed, hostnames []string,
	target *resolve.Applied, opts RouteOptions) error {
	if nativeBedrock(srv) && resolve.Gateway(obs.class).BedrockListener() == nil {
		// The class dropped the only listener this server can attach to. An
		// existing route keeps its references and shows the state's response.
		if obs.route == nil {
			return nil
		}
		return r.ensure(ctx, srv, drainedRoute(srv, obs.class, obs.route, opts.State))
	}
	if obs.route != nil {
		opts.ResourceVersion = obs.route.ResourceVersion
	}
	opts.HoldTimeout = holdTimeout(obs.class)
	return r.ensure(ctx, srv, Route(srv, obs.class, hostnames, gatewayv1alpha1.ProxyProtocol(target.Server.ProxyProtocol), opts))
}

func (r *Reconciler) collectConfigMaps(ctx context.Context, srv *v1alpha1.MinecraftServer, current, desired string, pod *corev1.Pod) error {
	var list corev1.ConfigMapList
	if err := r.List(ctx, &list, client.InNamespace(srv.Namespace),
		client.MatchingFields{workload.ServerUIDIndex: string(srv.UID)}); err != nil {
		return err
	}
	keep := map[string]bool{ConfigName(srv, current): true, ConfigName(srv, desired): true}
	if pod != nil {
		for _, v := range pod.Spec.Volumes {
			if v.ConfigMap != nil {
				keep[v.ConfigMap.Name] = true
			}
		}
	}
	for i := range list.Items {
		if cm := &list.Items[i]; !keep[cm.Name] {
			if err := r.Delete(ctx, cm); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}

// trackWorld records on the PVC, once the server accepted players, which
// runtime saved the world. The PVC is the authority; status mirrors it.
func (r *Reconciler) trackWorld(ctx context.Context, obs *observed, target *resolve.Applied, targetHash string) error {
	if target == nil || obs.pvc == nil || !workload.Ready(obs.pod) || obs.pod.Annotations[AnnotationConfigHash] != targetHash {
		return nil
	}
	world := v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwareType(target.Runtime.Type), DataVersion: target.Runtime.DataVersion}
	if obs.world != nil && obs.world.DataVersion > world.DataVersion {
		world.DataVersion = obs.world.DataVersion
	}
	initialized := obs.dataInitialized
	if initialized == nil {
		initialized = &metav1.Time{Time: time.Now().UTC().Truncate(time.Second)}
	}
	stamp := workload.Selection{Runtime: resolve.RuntimeStatus(target.Runtime), ContentSHA256: resolve.ContentSHA256(target.Server)}.Encode()
	if obs.world != nil && *obs.world == world && obs.dataInitialized != nil && obs.pvc.Annotations[workload.AnnotationSelection] == stamp && obs.pvc.Annotations[workload.AnnotationPreparedSelection] == "" {
		return nil
	}
	if err := kube.PatchAnnotations(ctx, r.Client, obs.pvc, func(annotations map[string]string) {
		delete(annotations, workload.AnnotationPreparedSelection)
		annotations[workload.AnnotationSelection] = stamp
		annotations[workload.AnnotationDataInitializedTime] = initialized.UTC().Format(time.RFC3339)
		annotations[workload.AnnotationWorldSoftwareType] = string(world.SoftwareType)
		annotations[workload.AnnotationWorldDataVersion] = strconv.Itoa(int(world.DataVersion))
	}); err != nil {
		return fmt.Errorf("recording the world on the volume: %w", err)
	}
	obs.world, obs.dataInitialized = &world, initialized
	return nil
}

// ensurePullSecret copies the catalog's pull secret into the server's
// namespace. Without the source it returns "": the Pod then fails to pull
// and reports why. Other errors are returned, so a transient one never
// changes the applied configuration (and restarts the server).
func (r *Reconciler) ensurePullSecret(ctx context.Context, srv *v1alpha1.MinecraftServer, catalog *v1alpha1.MinecraftRuntimeCatalog) (string, error) {
	name := sandbox.PullSecretName(catalog)
	return r.copies.make(ctx, types.NamespacedName{Namespace: srv.Namespace, Name: name}, func() (string, error) {
		// The catalog of this pass can be from before a change of the
		// reference that another worker copied already. When it is gone, the
		// next pass finds that out.
		now := &v1alpha1.MinecraftRuntimeCatalog{}
		if found, err := kube.Get(ctx, r.APIReader, client.ObjectKeyFromObject(catalog), now); err != nil {
			return "", err
		} else if !found {
			return "", apierrors.NewConflict(v1alpha1.SchemeGroupVersion.WithResource("minecraftruntimecatalogs").GroupResource(), catalog.Name, errDeletedMeanwhile)
		}
		ref := now.Spec.ImagePullSecretRef
		if ref == nil {
			return "", nil
		}
		var src corev1.Secret
		found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: r.OperatorNamespace, Name: string(ref.Name)}, &src)
		if err != nil {
			return "", err
		}
		if !found {
			logf.FromContext(ctx).Info("the catalog's image pull secret does not exist", "catalog", catalog.Name, "secret", ref.Name)
			return "", nil
		}
		dst := &corev1.Secret{
			APIVersion: "v1", Kind: "Secret",
			Name: name, Namespace: srv.Namespace,
			Labels: map[string]string{kube.LabelManagedBy: kube.ManagedBy, kube.LabelComponent: "pull-secret"},
			Type:   corev1.SecretTypeDockerConfigJson,
			Data:   map[string][]byte{corev1.DockerConfigJsonKey: src.Data[corev1.DockerConfigJsonKey]},
		}
		if err := r.apply(ctx, dst); err != nil {
			return "", fmt.Errorf("copying the catalog's image pull secret: %w", err)
		}
		return name, nil
	})
}

// ensureCABundle copies the operator's CA bundle into the server's
// namespace, like ensurePullSecret.
func (r *Reconciler) ensureCABundle(ctx context.Context, srv *v1alpha1.MinecraftServer) (string, error) {
	if r.CABundle == "" {
		return "", nil
	}
	return r.copies.make(ctx, types.NamespacedName{Namespace: srv.Namespace, Name: sandbox.CABundleName}, func() (string, error) {
		var src corev1.ConfigMap
		found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: r.OperatorNamespace, Name: r.CABundle}, &src)
		if err != nil {
			return "", err
		}
		if !found {
			logf.FromContext(ctx).Info("the CA bundle does not exist", "configMap", r.CABundle)
			return "", nil
		}
		dst := &corev1.ConfigMap{
			APIVersion: "v1", Kind: "ConfigMap",
			Name: sandbox.CABundleName, Namespace: srv.Namespace,
			Labels: map[string]string{kube.LabelManagedBy: kube.ManagedBy, kube.LabelComponent: "ca-bundle"},
			Data:   map[string]string{"ca.crt": src.Data["ca.crt"]},
		}
		if err := r.ensure(ctx, srv, dst); err != nil {
			return "", fmt.Errorf("copying the CA bundle: %w", err)
		}
		return sandbox.CABundleName, nil
	})
}

const filesPodIdle = 10 * time.Minute

// reapFilesPod deletes the files Pod once it was idle for filesPodIdle, or
// at once when the volume is needed, and otherwise says when to look again.
// The files Pod is gone only once it no longer exists: a terminating one
// still mounts the volume.
func (r *Reconciler) reapFilesPod(ctx context.Context, srv *v1alpha1.MinecraftServer, volumeNeeded bool) (after time.Duration, gone bool, err error) {
	pod := &corev1.Pod{}
	if found, err := kube.Get(ctx, r.Client, types.NamespacedName{Namespace: srv.Namespace, Name: workload.FilesPodName(srv)}, pod); err != nil || !found {
		return 0, err == nil, err
	}
	if pod.Labels[v1alpha1.LabelServerUID] != string(srv.UID) {
		return 0, true, nil
	}
	if !pod.DeletionTimestamp.IsZero() {
		return 0, false, nil
	}
	last, err := time.Parse(time.RFC3339, pod.Annotations[workload.AnnotationLastUsed])
	if err != nil {
		last = pod.CreationTimestamp.Time
	}
	if idle := time.Since(last); !volumeNeeded && idle < filesPodIdle {
		return filesPodIdle - idle + time.Second, false, nil
	}
	return 0, false, client.IgnoreNotFound(r.Delete(ctx, pod, client.GracePeriodSeconds(5)))
}
