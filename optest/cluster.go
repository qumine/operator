package optest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/sandbox"
)

// Network is the server controller's network options in the scenarios.
var Network = sandbox.NetworkOptions{
	OperatorNamespace: OperatorNamespace, OperatorPodLabels: map[string]string{"app.kubernetes.io/name": "qumine-operator"},
	DNSNamespace: "kube-system", DNSPodLabels: map[string]string{"k8s-app": "kube-dns"},
	EgressDenyCIDRs: sandbox.DefaultEgressDenyCIDRs,
}

// Cluster is a fake API server and the reconcilers that a test drives on
// it pass by pass, instead of a manager; the test plays the kubelet and the
// StatefulSet and Job controllers. Like an API server it sets UIDs,
// generations, creation times and a Job's selector.
type Cluster struct {
	client.Client
	t      *testing.T
	writes int
	runs   []run
	// annotations are those each manager applied to a StatefulSet's run
	// state, by manager, namespace and name.
	annotations map[string][]string
}

type run struct {
	kind client.ObjectList
	r    reconcile.Reconciler
}

// maxRounds bounds Settle: passes that keep writing never settle.
const maxRounds = 50

// NewCluster holds the namespaces and the backup location "default" the
// scenarios share, then objs.
func NewCluster(t *testing.T, indexes []kube.Index, objs ...client.Object) *Cluster {
	t.Helper()
	c := &Cluster{t: t, annotations: map[string][]string{}}
	c.Client = Builder(indexes).WithStatusSubresource(&gatewayv1alpha1.MinecraftRoute{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				created(obj)
				return c.write(ctx, cl, obj, func() error { return cl.Create(ctx, obj, opts...) })
			},
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if err := nextGeneration(ctx, cl, obj); err != nil {
					return err
				}
				return c.write(ctx, cl, obj, func() error { return cl.Update(ctx, obj, opts...) })
			},
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				return c.write(ctx, cl, obj, func() error { return cl.Patch(ctx, obj, patch, opts...) })
			},
			Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				raw, err := json.Marshal(obj)
				if err != nil {
					return err
				}
				u := &unstructured.Unstructured{}
				if err := u.UnmarshalJSON(raw); err != nil {
					return err
				}
				do := func() error { return cl.Apply(ctx, obj, opts...) }
				switch u.GroupVersionKind() {
				case networkingv1.SchemeGroupVersion.WithKind("NetworkPolicy"):
					do = func() error { return applyNetworkPolicy(ctx, cl, obj, u) }
				case appsv1.SchemeGroupVersion.WithKind("StatefulSet"):
					if _, full, _ := unstructured.NestedMap(u.Object, "spec", "template"); !full {
						ao := &client.ApplyOptions{}
						ao.ApplyOptions(opts)
						do = func() error { return c.applyRunState(ctx, cl, obj, u, ao.FieldManager) }
					}
				}
				return c.write(ctx, cl, u, func() error { return stamped(ctx, cl, obj, u, do) })
			},
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				return c.write(ctx, cl, obj, func() error { return cl.Delete(ctx, obj, opts...) })
			},
			SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				return c.write(ctx, cl, obj, func() error { return cl.SubResource(sub).Update(ctx, obj, opts...) })
			},
		}).Build()
	base := []client.Object{
		&corev1.Namespace{Name: OperatorNamespace},
		&corev1.Namespace{Name: "games"},
		&v1alpha1.MinecraftBackupLocation{Name: "default",
			Spec: v1alpha1.MinecraftBackupLocationSpec{Method: v1alpha1.BackupObjectStore, ObjectStore: &v1alpha1.ObjectStoreLocation{
				Bucket: "backups", CredentialsSecretRef: v1alpha1.OperatorSecretReference{Name: "backup-credentials"}}}},
	}
	for _, o := range append(base, objs...) {
		c.MustCreate(o)
	}
	return c
}

// write counts a write that changed obj. The fake moves the
// resourceVersion of every write, also of one that changed nothing, which
// an API server answers with the object as it was.
func (c *Cluster) write(ctx context.Context, cl client.Client, obj client.Object, do func() error) error {
	before, err := stored(ctx, cl, obj)
	if err != nil {
		return err
	}
	if err := do(); err != nil {
		return err
	}
	after, err := stored(ctx, cl, obj)
	if err != nil {
		return err
	}
	if !bytes.Equal(before, after) {
		c.writes++
	}
	return nil
}

