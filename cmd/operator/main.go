// Command operator reconciles qumine.io resources into the Kubernetes objects
// that run Minecraft servers.
package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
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
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	quminev1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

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

// The operator's RBAC, which make manifests generates into
// config/rbac.
//
// Leader election and events live in the operator's namespace.
// +kubebuilder:rbac:groups=coordination.k8s.io,namespace=qumine-system,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",namespace=qumine-system,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,namespace=qumine-system,resources=events,verbs=create;patch
// The agent token key Secret, created on first start.
// +kubebuilder:rbac:groups="",namespace=qumine-system,resources=secrets,verbs=get;create
//
// MinecraftServer:
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftservers,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftservers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftservers/finalizers,verbs=update
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftserverclasses;minecraftruntimecatalogs,verbs=get;list;watch
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackups,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=gateway.qumine.io,resources=minecraftroutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps;services;persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=create;patch;delete
// +kubebuilder:rbac:groups="",namespace=qumine-system,resources=secrets,verbs=get
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// Servers' operation Leases, read uncached.
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;create;update
//
// MinecraftBackup:
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackups/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackups/finalizers,verbs=update
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackuplocations,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;create;delete
//
// MinecraftRestore:
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftrestores,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftrestores/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftrestores/finalizers,verbs=update
//
// MinecraftBackupLocation:
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackuplocations,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackuplocations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackuplocations/finalizers,verbs=update
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotclasses,verbs=get;list;watch
//
// MinecraftServerClass:
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftserverclasses/status,verbs=get;update;patch
//
// The proxy:
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create
// +kubebuilder:rbac:groups="",resources=pods,verbs=create;patch;delete
// Its certificate and the CA clients trust, unless --proxy-cert-dir is set.
// +kubebuilder:rbac:groups="",namespace=qumine-system,resources=secrets,verbs=update,resourceNames=qumine-operator-proxy-tls

// version is the release, set at build time with -ldflags "-X main.version=...".
var version string

func main() { os.Exit(run(os.Args, os.Getenv)) }

// buildVersion is version, or else the main module's version and the VCS
// revision from the build information.
func buildVersion() string {
	if version != "" {
		return version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return info.Main.Version + " (" + s.Value + ")"
		}
	}
	return info.Main.Version
}

// run routes args, the command line with the program name: verify runs a
// backup verification Job, anything else the operator.
func run(args []string, getenv func(string) string) int {
	if len(args) > 1 && args[1] == "verify" {
		if len(args) > 2 {
			fmt.Fprintf(os.Stderr, "verify takes no arguments, got %q\n", args[2:])
			return 2
		}
		// VerifyMain wrote the result, with its error.
		if err := backup.VerifyMain(context.Background(), getenv, os.Stdout, os.Stderr); err != nil {
			return 1
		}
		return 0
	}
	o, err := parseFlags(args[0], args[1:], getenv)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return 2
	}
	if o.printVersion {
		fmt.Println(buildVersion())
		return 0
	}
	return serve(o)
}

type options struct {
	mirrorService                     string
	serverMetricsNamespace            string
	metricsAddr, probeAddr, proxyAddr string
	proxyService, proxyCertDir        string
	leaderElect, printVersion         bool
	gatewayIntegration                bool
	downloadProxy                     string
	downloadMirrors                   map[string]string
	operatorNamespace, operatorImage  string
	caBundle                          string
	// The network flags, parsed by serve.
	operatorLabels, dnsNamespace, dnsLabels, egressDeny, egressAllow string
	dnsPort                                                          int

	logs logFlags
	// podNamespace and podName name the operator's own Pod.
	podNamespace, podName string
}

func validMirror(base string) bool {
	if base == "" {
		return true
	}
	u, err := url.Parse(base)
	return err == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil && !strings.ContainsAny(base, "?# \t\n\r")
}

