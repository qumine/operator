// Command operator reconciles qumine.io resources into the Kubernetes objects
// that run Minecraft servers.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"runtime/debug"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/backup"
	"github.com/qumine/operator/proxy"
	"github.com/qumine/operator/sandbox"
	"github.com/qumine/operator/server"
)

// The operator's RBAC, which make manifests generates into
// config/rbac.
//
// Leader election and events live in the operator's namespace.
// +kubebuilder:rbac:groups=coordination.k8s.io,namespace=qumine-system,resources=leases,verbs=get;create;update
// +kubebuilder:rbac:groups="",namespace=qumine-system,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,namespace=qumine-system,resources=events,verbs=create;patch
// The agent token key Secret, created on first start.
// +kubebuilder:rbac:groups="",namespace=qumine-system,resources=secrets,verbs=get;create
//
// MinecraftServer:
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftservers,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftservers/status,verbs=update
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftservers/finalizers,verbs=update
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftserverclasses;minecraftruntimecatalogs,verbs=get;list;watch
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackups,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=gateway.qumine.io,resources=minecraftroutes,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps;services;persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=create;patch;delete
// +kubebuilder:rbac:groups="",namespace=qumine-system,resources=secrets,verbs=get
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// Servers' operation Leases, read uncached.
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;create;update
//
// MinecraftBackup:
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackups,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackups/status,verbs=update
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackups/finalizers,verbs=update
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackuplocations,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;create;delete
//
// MinecraftRestore:
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftrestores,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftrestores/status,verbs=update
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftrestores/finalizers,verbs=update
//
// MinecraftBackupLocation:
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackuplocations,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackuplocations/status,verbs=update
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftbackuplocations/finalizers,verbs=update
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotclasses,verbs=get;list;watch
//
// MinecraftServerClass:
// +kubebuilder:rbac:groups=qumine.io,resources=minecraftserverclasses/status,verbs=update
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
	h := o.logs.handler(os.Stderr)
	ctrl.SetLogger(logr.FromSlogHandler(h))
	klog.SetSlogLogger(slog.New(h))
	log := slog.New(h).With("logger", "setup")
	if err := serve(o, log); err != nil {
		log.Error("running the operator", "err", err)
		return 1
	}
	return 0
}

type options struct {
	mirrorService                     string
	cacheService                      string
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
	// serverWorkers is how many MinecraftServers are reconciled at once.
	// kubeAPIQPS and kubeAPIBurst limit the requests of all controllers
	// together; no QPS means no limit.
	serverWorkers, kubeAPIBurst int
	kubeAPIQPS                  float64

	logs logFlags
	// podNamespace and podName name the operator's own Pod.
	podNamespace, podName string
}

var errMirror = errors.New("use an HTTP(S) base URL without credentials, query or fragment")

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
	fs.StringVar(&o.cacheService, "download-cache-service", "", "Service of a QuMine Cache, as name.namespace, which servers ask for public files first if their class sets spec.downloads.cache")
	fs.Func("download-mirror", "Override the cache per software (Paper=https://cache.example, Forge= for direct). Repeat for each type.", func(value string) error {
		kind, base, ok := strings.Cut(value, "=")
		if !ok {
			return errors.New("expected SOFTWARE=URL")
		}
		switch v1alpha1.SoftwareType(kind) {
		case v1alpha1.SoftwareVanilla, v1alpha1.SoftwarePaper, v1alpha1.SoftwarePurpur, v1alpha1.SoftwareFolia, v1alpha1.SoftwareLeaf,
			v1alpha1.SoftwareFabric, v1alpha1.SoftwareQuilt, v1alpha1.SoftwareForge, v1alpha1.SoftwareNeoForge,
			v1alpha1.SoftwarePumpkin, v1alpha1.SoftwareBedrock:
		default:
			return errors.New("unknown download mirror software")
		}
		if !validMirror(base) {
			return errMirror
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
	fs.Func("download-proxy", "Cache base URL for verified runtime downloads in server Pods.", func(value string) error {
		if !validMirror(value) {
			return errMirror
		}
		o.downloadProxy = value
		return nil
	})
	fs.BoolVar(&o.gatewayIntegration, "gateway-integration", true, "Use MinecraftRoute when installed. Disable for a standalone operator without gateway permissions.")
	fs.IntVar(&o.serverWorkers, "server-workers", server.DefaultWorkers,
		"How many MinecraftServers are reconciled at once, at most. One server is never reconciled twice at the same time. 1 reconciles them one after the other.")
	fs.Float64Var(&o.kubeAPIQPS, "kube-api-qps", 40,
		"Requests per second the operator sends to the Kubernetes API on average, leader election aside. 0 leaves the limit to the API server's priority and fairness.")
	fs.IntVar(&o.kubeAPIBurst, "kube-api-burst", 20, "Requests the operator may send at once after a quiet moment, before --kube-api-qps holds them back.")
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
	// flag stops at the first non-flag, so a misspelled command would start
	// the manager with the flags after it unparsed.
	if fs.NArg() > 0 {
		fmt.Fprintf(fs.Output(), "unexpected arguments %q; the only command is verify, given first\n", fs.Args())
		fs.Usage()
		return o, errors.New("unexpected arguments")
	}
	if o.serverWorkers < 1 || o.kubeAPIBurst < 1 || o.kubeAPIQPS < 0 {
		err := errors.New("--server-workers and --kube-api-burst must be at least 1, and --kube-api-qps must not be negative")
		fmt.Fprintln(fs.Output(), err)
		return o, err
	}
	return o, nil
}