// stored is the API's copy of obj without the fields every write moves, nil
// when there is none.
func stored(ctx context.Context, cl client.Client, obj client.Object) ([]byte, error) {
	gvk, err := apiutil.GVKForObject(obj, cl.Scheme())
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), u); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	unstructured.RemoveNestedField(u.Object, "metadata", "resourceVersion")
	unstructured.RemoveNestedField(u.Object, "metadata", "managedFields")
	return u.MarshalJSON()
}

// applyNetworkPolicy applies u, which the fake cannot. The operator is a
// NetworkPolicy's only manager, so an apply replaces what it holds.
func applyNetworkPolicy(ctx context.Context, cl client.Client, obj runtime.ApplyConfiguration, u *unstructured.Unstructured) error {
	np := &networkingv1.NetworkPolicy{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, np); err != nil {
		return err
	}
	cur := &networkingv1.NetworkPolicy{}
	err := cl.Get(ctx, client.ObjectKeyFromObject(np), cur)
	switch {
	case apierrors.IsNotFound(err):
		created(np)
		cur, err = np, cl.Create(ctx, np)
	case err == nil && (np.UID != "" && np.UID != cur.UID || np.ResourceVersion != "" && np.ResourceVersion != cur.ResourceVersion):
		return apierrors.NewConflict(networkingv1.Resource("networkpolicies"), np.Name, errors.New("it is another one, or changed meanwhile"))
	case err == nil:
		cur.Labels, cur.Annotations, cur.OwnerReferences, cur.Spec = np.Labels, np.Annotations, np.OwnerReferences, np.Spec
		err = cl.Update(ctx, cur)
	}
	if err != nil {
		return err
	}
	answered(obj, cur)
	return nil
}

// applyRunState applies u, a StatefulSet's replicas and annotations alone.
// The fake decodes an apply into the typed object, so it would clear the
// template another manager applied. Like an API server, this drops the
// annotations manager applied before and leaves out now.
func (c *Cluster) applyRunState(ctx context.Context, cl client.Client, obj runtime.ApplyConfiguration, u *unstructured.Unstructured, manager string) error {
	key := manager + "/" + u.GetNamespace() + "/" + u.GetName()
	annotations := map[string]any{}
	for _, k := range c.annotations[key] {
		annotations[k] = nil
	}
	for k, v := range u.GetAnnotations() {
		annotations[k] = v
	}
	metadata := map[string]any{"annotations": annotations}
	if rv := u.GetResourceVersion(); rv != "" {
		metadata["resourceVersion"] = rv
	}
	raw, err := json.Marshal(map[string]any{"metadata": metadata, "spec": u.Object["spec"]})
	if err != nil {
		return err
	}
	sts := &appsv1.StatefulSet{Namespace: u.GetNamespace(), Name: u.GetName()}
	if err := cl.Patch(ctx, sts, client.RawPatch(types.MergePatchType, raw)); err != nil {
		return err
	}
	c.annotations[key] = slices.Collect(maps.Keys(u.GetAnnotations()))
	answered(obj, sts)
	return nil
}

// stamped runs apply, an apply of u, and sets what an API server sets on an
// object the apply creates, or whose spec it changes.
func stamped(ctx context.Context, cl client.Client, obj runtime.ApplyConfiguration, u *unstructured.Unstructured, apply func() error) error {
	get := func() (*unstructured.Unstructured, error) {
		cur := &unstructured.Unstructured{}
		cur.SetGroupVersionKind(u.GroupVersionKind())
		if err := cl.Get(ctx, client.ObjectKeyFromObject(u), cur); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		return cur, nil
	}
	before, err := get()
	if err != nil {
		return err
	}
	if err := apply(); err != nil {
		return err
	}
	after, err := get()
	if err != nil || after == nil {
		return err
	}
	switch {
	case before == nil && after.GetUID() == "":
		created(after)
	case before != nil && !equality.Semantic.DeepEqual(before.Object["spec"], after.Object["spec"]):
		after.SetGeneration(before.GetGeneration() + 1)
	default:
		return nil
	}
	if err := cl.Update(ctx, after); err != nil {
		return err
	}
	answered(obj, after)
	return nil
}

