package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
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
	coreapply "k8s.io/client-go/applyconfigurations/core/v1"
	metaapply "k8s.io/client-go/applyconfigurations/meta/v1"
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
	unstructured.RemoveNestedField(u, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(u, "spec", "template", "metadata", "creationTimestamp")
	sent := &unstructured.Unstructured{Object: u}
	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(sent), client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		return appliedObject{}, err
	}
	applied := appliedObject{resourceVersion: sent.GetResourceVersion()}
	if _, ok := obj.(*gatewayv1alpha1.MinecraftRoute); ok && sent.GetUID() != "" && sent.GetGeneration() > 0 {
		applied.route = &routeRevision{uid: sent.GetUID(), generation: sent.GetGeneration()}
	}
	return applied, nil
}

// Route activity updates change the resource version without changing the
// spec generation. Labels and ownership are outside the spec, so check
// them separately before skipping a write.
func (a appliedObject) matches(live, desired client.Object) bool {
	if live.GetResourceVersion() == a.resourceVersion {
		return true
	}
	if a.route == nil || live.GetUID() != a.route.uid || live.GetGeneration() != a.route.generation || !live.GetDeletionTimestamp().IsZero() {
		return false
	}
	for k, want := range desired.GetLabels() {
		if got, ok := live.GetLabels()[k]; !ok || got != want {
			return false
		}
	}
	return equality.Semantic.DeepEqual(live.GetOwnerReferences(), desired.GetOwnerReferences())
}

// ensure skips an unchanged apply only while the cache confirms its revision.
// Secrets are never cached and always go to the API server.
func (r *Reconciler) ensure(ctx context.Context, srv *v1alpha1.MinecraftServer, obj client.Object) error {
	_, err := r.ensureVersion(ctx, srv, obj)
	return err
}

func (r *Reconciler) ensureVersion(ctx context.Context, srv *v1alpha1.MinecraftServer, obj client.Object) (string, error) {
	if _, ok := obj.(*corev1.Secret); ok {
		sent, err := r.send(ctx, obj)
		return sent.resourceVersion, err
	}
	key := obj.GetObjectKind().GroupVersionKind().Kind + "/" + obj.GetName()
	sum, err := digest(obj)
	if err != nil {
		return "", err
	}
	if prev := r.lastApplied(srv, key, sum); prev.resourceVersion != "" {
		// Only read the version. Never mutate the informer-owned object.
		live := reflect.New(reflect.TypeOf(obj).Elem()).Interface().(client.Object)
		if err := r.Get(ctx, client.ObjectKeyFromObject(obj), live, client.UnsafeDisableDeepCopy); err == nil && prev.matches(live, obj) {
			return live.GetResourceVersion(), nil
		}
	}
	sent, err := r.send(ctx, obj)
	r.recordApply(srv, key, sum, sent, err)
	return sent.resourceVersion, err
}

// A stopped server has no Pod to confirm the template, so planUpdate
// requests a full apply. Reuse only a pair we applied and still observe.
type stoppedTemplate struct {
	digest                        [sha256.Size]byte
	claim, restart, configVersion string
}

func (r *Reconciler) stoppedCurrent(srv *v1alpha1.MinecraftServer, obs *observed, plan updatePlan, stamp stoppedTemplate) bool {
	if !plan.same || obs.applied == nil || stamp.configVersion == "" || obs.sts.ResourceVersion == "" {
		return false
	}
	var same bool
	r.mem.with(srv.UID, func(m *serverMemory) {
		sts := m.applied["StatefulSet/"+workload.StatefulSetName(srv)]
		cm := m.applied["ConfigMap/"+ConfigName(srv, plan.desiredHash)]
		same = sts.resourceVersion == obs.sts.ResourceVersion && cm.resourceVersion == stamp.configVersion && sts.stopped != nil && *sts.stopped == stamp
	})
	return same
}

