package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/agent"
	"github.com/qumine/operator/backup"
	"github.com/qumine/operator/kube"
	"github.com/qumine/operator/location"
	"github.com/qumine/operator/objectstore"
	"github.com/qumine/operator/proxy"
	"github.com/qumine/operator/queue"
	"github.com/qumine/operator/restore"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/serverclass"
)

// serve runs the operator until a signal stops it.
func serve(o options, log *slog.Logger) error {
	network, err := networkOptions(o)
	if err != nil {
		return err
	}
	pace := server.NewPace(o.serverWorkers)
	mgr, err := newManager(o, pace)
	if err != nil {
		return err
	}

	ctx := ctrl.SetupSignalHandler()
	direct, err := client.New(mgr.GetConfig(), client.Options{Scheme: mgr.GetScheme()})
	if err != nil {
		return fmt.Errorf("creating client: %w", err)
	}
	if o.operatorImage == "" {
		if o.operatorImage, err = ownImage(ctx, direct, o.podNamespace, o.podName); err != nil {
			return fmt.Errorf("finding the operator's image; set --operator-image: %w", err)
		}
	}
	key, err := agent.LoadOrCreateKey(ctx, direct, o.operatorNamespace)
	if err != nil {
		return fmt.Errorf("loading the agent token key from Secret %s: %w", agent.KeySecretName, err)
	}

	for _, i := range slices.Concat(serverclass.Indexes, server.Indexes, queue.Indexes, backup.Indexes, restore.Indexes, location.Indexes) {
		if err := mgr.GetFieldIndexer().IndexField(ctx, i.Object, i.Field, i.Extract); err != nil {
			return fmt.Errorf("setting up indexes: %w", err)
		}
	}
	keyring := agent.NewKeyring(key)
	agents := agent.NewClient()
	open := objectstore.NewOpener(objectstore.SecretOpener(mgr.GetAPIReader(), o.operatorNamespace, o.caBundle)).Open
	for _, controller := range []interface{ SetupWithManager(ctrl.Manager) error }{
		&server.Reconciler{
			DisableGateway:    !o.gatewayIntegration,
			DownloadProxy:     o.downloadProxy,
			DownloadMirrors:   o.downloadMirrors,
			Client:            mgr.GetClient(),
			APIReader:         mgr.GetAPIReader(),
			OperatorNamespace: o.operatorNamespace,
			CABundle:          o.caBundle,
			Agents:            keyring,
			AgentClient:       agents,
			Events:            mgr.GetEventRecorder("qumine-operator"),
			Network:           network,
			Workers:           o.serverWorkers,
			Pace:              pace,
		},
		&backup.Reconciler{
			Client:            mgr.GetClient(),
			APIReader:         mgr.GetAPIReader(),
			Agents:            keyring,
			AgentClient:       agents,
			Stores:            openAs(open, func(s *objectstore.S3) backup.Bucket { return s }),
			OperatorNamespace: o.operatorNamespace,
			OperatorImage:     o.operatorImage,
			CABundle:          o.caBundle,
		},
		&restore.Reconciler{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
			Stores:    openAs(open, func(s *objectstore.S3) restore.Presigner { return s }),
			CABundle:  o.caBundle,
		},
		&location.Reconciler{Client: mgr.GetClient(), Stores: openAs(open, func(s *objectstore.S3) location.Bucket { return s })},
		&serverclass.Reconciler{Client: mgr.GetClient()},
	} {
		if err := controller.SetupWithManager(mgr); err != nil {
			return fmt.Errorf("setting up %T: %w", controller, err)
		}
	}

	if o.proxyAddr != "0" {
		handler := (&proxy.Server{
			Client:      mgr.GetClient(),
			APIReader:   mgr.GetAPIReader(),
			Agents:      keyring,
			AgentClient: agents,
			Stores:      openAs(open, func(s *objectstore.S3) proxy.Presigner { return s }),
		}).Handler()
		if err := addProxy(ctx, mgr, direct, o, handler); err != nil {
			return err
		}
	}
	utilruntime.Must(mgr.AddHealthzCheck("healthz", healthz.Ping))
	utilruntime.Must(mgr.AddReadyzCheck("readyz", healthz.Ping))

	log.Info("starting operator", "version", buildVersion(), "namespace", o.operatorNamespace, "image", o.operatorImage)
	return mgr.Start(ctx)
}