// answered writes the resourceVersion an apply was answered with into
// obj, as the client does.
func answered(obj runtime.ApplyConfiguration, now client.Object) {
	if o, ok := obj.(interface {
		SetResourceVersion(string)
		SetUID(types.UID)
		SetGeneration(int64)
	}); ok {
		o.SetResourceVersion(now.GetResourceVersion())
		o.SetUID(now.GetUID())
		o.SetGeneration(now.GetGeneration())
	}
}

// created sets what the API server sets on a new object.
func created(obj client.Object) {
	if obj.GetUID() == "" {
		obj.SetUID(uuid.NewUUID())
	}
	obj.SetGeneration(1)
	obj.SetCreationTimestamp(metav1.Now())
	if job, ok := obj.(*batchv1.Job); ok && job.Spec.Selector == nil {
		selector := map[string]string{batchv1.ControllerUidLabel: string(job.UID)}
		job.Spec.Selector = &metav1.LabelSelector{MatchLabels: selector}
		labels := map[string]string{batchv1.JobNameLabel: job.Name}
		maps.Copy(labels, job.Spec.Template.Labels)
		maps.Copy(labels, selector)
		job.Spec.Template.Labels = labels
	}
}

// nextGeneration counts an update of obj's spec, as the API server does.
func nextGeneration(ctx context.Context, c client.Client, obj client.Object) error {
	cur := obj.DeepCopyObject().(client.Object)
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), cur); err != nil {
		return client.IgnoreNotFound(err)
	}
	spec := func(o client.Object) any {
		u, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
		return u["spec"]
	}
	gen := cur.GetGeneration()
	if !equality.Semantic.DeepEqual(spec(cur), spec(obj)) {
		gen++
	}
	obj.SetGeneration(gen)
	return nil
}

// Run makes Settle pass r over every object of list's kind.
func (c *Cluster) Run(list client.ObjectList, r reconcile.Reconciler) {
	c.runs = append(c.runs, run{kind: list, r: r})
}

// Settle passes every reconciler over every object of its kind, round
// after round, until a round writes nothing: what a manager does, one pass
// at a time.
func (c *Cluster) Settle() {
	c.t.Helper()
	ctx := c.t.Context()
	for range maxRounds {
		before := c.writes
		for _, run := range c.runs {
			list := run.kind.DeepCopyObject().(client.ObjectList)
			if err := c.List(ctx, list); err != nil {
				c.t.Fatal(err)
			}
			items, err := meta.ExtractList(list)
			if err != nil {
				c.t.Fatal(err)
			}
			for _, o := range items {
				key := client.ObjectKeyFromObject(o.(client.Object))
				if _, err := run.r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
					c.t.Fatalf("reconciling %T %s: %v", o, key, err)
				}
			}
		}
		if c.writes == before {
			return
		}
	}
	c.t.Fatalf("the reconcilers still write after %d rounds", maxRounds)
}

func (c *Cluster) MustCreate(obj client.Object) {
	c.t.Helper()
	if err := c.Create(c.t.Context(), obj); err != nil {
		c.t.Fatalf("creating %T %s: %v", obj, obj.GetName(), err)
	}
}

func (c *Cluster) MustDelete(obj client.Object, opts ...client.DeleteOption) {
	c.t.Helper()
	if err := c.Delete(c.t.Context(), obj, opts...); err != nil {
		c.t.Fatalf("deleting %T %s: %v", obj, obj.GetName(), err)
	}
}

func (c *Cluster) Read(obj client.Object) {
	c.t.Helper()
	if err := c.Get(c.t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
		c.t.Fatal(err)
	}
}

// Edit re-reads obj, applies f and writes it back, as a user does.
func Edit[T client.Object](c *Cluster, obj T, f func(T)) {
	c.t.Helper()
	c.Read(obj)
	f(obj)
	if err := c.Update(c.t.Context(), obj); err != nil {
		c.t.Fatalf("updating %s: %v", obj.GetName(), err)
	}
}

// Exists reports whether an object of obj's kind is at key.
func (c *Cluster) Exists(key types.NamespacedName, obj client.Object) bool {
	c.t.Helper()
	found, err := kube.Get(c.t.Context(), c, key, obj)
	if err != nil {
		c.t.Fatal(err)
	}
	return found
}

// Gone reports whether the object at key is deleted or being deleted.
func (c *Cluster) Gone(key types.NamespacedName, obj client.Object) bool {
	c.t.Helper()
	return !c.Exists(key, obj) || obj.GetDeletionTimestamp() != nil
}

