// Package server reconciles MinecraftServers: it renders and runs a server's
// objects, sleeps and wakes it, applies updates, takes its scheduled,
// before-update and final backups, and reports its status.
package server

import (
	"context"
	"errors"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentv1 "github.com/qumine/operator/api/agent/v1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/workload"
)

const (
	fieldOwner = "qumine-operator"
	// Finalizer keeps a server until its final backup is verified and
	// its volume is deleted.
	Finalizer = "qumine.io/server"
)

type Reconciler struct {
	client.Client
	// APIReader reads the API server directly: objects the manager does not
	// cache, such as Secrets, and state the cache may not show yet.
	APIReader         client.Reader
	Network           sandbox.NetworkOptions
	OperatorNamespace string
	CABundle          string
	DownloadProxy     string
	DownloadMirrors   map[string]string
	Agents            *agent.Keyring
	AgentClient       agentClient
	Events            events.EventRecorder
	mem               memory
	copies            copies
	// poller polls agents once SetupWithManager made it.
	poller         *poller
	DisableGateway bool
	// Workers is how many servers are reconciled at once, DefaultWorkers
	// when it is 0.
	Workers int
	// gatewayProblem is why routes are unavailable, discovered once at
	// startup. While it is set, no route is read or watched.
	gatewayProblem string
}

type agentClient interface {
	Status(ctx context.Context, ep agent.Endpoint) (agentv1.Status, error)
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	res, err := r.reconcile(ctx, req)
	if err == nil && !r.oneByOne() {
		// The queue would keep a request's priority for every later pass. Only
		// one that failed is still what someone waits for.
		res.Priority = new(0)
	}
	return kube.RequeueOnConflict(res, err)
}