// networkOptions parses the network flags.
func networkOptions(o options) (sandbox.NetworkOptions, error) {
	network, err := sandbox.ParseNetwork(o.operatorNamespace, o.operatorLabels, o.dnsNamespace, o.dnsLabels, o.egressDeny, o.egressAllow)
	if err != nil {
		return network, err
	}
	if len(validation.IsValidPortNum(o.dnsPort)) != 0 {
		return network, fmt.Errorf("invalid --dns-port %d", o.dnsPort)
	}
	network.DNSPort = o.dnsPort
	if ns := o.serverMetricsNamespace; ns != "" && len(validation.IsDNS1123Label(ns)) != 0 {
		return network, errors.New("invalid --server-metrics-namespace")
	}
	network.ServerMetricsNamespace = o.serverMetricsNamespace
	if err := network.SetMirror(o.mirrorService); err != nil {
		return network, fmt.Errorf("invalid --catalog-mirror-service: %w", err)
	}
	return network, nil
}

func newManager(o options, pace *server.Pace) (ctrl.Manager, error) {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	if o.gatewayIntegration {
		utilruntime.Must(gatewayv1alpha1.AddToScheme(scheme))
		utilruntime.Must(gwapiv1.Install(scheme))
	}
	cfg, err := config.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("getting kubeconfig: %w", err)
	}
	leaderCfg := rest.CopyConfig(cfg)
	limitRequests(cfg, o.kubeAPIQPS, o.kubeAPIBurst)
	cfg.Wrap(pace.Transport)
	// Cache only the core objects the operator created, not every Pod and
	// ConfigMap of the cluster. Secrets are never cached: the operator only
	// reads the few in its own namespace.
	managed := cache.ByObject{Label: labels.SelectorFromSet(labels.Set{kube.LabelManagedBy: kube.ManagedBy})}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: o.metricsAddr},
		HealthProbeBindAddress: o.probeAddr,
		LeaderElection:         o.leaderElect,
		LeaderElectionID:       "operator.qumine.io",
		LeaderElectionConfig:   leaderCfg,
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}:                   managed,
			&corev1.ConfigMap{}:             managed,
			&corev1.Service{}:               managed,
			&corev1.PersistentVolumeClaim{}: managed,
			&appsv1.StatefulSet{}:           managed,
			&networkingv1.NetworkPolicy{}:   managed,
			&batchv1.Job{}:                  managed,
		}},
		Client: client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}},
	})
	if err != nil {
		return nil, fmt.Errorf("creating manager: %w", err)
	}
	return mgr, nil
}

// limitRequests makes every client of cfg share one limit of qps requests per
// second. Without one the config has none, and QPS alone would give each
// resource type a limit of its own. Leader election must not wait for it: a
// renewal that comes too late ends the operator.
func limitRequests(cfg *rest.Config, qps float64, burst int) {
	if qps > 0 {
		if burst == 0 {
			burst = max(int(2*qps), 1)
		}
		cfg.RateLimiter = flowcontrol.NewTokenBucketRateLimiter(float32(qps), burst)
	}
}

// openAs adapts open to the interface a consumer has of a bucket: a function
// type has no covariant results. A failed open returns a nil interface, not
// a nil *S3 in one.
func openAs[B any](open func(context.Context, *v1alpha1.MinecraftBackupLocation) (*objectstore.S3, error),
	as func(*objectstore.S3) B) func(context.Context, *v1alpha1.MinecraftBackupLocation) (B, error) {
	return func(ctx context.Context, loc *v1alpha1.MinecraftBackupLocation) (B, error) {
		s, err := open(ctx, loc)
		if err != nil {
			var none B
			return none, err
		}
		return as(s), nil
	}
}