// parseFlags reads the command line after the program name and the Downward
// API variables. Like a parse error, an argument after the flags is reported
// on the flag set's output.
func parseFlags(name string, args []string, getenv func(string) string) (options, error) {
	o := options{podNamespace: getenv("POD_NAMESPACE"), podName: getenv("POD_NAME")}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.StringVar(&o.metricsAddr, "metrics-bind-address", ":8080", "Address the metrics endpoint binds to. Use 0 to disable.")
	fs.StringVar(&o.probeAddr, "health-probe-bind-address", ":8081", "Address the health probe endpoint binds to.")
	fs.StringVar(&o.serverMetricsNamespace, "server-metrics-namespace", "", "enable private game Pod metrics for collectors in this namespace")
	fs.StringVar(&o.mirrorService, "catalog-mirror-service", "", "Service for bundled game artifacts, as name.namespace")
	fs.Func("download-mirror", "Override the cache per software (Paper=https://cache.example, Forge= for direct). Repeat for each type.", func(value string) error {
		kind, base, ok := strings.Cut(value, "=")
		if !ok {
			return errors.New("expected SOFTWARE=URL")
		}
		switch kind {
		case "Vanilla", "Paper", "Purpur", "Folia", "Leaf", "Fabric", "Quilt", "Forge", "NeoForge", "Pumpkin", "Bedrock":
		default:
			return errors.New("unknown download mirror software")
		}
		if !validMirror(base) {
			return errors.New("use an HTTP(S) base URL without credentials, query or fragment")
		}
		if o.downloadMirrors == nil {
			o.downloadMirrors = make(map[string]string)
		}
		if _, ok := o.downloadMirrors[kind]; ok {
			return fmt.Errorf("duplicate download mirror for %s", kind)
		}
		o.downloadMirrors[kind] = base
		return nil
	})
	fs.StringVar(&o.downloadProxy, "download-proxy", "", "Cache base URL for verified runtime downloads in server Pods.")
	fs.BoolVar(&o.gatewayIntegration, "gateway-integration", true, "Use MinecraftRoute when installed. Disable for a standalone operator without gateway permissions.")
	fs.BoolVar(&o.leaderElect, "leader-elect", true, "Enable leader election so only one replica reconciles at a time.")
	fs.StringVar(&o.operatorNamespace, "operator-namespace", cmp.Or(o.podNamespace, "qumine-system"),
		"Namespace of the operator, which holds backup credentials and pull secrets.")
	fs.StringVar(&o.operatorLabels, "operator-pod-labels", "app.kubernetes.io/name=qumine-operator",
		"Labels of the operator's Pods, admitted to the agent port by server NetworkPolicies.")
	fs.StringVar(&o.dnsNamespace, "dns-namespace", "kube-system", "Namespace of the cluster DNS Pods.")
	fs.StringVar(&o.dnsLabels, "dns-pod-labels", "k8s-app=kube-dns", "Labels of the cluster DNS Pods.")
	fs.IntVar(&o.dnsPort, "dns-port", 53, "Port the cluster DNS Pods listen on, which can differ from their Service's port 53.")
	fs.StringVar(&o.egressAllow, "egress-allow-cidrs", "",
		"Comma-separated CIDRs server Pods and Jobs may reach despite --egress-deny-cidrs, for a self-hosted object store on a private network.")
	fs.StringVar(&o.operatorImage, "operator-image", "",
		"Image of the operator itself, which runs backup verification Jobs. Defaults to the image of the operator's own Pod, named by POD_NAMESPACE and POD_NAME.")
	fs.StringVar(&o.caBundle, "ca-bundle", "",
		"ConfigMap in the operator's namespace (key ca.crt) with extra CA certificates to trust for object stores, also mounted into server Pods and Jobs.")
	fs.StringVar(&o.proxyAddr, "proxy-bind-address", ":8443",
		"Address of the proxy API (console, logs, files and backup downloads for UIs and tools). Use 0 to disable.")
	fs.StringVar(&o.proxyService, "proxy-service-name", "qumine-operator-proxy",
		"Name of the proxy's Service in the operator's namespace. The certificate the operator manages for the proxy is for <name>.<namespace>.svc and <name>.<namespace>.svc.cluster.local.")
	fs.StringVar(&o.proxyCertDir, "proxy-cert-dir", "",
		"Directory with the proxy's tls.crt and tls.key, reloaded when they change. Without it, the operator manages a self-signed CA and certificate in Secret "+
			proxy.CertSecretName+" and publishes the CA as ca.crt in ConfigMap "+proxy.CAConfigMapName+".")
	fs.StringVar(&o.egressDeny, "egress-deny-cidrs", strings.Join(sandbox.DefaultEgressDenyCIDRs, ","),
		"Comma-separated CIDRs server Pods may never reach. Add the cluster's Pod and Service ranges if they are public.")
	fs.BoolVar(&o.printVersion, "version", false, "Print the version and exit.")
	o.logs.bind(fs)
	config.RegisterFlags(fs)
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if !validMirror(o.downloadProxy) {
		return o, errors.New("--download-proxy must be an HTTP(S) base URL without credentials, query or fragment")
	}
	// flag stops at the first non-flag, so a misspelled command would start
	// the manager with the flags after it unparsed.
	if fs.NArg() > 0 {
		fmt.Fprintf(fs.Output(), "unexpected arguments %q; the only command is verify, given first\n", fs.Args())
		fs.Usage()
		return o, errors.New("unexpected arguments")
	}
	return o, nil
}