func (r *Reconciler) rememberStopped(srv *v1alpha1.MinecraftServer, stamp stoppedTemplate) {
	key := "StatefulSet/" + workload.StatefulSetName(srv)
	r.mem.with(srv.UID, func(m *serverMemory) {
		if sts, ok := m.applied[key]; ok {
			sts.stopped = &stamp
			m.applied[key] = sts
		}
	})
}

// digest identifies what an apply of obj sends, without the resourceVersion
// that only makes it conditional.
func digest(obj any) ([sha256.Size]byte, error) {
	if o, ok := obj.(metav1.Object); ok && o.GetResourceVersion() != "" {
		rv := o.GetResourceVersion()
		o.SetResourceVersion("")
		defer o.SetResourceVersion(rv)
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
		if err != nil || applied.resourceVersion == "" {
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
// same state last and resourceVersion is the one that apply answered.
func (r *Reconciler) applyRunState(ctx context.Context, srv *v1alpha1.MinecraftServer, replicas int32, annotations map[string]string, resourceVersion string) error {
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
	if resourceVersion != "" && r.lastApplied(srv, key, sum).resourceVersion == resourceVersion {
		return nil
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
	if resourceVersion != "" {
		u.SetResourceVersion(resourceVersion)
	}
	err = r.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(stateFieldOwner), client.ForceOwnership)
	r.recordApply(srv, key, sum, appliedObject{resourceVersion: u.GetResourceVersion()}, err)
	return err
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

func (r *Reconciler) reconcileSupporting(ctx context.Context, srv *v1alpha1.MinecraftServer, obs *observed) error {
	access, revision, err := r.accessConfigMap(ctx, srv)
	if err != nil {
		return err
	}
	var svc *corev1.Service
	render := renderStamp{inputs: networkSpec(srv, obs.class)}
	if obs.svc == nil || obs.svc.Spec.Type == corev1.ServiceTypeNodePort ||
		IsHeadless(obs.svc) != (resolve.ServiceExposure(obs.class) == nil) ||
		!r.alreadyRendered(srv, "Service/"+ServiceName(srv), obs.svc.ResourceVersion, render) {
		svc = Service(srv, obs.class, obs.svc, false)
	}
	if svc != nil && obs.svc != nil && IsHeadless(obs.svc) != IsHeadless(svc) {
		// The cluster IP is immutable: switching exposure recreates the
		// Service.
		if err := r.Delete(ctx, obs.svc, client.Preconditions{UID: &obs.svc.UID}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("replacing the Service: %w", err)
		}
		obs.svc = nil
	}
	if access != nil {
		rv, err := r.ensureVersion(ctx, srv, access)
		if err != nil {
			return fmt.Errorf("applying access ConfigMap: %w", err)
		}
		revision.resourceVersion = rv
		r.mem.with(srv.UID, func(m *serverMemory) { m.access = revision })
	}
	// The manager never caches Secrets. Apply the token every pass using
	// the typed request to avoid converting it through reflection.
	token := AgentTokenSecret(srv, r.Agents.Token(srv))
	owner := token.OwnerReferences[0]
	secret := coreapply.Secret(token.Name, token.Namespace).
		WithType(token.Type).
		WithOwnerReferences(&metaapply.OwnerReferenceApplyConfiguration{
			APIVersion: &owner.APIVersion, Kind: &owner.Kind, Name: &owner.Name, UID: &owner.UID,
			Controller: owner.Controller, BlockOwnerDeletion: owner.BlockOwnerDeletion,
		})
	secret.Data, secret.Labels = token.Data, token.Labels
	if err := r.Apply(ctx, secret, client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("applying %T: %w", token, err)
	}
	if err := r.ensurePolicies(ctx, srv, obs.class); err != nil {
		return fmt.Errorf("applying NetworkPolicy: %w", err)
	}
	if svc != nil {
		if svc.Spec.Type == corev1.ServiceTypeNodePort {
			// Kubernetes can assign ports that differ from the requested ones.
			err = r.ensureService(ctx, srv, svc, func() *corev1.Service { return Service(srv, obs.class, obs.svc, true) })
		} else {
			err = r.ensureRendered(ctx, srv, svc, render)
		}
		if err != nil {
			return fmt.Errorf("applying the Service: %w", err)
		}
	}
	obs.accessGeneration = revision.stamp
	return r.reconcilePortsService(ctx, srv, obs)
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
	if obs.portsSvc == nil {
		// A Service of that name the server does not own (another server's
		// own Service, named <server>-ports) is never taken over.
		other := &corev1.Service{}
		found, err := kube.Get(ctx, r.Client, client.ObjectKeyFromObject(svc), other)
		if err != nil {
			return err
		}
		if found {
			logf.FromContext(ctx).Info("the ports Service's name is taken", "service", svc.Name)
			return nil
		}
	}
	if err := r.ensureService(ctx, srv, svc, func() *corev1.Service { return PortsService(srv, obs.class, obs.portsSvc, true) }); err != nil {
		return fmt.Errorf("applying the ports Service: %w", err)
	}
	return nil
}

// ensureService applies svc, and when the API server refuses it as invalid
// while it asks for new node ports (one is taken, or outside the cluster's
// range), applies keepOnly instead: the cluster then allocates them, and
// later passes keep what it allocated.
func (r *Reconciler) ensureService(ctx context.Context, srv *v1alpha1.MinecraftServer, svc *corev1.Service, keepOnly func() *corev1.Service) error {
	err := r.ensure(ctx, srv, svc)
	if !apierrors.IsInvalid(err) {
		return err
	}
	fallback := keepOnly()
	if equality.Semantic.DeepEqual(fallback.Spec.Ports, svc.Spec.Ports) {
		return err
	}
	return r.ensure(ctx, srv, fallback)
}

// accessConfigMap returns nil and the previous stamp when both the desired
// server generation and the confirmed ConfigMap are unchanged. A lagging
// informer must never resurrect an access generation that was replaced.
func (r *Reconciler) accessConfigMap(ctx context.Context, srv *v1alpha1.MinecraftServer) (*corev1.ConfigMap, accessRevision, error) {
	key := types.NamespacedName{Namespace: srv.Namespace, Name: accessName(srv)}
	live := &corev1.ConfigMap{}
	found, err := kube.GetReadOnly(ctx, r.Client, key, live)
	if err != nil {
		return nil, accessRevision{}, err
	}
	var prev accessRevision
	var applied string
	r.mem.with(srv.UID, func(m *serverMemory) {
		prev = m.access
		applied = m.applied["ConfigMap/"+key.Name].resourceVersion
	})
	if !found || applied == "" || live.ResourceVersion != applied {
		// Do not decode an API response into informer-owned maps.
		live = &corev1.ConfigMap{}
		found, err = kube.Get(ctx, r.APIReader, key, live)
		if err != nil {
			return nil, accessRevision{}, err
		}
	} else if srv.Generation > 0 && srv.Generation == prev.serverGeneration && prev.resourceVersion == applied &&
		live.UID != "" && live.UID == prev.uid && live.DeletionTimestamp.IsZero() {
		return nil, prev, nil
	}
	rev := accessRevision{serverGeneration: srv.Generation}
	if found {
		rev.uid = live.UID
	} else {
		live = nil
	}
	cm, stamp, err := AccessConfigMap(srv, live)
	rev.stamp = stamp
	return cm, rev, err
}

// Network inputs are the two specs and the active edition. The controller's
// network options are fixed at startup. Remember versions, not policy objects.
type networkInputs struct {
	serverGeneration, classGeneration int64
	classUID                          types.UID
	bedrock                           bool
}

func networkSpec(srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass) networkInputs {
	return networkInputs{serverGeneration: srv.Generation, classGeneration: class.Generation, classUID: class.UID, bedrock: nativeBedrock(srv)}
}

func (in networkInputs) valid() bool {
	return in.serverGeneration > 0 && in.classGeneration > 0 && in.classUID != ""
}

// The server and class generations cover hostnames, ports and messages.
// Route state and the running template's proxy protocol can change independently.
type renderStamp struct {
	inputs               networkInputs
	version              string
	state                RouteState
	proxy                gatewayv1alpha1.ProxyProtocol
	drain, wake, reports bool
	interval             time.Duration
}

func (r *Reconciler) alreadyRendered(srv *v1alpha1.MinecraftServer, key, version string, stamp renderStamp) bool {
	if version == "" || !stamp.inputs.valid() {
		return false
	}
	stamp.version = version
	var same bool
	r.mem.with(srv.UID, func(m *serverMemory) {
		prev := m.applied[key].render
		same = prev != nil && *prev == stamp
	})
	return same
}

// Keep the stamp with its successful apply. Failures, stopped routes and
// node-port fallbacks replace or clear the entry through recordApply.
func (r *Reconciler) ensureRendered(ctx context.Context, srv *v1alpha1.MinecraftServer, obj client.Object, stamp renderStamp) error {
	rv, err := r.ensureVersion(ctx, srv, obj)
	if err != nil || rv == "" || !stamp.inputs.valid() {
		return err
	}
	stamp.version = rv
	key := obj.GetObjectKind().GroupVersionKind().Kind + "/" + obj.GetName()
	r.mem.with(srv.UID, func(m *serverMemory) {
		if a, ok := m.applied[key]; ok {
			a.render = &stamp
			m.applied[key] = a
		}
	})
	return nil
}

type policyRevision struct {
	inputs   networkInputs
	versions map[string]string
}

func (r *Reconciler) policiesCurrent(ctx context.Context, srv *v1alpha1.MinecraftServer, inputs networkInputs) bool {
	var prev policyRevision
	r.mem.with(srv.UID, func(m *serverMemory) { prev = m.policies })
	if !inputs.valid() || inputs != prev.inputs || len(prev.versions) == 0 {
		return false
	}
	var live networkingv1.NetworkPolicy
	for name, rv := range prev.versions {
		live = networkingv1.NetworkPolicy{}
		key := types.NamespacedName{Namespace: srv.Namespace, Name: name}
		if found, err := kube.GetReadOnly(ctx, r.Client, key, &live); err != nil || !found || rv == "" || live.ResourceVersion != rv {
			return false
		}
	}
	return true
}

func (r *Reconciler) ensurePolicies(ctx context.Context, srv *v1alpha1.MinecraftServer, class *v1alpha1.MinecraftServerClass) error {
	inputs := networkSpec(srv, class)
	if r.policiesCurrent(ctx, srv, inputs) {
		return nil
	}
	// A partial apply invalidates the old set even if the cache lags.
	r.mem.with(srv.UID, func(m *serverMemory) { m.policies = policyRevision{} })
	versions := make(map[string]string, 3)
	for _, policy := range []*networkingv1.NetworkPolicy{
		NetworkPolicy(srv, class, r.Network), JobNetworkPolicy(srv, r.Network), FilesNetworkPolicy(srv, r.Network),
	} {
		rv, err := r.ensureVersion(ctx, srv, policy)
		if err != nil {
			return err
		}
		versions[policy.Name] = rv
	}
	r.mem.with(srv.UID, func(m *serverMemory) { m.policies = policyRevision{inputs: inputs, versions: versions} })
	return nil
}

// applyJobPolicy applies the NetworkPolicy of the server's Jobs on the
// paths that hold the server for a restore and end before
// reconcileSupporting: the restore's Job must never run without it.
func (r *Reconciler) applyJobPolicy(ctx context.Context, srv *v1alpha1.MinecraftServer, restore string) error {
	np := JobNetworkPolicy(srv, r.Network)
	if restore != "" {
		// The informer may still show the normal policy after this write.
		r.mem.with(srv.UID, func(m *serverMemory) { m.policies = policyRevision{} })
		np.Annotations = map[string]string{queue.AnnotationRestoreHold: restore}
	}
	if err := r.ensure(ctx, srv, np); err != nil {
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
	stamp := renderStamp{
		inputs: networkSpec(srv, obs.class), proxy: gatewayv1alpha1.ProxyProtocol(target.Server.ProxyProtocol),
		state: opts.State, drain: opts.Drain, wake: opts.WakeOnJoin,
	}
	if opts.ActivityInterval != nil {
		stamp.reports, stamp.interval = true, opts.ActivityInterval.Duration
	}
	if obs.route != nil {
		opts.ResourceVersion = obs.route.ResourceVersion
		if r.alreadyRendered(srv, "MinecraftRoute/"+RouteName(srv), opts.ResourceVersion, stamp) {
			return nil
		}
	}
	opts.HoldTimeout = holdTimeout(obs.class)
	return r.ensureRendered(ctx, srv, Route(srv, obs.class, hostnames, stamp.proxy, opts), stamp)
}

func (r *Reconciler) collectConfigMaps(ctx context.Context, srv *v1alpha1.MinecraftServer, current, desired string, pod *corev1.Pod) error {
	var list corev1.ConfigMapList
	if err := r.List(ctx, &list, client.InNamespace(srv.Namespace),
		kube.MatchingField(workload.ServerUIDIndex, string(srv.UID)), client.UnsafeDisableDeepCopy); err != nil {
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

func (r *Reconciler) selectionStamp(uid types.UID, obs *observed, target *resolve.Applied) string {
	rev := obs.configRevision
	// A replacement template may differ from the one just observed. Only
	// reuse a stamp for the configuration actually read and verified.
	reusable := target == obs.applied && rev.uid != "" && rev.resourceVersion != ""
	if reusable {
		var prev configSelection
		r.mem.with(uid, func(m *serverMemory) { prev = m.selection })
		if prev.revision == rev {
			return prev.stamp
		}
	}
	stamp := (workload.Selection{Runtime: resolve.RuntimeStatus(target.Runtime), ContentSHA256: resolve.ContentSHA256(target.Server)}).Encode()
	if reusable {
		r.mem.with(uid, func(m *serverMemory) { m.selection = configSelection{revision: rev, stamp: stamp} })
	}
	return stamp
}

// trackWorld records on the PVC, once the server accepted players, which
// runtime saved the world. The PVC is the authority; status mirrors it.
func (r *Reconciler) trackWorld(ctx context.Context, uid types.UID, obs *observed, target *resolve.Applied, targetHash string) error {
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
	stamp := r.selectionStamp(uid, obs, target)
	if obs.world != nil && *obs.world == world && obs.dataInitialized != nil && obs.pvc.Annotations[workload.AnnotationSelection] == stamp && obs.pvc.Annotations[workload.AnnotationPreparedSelection] == "" {
		return nil
	}
	obs.pvc = obs.pvc.DeepCopy()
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
	ref := catalog.Spec.ImagePullSecretRef
	var src corev1.Secret
	found, err := kube.Get(ctx, r.APIReader, types.NamespacedName{Namespace: r.OperatorNamespace, Name: string(ref.Name)}, &src)
	if err != nil {
		return "", err
	}
	if !found {
		logf.FromContext(ctx).Info("the catalog's image pull secret does not exist", "catalog", catalog.Name, "secret", ref.Name)
		return "", nil
	}
	name := sandbox.PullSecretName(catalog)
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
}

// ensureCABundle copies the operator's CA bundle into the server's
// namespace, like ensurePullSecret.
func (r *Reconciler) ensureCABundle(ctx context.Context, srv *v1alpha1.MinecraftServer) (string, error) {
	if r.CABundle == "" {
		return "", nil
	}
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
}

const filesPodIdle = 10 * time.Minute

// reapFilesPod deletes the files Pod once it was idle for filesPodIdle, or
// at once when the volume is needed, and otherwise says when to look again.
// The files Pod is gone only once it no longer exists: a terminating one
// still mounts the volume.
func (r *Reconciler) reapFilesPod(ctx context.Context, srv *v1alpha1.MinecraftServer, volumeNeeded bool) (after time.Duration, gone bool, err error) {
	pod := &corev1.Pod{}
	if found, err := kube.GetReadOnly(ctx, r.Client, types.NamespacedName{Namespace: srv.Namespace, Name: workload.FilesPodName(srv)}, pod); err != nil || !found {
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

// beforeUpdateKey names the backup that gates one update of srv. An update
// leaves the template applied at appliedGeneration for desiredHash, so a
// recreated server, and a later update to the same configuration (after a
// restore brought back an older world, say), each take their own backup.
func beforeUpdateKey(srv *v1alpha1.MinecraftServer, appliedGeneration int64, desiredHash string) types.NamespacedName {
	attempt := sha256.Sum256([]byte(string(srv.UID) + "/" + strconv.FormatInt(appliedGeneration, 10) + "/" + desiredHash))
	return types.NamespacedName{Namespace: srv.Namespace, Name: srv.Name + "-update-" + hex.EncodeToString(attempt[:5])}
}

// beforeUpdatePhase returns the phase of the backup at key that gates an
// update of srv, creating it. A create the API server refuses counts as a
// failed backup, and refused says why.
func (r *Reconciler) beforeUpdatePhase(ctx context.Context, srv *v1alpha1.MinecraftServer, key types.NamespacedName) (
	phase v1alpha1.OperationPhase, refused string, err error) {
	b := &v1alpha1.MinecraftBackup{}
	found, err := kube.Get(ctx, r.Client, key, b)
	if err != nil {
		return "", "", err
	}
	if !found {
		b = &v1alpha1.MinecraftBackup{
			Name: key.Name, Namespace: key.Namespace,
			Labels: workload.Selector(srv),
			Spec: v1alpha1.MinecraftBackupSpec{ServerName: v1alpha1.ServerName(srv.Name), ServerUID: v1alpha1.UID(srv.UID),
				Trigger: v1alpha1.BackupBeforeUpdate},
		}
		if err := r.Create(ctx, b); kube.Refused(err) {
			return v1alpha1.OperationFailed, err.Error(), nil
		} else if err != nil {
			return "", "", err
		}
		return "", "", nil
	}
	if string(b.Spec.ServerUID) != string(srv.UID) || b.Spec.Trigger != v1alpha1.BackupBeforeUpdate {
		// Another backup took the name: this update cannot be gated.
		return v1alpha1.OperationFailed, "", nil
	}
	return b.Status.Phase, "", nil
}

// cancelSupersededUpdateBackups deletes the server's BeforeUpdate backups
// other than gate that have not started: their update was reverted or
// replaced, and they would wait at the head of the queue for a stop that may
// never come. A running one finishes, its capture holding the server stopped.
func (r *Reconciler) cancelSupersededUpdateBackups(ctx context.Context, srv *v1alpha1.MinecraftServer,
	backups []v1alpha1.MinecraftBackup, gate string) error {
	for i := range backups {
		b := &backups[i]
		if b.Name == gate || b.Spec.Trigger != v1alpha1.BackupBeforeUpdate || !strings.HasPrefix(b.Name, srv.Name+"-update-") ||
			!b.DeletionTimestamp.IsZero() || (b.Status.Phase != "" && b.Status.Phase != v1alpha1.OperationPending) {
			continue
		}
		// The resourceVersion keeps a backup that started meanwhile.
		if err := r.Delete(ctx, b, client.Preconditions{UID: &b.UID, ResourceVersion: &b.ResourceVersion}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("cancelling the superseded update backup %s: %w", b.Name, err)
		}
	}
	return nil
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