func (r *Reconciler) reconcile(ctx context.Context, req reconcile.Request) (res ctrl.Result, err error) {
	var srv v1alpha1.MinecraftServer
	if err := r.Get(ctx, req.NamespacedName, &srv); err != nil {
		if apierrors.IsNotFound(err) {
			r.pollAgent(ctx, req.NamespacedName, nil, nil)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !srv.DeletionTimestamp.IsZero() {
		r.pollAgent(ctx, req.NamespacedName, nil, nil)
		return r.finalize(ctx, &srv)
	}
	if r.behindOwnStatus(&srv) {
		// The conflict it would end in, so a request is still one next time.
		return ctrl.Result{}, apierrors.NewConflict(v1alpha1.SchemeGroupVersion.WithResource("minecraftservers").GroupResource(), srv.Name, errStaleServer)
	}
	if err := kube.SetFinalizer(ctx, r.Client, &srv, Finalizer, true); err != nil {
		return ctrl.Result{}, err
	}

	obs, err := r.observe(ctx, &srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	r.pollAgent(ctx, req.NamespacedName, &srv, obs.pod)
	if obs.staleTemplate {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	// Revocation takes precedence over a replacement check or recovery.
	// A running Pod retains its mounts until it terminates.
	revoked := obs.sts != nil && revokedImport(obs.sts.Spec.Template.Spec.Volumes, obs.class)
	if revoked && ptr.Deref(obs.sts.Spec.Replicas, 0) > 0 {
		if err := r.scaleToZero(ctx, obs.sts); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	input, err := r.resolveInput(ctx, &srv, obs)
	if err != nil {
		return ctrl.Result{}, err
	}
	spec := resolve.Compute(input)
	st := newStatusBuilder(&srv, obs, time.Now())

	backups, err := queue.ServerBackups(ctx, r.Client, &srv)
	if err != nil {
		return ctrl.Result{}, err
	}
	ops, err := queue.Pending(ctx, r.Client, &srv, backups)
	if err != nil {
		return ctrl.Result{}, err
	}
	if obs.class == nil || !r.classUsesCache(obs.class) {
		// However this pass ends: a recovery, a restore or a block can hold the
		// server for long. A failure is tried again and stops nothing.
		closing := r.closeCache(ctx, &srv)
		defer func() { err = errors.Join(closing, err) }()
	}
	// An ordinary restore can also interrupt a pending content check.
	restoring := queue.ActiveRestore(ops)
	if restoring != nil || srv.Status.Recovery != nil && srv.Status.Recovery.Phase == v1alpha1.OperationPending {
		if err := r.cancelChecks(ctx, &srv, func(j *batchv1.Job) bool { return revokedImport(j.Spec.Template.Spec.Volumes, obs.class) }); err != nil {
			return ctrl.Result{}, err
		}
	}
	// A blocked server is held too: the restore waits for its hold.
	if restoring != nil {
		if req := srv.Spec.Recovery; req != nil && string(req.Name) == restoring.Name {
			st.next.Recovery = recoveryStatus(req, v1alpha1.OperationRunning, "Restoring the world and its saved software.", srv.Status.Recovery)
		}
		return r.holdForRestore(ctx, &srv, obs, spec, st, restoring)
	}
	if r.poller != nil {
		r.poller.release(req.NamespacedName)
	}
	if obs.pvc != nil {
		// Whatever this pass ends with: the volume can be backed up and its
		// files opened, which wait for these policies.
		policies := errors.Join(r.applyJobPolicy(ctx, &srv, ""), r.ensurePolicy(ctx, &srv, FilesNetworkPolicy(&srv, r.Network)))
		defer func() { err = errors.Join(policies, err) }()
	}
	if req := srv.Spec.Recovery; req != nil && !recoveryComplete(req, srv.Status.Recovery) {
		return r.recoverSelection(ctx, &srv, obs, st, input)
	}

	captureHeld := queue.CaptureRunning(ops, v1alpha1.BackupCapturedByOperator)
	bootstrapping := obs.dataInitialized == nil && srv.Spec.Bootstrap != nil && srv.Spec.Bootstrap.Backup != nil
	// Starting and cancelling must use the same decision, including when
	// only the import source changed after a restore.
	var plan updatePlan
	if spec.Desired != nil {
		plan = planUpdate(&srv, obs, spec.Desired, time.Now())
	}
	// Reverting an edit can leave no replacement Job to cancel the previous one.
	if c := meta.FindStatusCondition(srv.Status.Conditions, v1alpha1.ServerConditionUpdatePending); c != nil && c.Reason == v1alpha1.ServerReasonCheckingContent && !plan.unchecked {
		if err := r.cancelChecks(ctx, &srv, func(*batchv1.Job) bool { return true }); err != nil {
			return ctrl.Result{}, err
		}
	}
	if spec.Blocked != nil || bootstrapping {
		// These paths skip the files Pod reaper but still publish status.
		gone, err := workload.FilesPodGone(ctx, r.Client, &srv)
		if err != nil {
			return ctrl.Result{}, err
		}
		st.volumeHeld(captureHeld, !gone)
	}
	if spec.Blocked != nil {
		return ctrl.Result{}, r.block(ctx, &srv, obs, spec, st, revoked)
	}
	if bootstrapping && spec.RuntimeRequest == "" {
		return r.bootstrap(ctx, &srv, spec, st)
	}

	// The cache may not show our own last write yet. Acting on an older
	// spec than the one already applied could flip the template back.
	if obs.appliedGeneration > srv.Generation {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return r.converge(ctx, &pass{
		srv: &srv, obs: obs, spec: spec, st: st, plan: plan, backups: backups,
		captureHeld:    captureHeld,
		agentCapturing: queue.CaptureRunning(ops, v1alpha1.BackupCapturedByAgent),
		bootstrapping:  bootstrapping,
	})
}

// resolveInput copies the pull secret and CA bundle the server's Pod needs
// into its namespace, and collects what its configuration is resolved from.
func (r *Reconciler) resolveInput(ctx context.Context, srv *v1alpha1.MinecraftServer, obs *observed) (resolve.Input, error) {
	pullSecret := ""
	if obs.catalog != nil && obs.catalog.Spec.ImagePullSecretRef != nil {
		var err error
		if pullSecret, err = r.ensurePullSecret(ctx, srv, obs.catalog); err != nil {
			return resolve.Input{}, err
		}
	}
	caBundle, err := r.ensureCABundle(ctx, srv)
	if err != nil {
		return resolve.Input{}, err
	}
	return resolve.Input{
		ServerMetrics:   r.Network.ServerMetricsNamespace != "",
		Server:          srv,
		Class:           obs.class,
		Catalog:         obs.catalog,
		ClassProblem:    obs.classProblem,
		GatewayProblem:  r.gatewayProblem,
		Applied:         obs.applied,
		World:           obs.world,
		Initialized:     obs.dataInitialized != nil,
		NewWorld:        obs.newWorld,
		VolumeSize:      obs.volumeSize,
		WorldClaim:      obs.claimName,
		PullSecretName:  pullSecret,
		CABundleName:    caBundle,
		DownloadProxy:   r.DownloadProxy,
		DownloadMirrors: r.DownloadMirrors,
		CatalogMirror:   r.Network.MirrorURL(),
		DownloadCache:   r.Network.CacheURL(),
	}, nil
}

// mustStop reports a spec that keeps the server stopped whatever else holds.
func mustStop(srv *v1alpha1.MinecraftServer) bool {
	return srv.Spec.RunStrategy == v1alpha1.RunStopped || srv.Spec.EULA == nil || !srv.Spec.EULA.Accepted
}

// block reports why nothing can be rendered. It leaves what was rendered
// before untouched, except that it stops a server that must not run.
func (r *Reconciler) block(ctx context.Context, srv *v1alpha1.MinecraftServer, obs *observed, spec resolve.Result, st *statusBuilder, revoked bool) error {
	// runStrategy Stopped always applies, even without a class. Nor
	// does a template whose configuration is unknown start.
	stop := revoked || mustStop(srv)
	if obs.sts != nil && obs.applied == nil {
		stop, st.cannotStart, st.replicas = true, configurationUnknown, new(int32(0))
	}
	// Never hold joins for a start that cannot come.
	if stop && obs.route != nil {
		state := RouteStopped
		if st.cannotStart != "" && srv.Spec.RunStrategy != v1alpha1.RunStopped {
			state = RouteFailed
		}
		if err := r.ensure(ctx, srv, drainedRoute(srv, obs.class, obs.route, state)); err != nil {
			return err
		}
	}
	if stop && obs.sts != nil && ptr.Deref(obs.sts.Spec.Replicas, 0) != 0 {
		if err := r.scaleToZero(ctx, obs.sts); err != nil {
			return err
		}
	}
	st.blocked(spec.Blocked)
	return r.writeStatus(ctx, srv, st)
}

// holdForRestore stops the server for rs and, once the Jobs' NetworkPolicy
// is applied as the last step, records rs's UID on it: the restore starts
// its work only then. The restore replaces the world, the access files
// with it, so status.access and the agent's reading are dropped; only the
// restored server's agent publishes again.
func (r *Reconciler) holdForRestore(ctx context.Context, srv *v1alpha1.MinecraftServer, obs *observed, p resolve.Result,
	st *statusBuilder, rs *v1alpha1.MinecraftRestore) (ctrl.Result, error) {
	if r.poller != nil {
		r.poller.hold(client.ObjectKeyFromObject(srv))
	}
	st.next.Access, st.next.BedrockAccess = nil, nil
	if obs.sts != nil && ptr.Deref(obs.sts.Spec.Replicas, 0) != 0 {
		if err := r.scaleToZero(ctx, obs.sts); err != nil {
			return ctrl.Result{}, err
		}
	}
	if _, _, err := r.reapFilesPod(ctx, srv, true); err != nil {
		return ctrl.Result{}, err
	}
	if obs.applied != nil && len(p.Hostnames) > 0 {
		if err := r.applyRoute(ctx, srv, obs, p.Hostnames, obs.applied, RouteOptions{State: RouteRestoring, Drain: true}); err != nil {
			return ctrl.Result{}, err
		}
	} else if obs.route != nil {
		// Without the configuration's PROXY protocol or hostnames, the route
		// keeps its own, and joins still get the restore response.
		if err := r.ensure(ctx, srv, drainedRoute(srv, obs.class, obs.route, RouteRestoring)); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.applyJobPolicy(ctx, srv, string(rs.UID)); err != nil {
		return ctrl.Result{}, err
	}
	if p.Blocked != nil {
		st.blocked(p.Blocked)
	} else {
		st.violations(p.Violations)
	}
	st.restoring = rs.Name
	st.volumeHeld(false, false)
	return ctrl.Result{RequeueAfter: 10 * time.Second}, r.writeStatus(ctx, srv, st)
}

func (r *Reconciler) writeStatus(ctx context.Context, srv *v1alpha1.MinecraftServer, st *statusBuilder) error {
	if err := r.publishAccess(ctx, srv, st); err != nil {
		return err
	}
	next := st.build()
	if equality.Semantic.DeepEqual(srv.Status, next) {
		return nil
	}
	srv.Status = next
	return r.updateStatus(ctx, srv)
}

func (r *Reconciler) updateStatus(ctx context.Context, srv *v1alpha1.MinecraftServer) error {
	*srv = *srv.DeepCopy()
	if err := r.Status().Update(ctx, srv); err != nil {
		return err
	}
	r.mem.with(srv.UID, func(m *serverMemory) { m.statusVersion, m.statusWritten = srv.ResourceVersion, time.Now() })
	return nil
}

var errStaleServer = errors.New("the cache is behind the operator's last status write")

const ownStatusWait = 10 * time.Second

// behindOwnStatus reports that srv, read from the cache, is older than the
// operator's last status write. A pass on it would end in a conflict after
// all its other requests. The write's own event enqueues the server. This ends
// after ownStatusWait: versions run back when a cluster's storage is restored.
func (r *Reconciler) behindOwnStatus(srv *v1alpha1.MinecraftServer) bool {
	var written string
	r.mem.with(srv.UID, func(m *serverMemory) {
		if time.Since(m.statusWritten) < ownStatusWait {
			written = m.statusVersion
		}
	})
	if written == "" || r.oneByOne() {
		return false
	}
	order, err := resourceversion.CompareResourceVersion(srv.ResourceVersion, written)
	return err == nil && order < 0
}

// pollAgent polls the agent in srv's Pod while the Pod is ready, and stops
// polling the server's agent otherwise.
func (r *Reconciler) pollAgent(ctx context.Context, key types.NamespacedName, srv *v1alpha1.MinecraftServer, pod *corev1.Pod) {
	if r.poller == nil {
		return
	}
	t := pollTarget{server: key, gone: srv == nil}
	if workload.Ready(pod) {
		t.uid, t.session = srv.UID, workload.Session(pod)
		t.endpoint, _ = agent.EndpointFor(pod, r.Agents.Token(srv))
		t.geyser, t.blueMap = geyserURL(pod), blueMapURL(pod)
	}
	r.poller.watch(ctx, t)
}