// serve runs the operator until a signal stops it.
func serve(o options) int {
	h := o.logs.handler(os.Stderr)
	ctrl.SetLogger(logr.FromSlogHandler(h))
	klog.SetSlogLogger(slog.New(h))
	log := slog.New(h).With("logger", "setup")

	network, err := sandbox.ParseNetwork(o.operatorNamespace, o.operatorLabels, o.dnsNamespace, o.dnsLabels, o.egressDeny, o.egressAllow)
	if err != nil {
		log.Error("invalid network flags", "err", err)
		return 1
	}

	if len(validation.IsValidPortNum(o.dnsPort)) != 0 {
		log.Error("invalid --dns-port", "port", o.dnsPort)
		return 1
	}
	network.DNSPort = o.dnsPort

	if ns := o.serverMetricsNamespace; ns != "" {
		if len(validation.IsDNS1123Label(ns)) != 0 {
			log.Error("invalid --server-metrics-namespace")
			return 1
		}
		network.ServerMetricsNamespace = ns
	}
	if err := network.SetMirror(o.mirrorService); err != nil {
		log.Error("invalid --catalog-mirror-service", "err", err)
		return 1
	}
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(quminev1alpha1.AddToScheme(scheme))
	if o.gatewayIntegration {
		utilruntime.Must(gatewayv1alpha1.AddToScheme(scheme))
		utilruntime.Must(gwapiv1.Install(scheme))
	}

	// Cache only the core objects the operator created, not every Pod and
	// ConfigMap of the cluster. Secrets are never cached: the operator only
	// reads the few in its own namespace.
	managed := cache.ByObject{Label: labels.SelectorFromSet(labels.Set{kube.LabelManagedBy: kube.ManagedBy})}
	cfg, err := config.GetConfig()
	if err != nil {
		log.Error("unable to get kubeconfig", "err", err)
		return 1
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: o.metricsAddr},
		HealthProbeBindAddress: o.probeAddr,
		LeaderElection:         o.leaderElect,
		LeaderElectionID:       "operator.qumine.io",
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
		log.Error("creating manager", "err", err)
		return 1
	}

	ctx := ctrl.SetupSignalHandler()
	direct, err := client.New(mgr.GetConfig(), client.Options{Scheme: scheme})
	if err != nil {
		log.Error("creating client", "err", err)
		return 1
	}
	if o.operatorImage == "" {
		if o.operatorImage, err = ownImage(ctx, direct, o.podNamespace, o.podName); err != nil {
			log.Error("finding the operator's image; set --operator-image", "err", err)
			return 1
		}
	}
	key, err := agent.LoadOrCreateKey(ctx, direct, o.operatorNamespace)
	if err != nil {
		log.Error("loading the agent token key", "err", err, "secret", agent.KeySecretName)
		return 1
	}

	for _, i := range slices.Concat(serverclass.Indexes, server.Indexes, queue.Indexes, backup.Indexes, restore.Indexes, location.Indexes) {
		if err := mgr.GetFieldIndexer().IndexField(ctx, i.Object, i.Field, i.Extract); err != nil {
			log.Error("setting up indexes", "err", err)
			return 1
		}
	}
	keyring := agent.NewKeyring(key)
	agents := agent.NewClient()
	buckets := objectstore.NewOpener(objectstore.SecretOpener(mgr.GetAPIReader(), o.operatorNamespace, o.caBundle)).Open
	// One adapter per consumer of a bucket: a function type has no covariant
	// results, and a failed open returns a nil interface, not a nil *S3 in one.
	locationBuckets := func(ctx context.Context, loc *quminev1alpha1.MinecraftBackupLocation) (location.Bucket, error) {
		s, err := buckets(ctx, loc)
		if err != nil {
			return nil, err
		}
		return s, nil
	}
	backupBuckets := func(ctx context.Context, loc *quminev1alpha1.MinecraftBackupLocation) (backup.Bucket, error) {
		s, err := buckets(ctx, loc)
		if err != nil {
			return nil, err
		}
		return s, nil
	}
	restorePresigners := func(ctx context.Context, loc *quminev1alpha1.MinecraftBackupLocation) (restore.Presigner, error) {
		s, err := buckets(ctx, loc)
		if err != nil {
			return nil, err
		}
		return s, nil
	}
	for _, setup := range []interface{ SetupWithManager(ctrl.Manager) error }{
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
		},
		&backup.Reconciler{
			Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Agents: keyring, AgentClient: agents,
			Stores: backupBuckets, OperatorNamespace: o.operatorNamespace, OperatorImage: o.operatorImage, CABundle: o.caBundle,
		},
		&restore.Reconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Stores: restorePresigners, CABundle: o.caBundle},
		&location.Reconciler{Client: mgr.GetClient(), Stores: locationBuckets},
		&serverclass.Reconciler{Client: mgr.GetClient()},
	} {
		if err := setup.SetupWithManager(mgr); err != nil {
			log.Error("setting up a controller", "err", err, "controller", fmt.Sprintf("%T", setup))
			return 1
		}
	}

	if o.proxyAddr != "0" {
		var cert interface {
			manager.Runnable
			GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error)
		}
		if o.proxyCertDir != "" {
			cert, err = proxy.CertificateDir(o.proxyCertDir)
		} else {
			cert, err = proxy.LoadOrCreateCertificate(ctx, direct, o.operatorNamespace, o.proxyService)
		}
		if err != nil {
			log.Error("loading the proxy's certificate", "err", err)
			return 1
		}
		utilruntime.Must(mgr.Add(cert))
		ln, err := net.Listen("tcp", o.proxyAddr)
		if err != nil {
			log.Error("listening for the proxy", "err", err)
			return 1
		}
		// Every replica serves it. Log streams and uploads have no write
		// timeout, and authorized uploads no read deadline (the handler gives
		// other request bodies one); they end with the manager, so they do
		// not hold a shutdown up.
		presigners := func(ctx context.Context, loc *quminev1alpha1.MinecraftBackupLocation) (proxy.Presigner, error) {
			s, err := buckets(ctx, loc)
			if err != nil {
				return nil, err
			}
			return s, nil
		}
		handler := (&proxy.Server{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Agents: keyring, AgentClient: agents,
			Stores: presigners}).Handler()
		utilruntime.Must(mgr.Add(&manager.Server{Name: "proxy", ShutdownTimeout: new(10 * time.Second),
			Listener: tls.NewListener(ln, &tls.Config{GetCertificate: cert.GetCertificate}), Server: &http.Server{
				Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
				BaseContext: func(net.Listener) context.Context { return ctx },
			}}))
	}

	utilruntime.Must(mgr.AddHealthzCheck("healthz", healthz.Ping))
	utilruntime.Must(mgr.AddReadyzCheck("readyz", healthz.Ping))

	log.Info("starting operator", "version", buildVersion(), "namespace", o.operatorNamespace, "image", o.operatorImage)
	if err := mgr.Start(ctx); err != nil {
		log.Error("running manager", "err", err)
		return 1
	}
	return 0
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

// imageIDWait bounds how long ownImage waits for the image ID.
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