func (c *Cluster) Server(name string) *v1alpha1.MinecraftServer {
	c.t.Helper()
	s := &v1alpha1.MinecraftServer{Namespace: "games", Name: name}
	c.Read(s)
	return s
}

func (c *Cluster) Backup(k types.NamespacedName) *v1alpha1.MinecraftBackup {
	c.t.Helper()
	return GetBackupFrom(c.t, c, k)
}

func (c *Cluster) StatefulSet(name string) *appsv1.StatefulSet {
	c.t.Helper()
	sts := &appsv1.StatefulSet{Namespace: "games", Name: name}
	c.Read(sts)
	return sts
}

// Fixtures installs the catalog and server class before reconciliation.
func (c *Cluster) Fixtures(name string, withBackups bool) {
	c.t.Helper()
	catalog, class := FixtureObjects(name, withBackups)
	c.MustCreate(catalog)
	c.MustCreate(class)
}

// FixtureObjects gives fake and API-server scenarios the same game versions,
// gateway exposure and optional backup location.
func FixtureObjects(name string, withBackups bool) (*v1alpha1.MinecraftRuntimeCatalog, *v1alpha1.MinecraftServerClass) {
	catalog := &v1alpha1.MinecraftRuntimeCatalog{
		Name: name,
		Spec: v1alpha1.MinecraftRuntimeCatalogSpec{Images: []v1alpha1.RuntimeImage{
			{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: PaperImage, DataVersion: 4189},
			{Type: v1alpha1.SoftwarePaper, Version: "1.21.1", Image: OlderPaper, DataVersion: 3955},
			{Type: v1alpha1.SoftwareFolia, Version: "1.21.4", Image: FoliaImage, DataVersion: 4189},
		}},
	}
	class := &v1alpha1.MinecraftServerClass{
		Name: name,
		Spec: v1alpha1.MinecraftServerClassSpec{
			CatalogName: v1alpha1.ObjectName(name),
			Exposure: &v1alpha1.Exposure{Gateway: &v1alpha1.ExposureGateway{ParentRef: gwapiv1.ParentReference{
				Name: "minecraft", Namespace: new(gwapiv1.Namespace(OperatorNamespace)), SectionName: new(gwapiv1.SectionName("java")),
			}}},
		},
	}
	if withBackups {
		class.Spec.Backups = &v1alpha1.ClassBackups{LocationName: "default"}
	}
	return catalog, class
}

// StartPod simulates a successful start of the current server template.
func (c *Cluster) StartPod(name string) *corev1.Pod {
	c.t.Helper()
	pod, err := StartServerPod(c.t.Context(), c, c.StatefulSet(name), true)
	if err != nil {
		c.t.Fatal(err)
	}
	return pod
}

// StartServerPod simulates the StatefulSet controller and kubelet. A running
// container may still be generating its world before it accepts players.
func StartServerPod(ctx context.Context, c client.Client, sts *appsv1.StatefulSet, ready bool) (*corev1.Pod, error) {
	pod := &corev1.Pod{
		Name: sts.Name + "-0", Namespace: sts.Namespace,
		Labels: sts.Spec.Template.Labels, Annotations: sts.Spec.Template.Annotations,
		Spec: *sts.Spec.Template.Spec.DeepCopy(),
	}
	if err := c.Create(ctx, pod); err != nil {
		return nil, fmt.Errorf("creating Pod %s: %w", pod.Name, err)
	}
	condition := corev1.ConditionTrue
	if !ready {
		condition = corev1.ConditionFalse
	}
	now := metav1.Now()
	pod.Status = corev1.PodStatus{
		Phase:      corev1.PodRunning,
		PodIP:      "10.0.0.10",
		PodIPs:     []corev1.PodIP{{IP: "10.0.0.10"}},
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: condition, LastTransitionTime: now}},
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: "server", Image: pod.Spec.Containers[0].Image, Ready: ready,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: now}},
		}},
	}
	if err := c.Status().Update(ctx, pod); err != nil {
		return nil, fmt.Errorf("reporting the Pod's readiness: %w", err)
	}
	return pod, nil
}