// addProxy serves the proxy's handler over TLS on every replica.
func addProxy(ctx context.Context, mgr ctrl.Manager, direct client.Client, o options, handler http.Handler) error {
	var cert interface {
		manager.Runnable
		GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error)
	}
	var err error
	if o.proxyCertDir != "" {
		cert, err = proxy.CertificateDir(o.proxyCertDir)
	} else {
		cert, err = proxy.LoadOrCreateCertificate(ctx, direct, o.operatorNamespace, o.proxyService)
	}
	if err != nil {
		return fmt.Errorf("loading the proxy's certificate: %w", err)
	}
	utilruntime.Must(mgr.Add(cert))
	ln, err := net.Listen("tcp", o.proxyAddr)
	if err != nil {
		return fmt.Errorf("listening for the proxy: %w", err)
	}
	// Log streams and uploads have no write timeout, and authorized uploads
	// no read deadline (the handler gives other request bodies one); they
	// end with the manager, so they do not hold a shutdown up.
	utilruntime.Must(mgr.Add(&manager.Server{
		Name:            "proxy",
		ShutdownTimeout: new(10 * time.Second),
		Listener:        tls.NewListener(ln, &tls.Config{GetCertificate: cert.GetCertificate}),
		Server: &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       2 * time.Minute,
			BaseContext:       func(net.Listener) context.Context { return ctx },
		},
	}))
	return nil
}

// ownImage is the image of the operator's container in its Pod: the one
// named operator, or the only one. Verification Jobs get bucket
// credentials, so they run what an overlay set there, never a fixed tag:
// by the digest the container runs, when its status reports one.
func ownImage(ctx context.Context, c client.Reader, namespace, name string) (string, error) {
	if namespace == "" || name == "" {
		return "", errors.New("POD_NAMESPACE or POD_NAME is unset, so the operator's Pod is unknown")
	}
	// The kubelet posts the container's image ID only after it started it,
	// so the first read can come too early.
	for waited := time.Duration(0); ; waited += time.Second {
		var pod corev1.Pod
		if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &pod); err != nil {
			return "", fmt.Errorf("reading the operator's Pod: %w", err)
		}
		cs := pod.Spec.Containers
		i := slices.IndexFunc(cs, func(c corev1.Container) bool { return c.Name == "operator" })
		if i < 0 && len(cs) == 1 {
			i = 0
		}
		if i < 0 {
			return "", fmt.Errorf("cannot select a container in Pod %s/%s: several containers and none is named operator", namespace, name)
		}
		var id string
		for _, st := range pod.Status.ContainerStatuses {
			// Until the restarted container runs, the status may still
			// name the image of the one before.
			if st.Name == cs[i].Name && st.State.Running != nil {
				id = st.ImageID
			}
		}
		if id != "" || waited >= imageIDWait {
			return pinned(cs[i].Image, id), nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

const imageIDWait = 10 * time.Second

// pinned is image by the digest in imageID, when imageID names image's
// repository. A runtime reports a pulled image as [scheme://]<repository>@<digest>,
// and one loaded or imported locally by its ID alone or under another name.
func pinned(image, imageID string) string {
	ref, digest, ok := strings.Cut(imageID, "@")
	if !ok || strings.Contains(image, "@") {
		return image
	}
	if _, after, ok := strings.Cut(ref, "://"); ok {
		ref = after
	}
	repo := image
	if j := strings.LastIndex(repo, ":"); j > strings.LastIndex(repo, "/") {
		repo = repo[:j]
	}
	if dockerHub(ref) != dockerHub(repo) {
		return image
	}
	return repo + "@" + digest
}

// dockerHub drops what Docker Hub names imply, so docker.io/library/busybox
// and busybox compare equal.
func dockerHub(repo string) string {
	for _, p := range []string{"docker.io/", "index.docker.io/"} {
		repo = strings.TrimPrefix(repo, p)
	}
	return strings.TrimPrefix(repo, "library/")
}