// StopPodWhenScaledDown deletes the server's Pod, once the StatefulSet asks
// for no replica, as the StatefulSet controller would.
func (c *Cluster) StopPodWhenScaledDown(name string) {
	c.t.Helper()
	if sts := c.StatefulSet(name); *sts.Spec.Replicas != 0 {
		c.t.Fatalf("the server is not scaled down: replicas = %d", *sts.Spec.Replicas)
	}
	err := c.Delete(c.t.Context(), &corev1.Pod{Namespace: "games", Name: name + "-0"}, client.GracePeriodSeconds(0))
	if client.IgnoreNotFound(err) != nil {
		c.t.Fatal(err)
	}
}

// RunningServer provisions a server and plays its Pod running.
func (c *Cluster) RunningServer(name, class string, mutate func(*v1alpha1.MinecraftServer)) *v1alpha1.MinecraftServer {
	c.t.Helper()
	srv := NewServer(name, class)
	if mutate != nil {
		mutate(srv)
	}
	c.MustCreate(srv)
	c.Settle()
	c.StartPod(name)
	c.Settle()
	if s := c.Server(name); s.Status.Phase != v1alpha1.ServerRunning || s.Status.DataInitializedTime == nil {
		c.t.Fatalf("the server does not run: phase %s", s.Status.Phase)
	}
	return c.Server(name)
}

// RunJob requires the controller to have created the Job already.
func (c *Cluster) RunJob(ns, name string, succeed bool, result any) {
	c.t.Helper()
	job := &batchv1.Job{Namespace: ns, Name: name}
	if !c.Exists(client.ObjectKeyFromObject(job), job) {
		c.t.Fatalf("Job %s/%s does not exist", ns, name)
	}
	if err := ReportJobResult(c.t.Context(), c, job, succeed, result); err != nil {
		c.t.Fatal(err)
	}
}

// ReportJobResult simulates the kubelet and Job controller. Write the Pod's
// termination message before the terminal Job condition becomes visible.
func ReportJobResult(ctx context.Context, c client.Client, job *batchv1.Job, succeed bool, result any) error {
	msg, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encoding the Job result: %w", err)
	}
	pod := &corev1.Pod{
		Name: job.Name + "-pod", Namespace: job.Namespace, Labels: job.Spec.Template.Labels,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
		Spec:            *job.Spec.Template.Spec.DeepCopy(),
	}
	if err := c.Create(ctx, pod); err != nil {
		return fmt.Errorf("creating Job Pod %s: %w", pod.Name, err)
	}
	exit := int32(0)
	pod.Status.Phase = corev1.PodSucceeded
	if !succeed {
		exit = 1
		pod.Status.Phase = corev1.PodFailed
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: job.Spec.Template.Spec.Containers[0].Name, Image: "x",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit, Message: string(msg)}}}}
	if err := c.Status().Update(ctx, pod); err != nil {
		return fmt.Errorf("reporting the Job Pod: %w", err)
	}
	now := metav1.Now()
	job.Status.StartTime = &now
	if succeed {
		job.Status.CompletionTime = &now
		job.Status.Succeeded = 1
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
	} else {
		job.Status.Failed = 1
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
	}
	if err := c.Status().Update(ctx, job); err != nil {
		return fmt.Errorf("finishing Job %s: %w", job.Name, err)
	}
	return nil
}

// ExpectCondition checks that s holds condition typ for its generation.
func ExpectCondition(s *v1alpha1.MinecraftServer, typ string, status metav1.ConditionStatus, reason string) error {
	c := Condition(s, typ)
	if c.Status != status || c.Reason != reason || c.ObservedGeneration != s.Generation {
		return fmt.Errorf("%s = %s/%s at generation %d, want %s/%s at %d (%s)", typ, c.Status, c.Reason, c.ObservedGeneration, status, reason, s.Generation, c.Message)
	}
	return nil
}

// PassCheck completes the candidate's volume-free check before a scenario
// advances to the backup or restore gate.
func (c *Cluster) PassCheck(srv *v1alpha1.MinecraftServer) {
	c.t.Helper()
	c.Settle()
	var jobs batchv1.JobList
	if err := c.List(c.t.Context(), &jobs, client.InNamespace(srv.Namespace)); err != nil {
		c.t.Fatal(err)
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		if !metav1.IsControlledBy(j, srv) || len(j.Status.Conditions) > 0 || j.Spec.Template.Spec.Containers[0].Args[0] != "check" {
			continue
		}
		c.RunJob(j.Namespace, j.Name, true, agentv1.JobResult{Phase: agentv1.PhaseSucceeded})
		c.Settle()
		return
	}
	c.t.Fatalf("no pending content check for %s", srv.Name)
}
