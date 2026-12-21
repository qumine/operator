package scenario

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/qumine/operator/api/gateway/v1alpha1"
	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"

	"github.com/qumine/operator/optest"
	"github.com/qumine/operator/resolve"
	"github.com/qumine/operator/server"
	"github.com/qumine/operator/workload"
)

func fixtures(t *testing.T, className string, withBackups bool) {
	t.Helper()
	catalog, class := optest.FixtureObjects(className, withBackups)
	mustCreate(t, catalog)
	mustCreate(t, class)
}

// createIfMissing creates obj unless it exists from an earlier run.
func createIfMissing(t *testing.T, obj client.Object) {
	t.Helper()
	if err := k8s.Create(ctx, obj); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("creating %T %s: %v", obj, obj.GetName(), err)
	}
}

func getServer(t *testing.T, name string) *v1alpha1.MinecraftServer {
	t.Helper()
	var s v1alpha1.MinecraftServer
	if err := k8s.Get(ctx, optest.Key(name), &s); err != nil {
		t.Fatal(err)
	}
	return &s
}

func acceptRoute(t *testing.T, name string) {
	t.Helper()
	var route gatewayv1alpha1.MinecraftRoute
	if err := k8s.Get(ctx, optest.Key(name), &route); err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	route.Status.Parents = []gatewayv1alpha1.RouteParentStatus{{
		ParentRef:      route.Spec.ParentRefs[0],
		ControllerName: gatewayv1alpha1.ControllerName,
		Conditions: []metav1.Condition{
			{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", LastTransitionTime: now, ObservedGeneration: route.Generation},
			{Type: "Programmed", Status: metav1.ConditionTrue, Reason: "Programmed", LastTransitionTime: now, ObservedGeneration: route.Generation},
			{Type: "ResolvedRefs", Status: metav1.ConditionTrue, Reason: "ResolvedRefs", LastTransitionTime: now, ObservedGeneration: route.Generation},
		}}}
	if err := k8s.Status().Update(ctx, &route); err != nil {
		t.Fatal(err)
	}
}

func templateHash(t *testing.T, name string) string {
	t.Helper()
	var sts appsv1.StatefulSet
	if err := k8s.Get(ctx, optest.Key(name), &sts); err != nil {
		t.Fatal(err)
	}
	return sts.Spec.Template.Annotations[server.AnnotationConfigHash]
}

// startPod simulates the StatefulSet controller and kubelet: it creates the
// server's Pod from the current template and reports it running and ready.
func startPod(t *testing.T, name string) {
	t.Helper()
	podWithReadiness(t, name, true)
}

func podWithReadiness(t *testing.T, name string, ready bool) *corev1.Pod {
	t.Helper()
	var sts appsv1.StatefulSet
	if err := k8s.Get(ctx, optest.Key(name), &sts); err != nil {
		t.Fatal(err)
	}
	pod, err := optest.StartServerPod(ctx, k8s, &sts, ready)
	if err != nil {
		t.Fatal(err)
	}
	return pod
}

func TestServerLifecycle(t *testing.T) {
	needEnvtest(t)
	name, cls := unique("life"), unique("lifecycle")
	fixtures(t, cls, false)
	createJavaGateway(t)
	srv := optest.NewServer(name, cls)
	mustCreate(t, srv)

	var firstHash string
	t.Run("provisions every object", func(t *testing.T) {
		eventually(t, "the server is provisioned", func() error {
			s := getServer(t, name)
			if s.Status.Phase != v1alpha1.ServerProvisioning || s.Status.AppliedGeneration != 1 || s.Status.Runtime == nil {
				return fmt.Errorf("status = %+v", s.Status)
			}
			if err := optest.ExpectCondition(s, v1alpha1.ServerConditionProgressing, metav1.ConditionTrue, "Provisioning"); err != nil {
				return err
			}
			if err := optest.ExpectCondition(s, v1alpha1.ServerConditionReady, metav1.ConditionFalse, "Provisioning"); err != nil {
				return err
			}
			return optest.ExpectCondition(s, v1alpha1.ServerConditionAccepted, metav1.ConditionTrue, "Accepted")
		})
		firstHash = templateHash(t, name)
		if !strings.Contains(strings.Join(getServer(t, name).Finalizers, ","), server.Finalizer) {
			t.Error("the server must carry the operator's finalizer")
		}
		var route gatewayv1alpha1.MinecraftRoute
		if err := k8s.Get(ctx, optest.Key(name), &route); err != nil {
			t.Fatal(err)
		}
		if route.Spec.Drain || len(route.Spec.Hostnames) != 1 {
			t.Errorf("route = %+v", route.Spec)
		}
	})

	t.Run("reports addresses once the gateway accepts the route", func(t *testing.T) {
		acceptRoute(t, name)
		eventually(t, "the server is routable", func() error {
			s := getServer(t, name)
			if len(s.Status.Addresses) != 1 || s.Status.Addresses[0].Port != 25565 {
				return fmt.Errorf("addresses = %+v", s.Status.Addresses)
			}
			return optest.ExpectCondition(s, v1alpha1.ServerConditionRoutable, metav1.ConditionTrue, "Routable")
		})
	})

	pod := podWithReadiness(t, name, false)
	t.Run("the container runs before Minecraft accepts joins", func(t *testing.T) {
		eventually(t, "the server is starting", func() error {
			s := getServer(t, name)
			if s.Status.Phase != v1alpha1.ServerStarting || s.Status.LastReadyTime != nil {
				return fmt.Errorf("phase %s, lastReadyTime %v", s.Status.Phase, s.Status.LastReadyTime)
			}
			return optest.ExpectCondition(s, v1alpha1.ServerConditionReady, metav1.ConditionFalse, "Starting")
		})
	})
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	pod.Status.Conditions[0].LastTransitionTime = metav1.Now()
	pod.Status.ContainerStatuses[0].Ready = true
	if err := k8s.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	t.Run("records the world once the server runs", func(t *testing.T) {
		eventually(t, "the server runs", func() error {
			s := getServer(t, name)
			if s.Status.Phase != v1alpha1.ServerRunning || s.Status.World == nil || s.Status.DataInitializedTime == nil {
				return fmt.Errorf("status = phase %s, world %+v", s.Status.Phase, s.Status.World)
			}
			if *s.Status.World != (v1alpha1.WorldStatus{SoftwareType: v1alpha1.SoftwarePaper, DataVersion: 4189}) {
				return fmt.Errorf("world = %+v", s.Status.World)
			}
			return optest.ExpectCondition(s, v1alpha1.ServerConditionDataInitialized, metav1.ConditionTrue, "Initialized")
		})
		var pvc corev1.PersistentVolumeClaim
		if err := k8s.Get(ctx, optest.Key(name+"-data"), &pvc); err != nil {
			t.Fatal(err)
		}
		if pvc.Annotations[workload.AnnotationWorldDataVersion] != "4189" || pvc.Annotations[workload.AnnotationDataInitializedTime] == "" {
			t.Errorf("the volume must carry the world record: %v", pvc.Annotations)
		}
	})

	t.Run("a running server keeps its configuration until a restart", func(t *testing.T) {
		update(t, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.Game = &v1alpha1.GameSettings{Hardcore: new(true)} })
		eventually(t, "the change waits for the next start", func() error {
			s := getServer(t, name)
			if s.Status.AppliedGeneration != 1 {
				return fmt.Errorf("appliedGeneration = %d, want 1", s.Status.AppliedGeneration)
			}
			return optest.ExpectCondition(s, v1alpha1.ServerConditionUpdatePending, metav1.ConditionTrue, v1alpha1.ServerReasonSpecChanged)
		})
		if got := templateHash(t, name); got != firstHash {
			t.Errorf("the Pod template changed under a running server")
		}

		update(t, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RestartRequest = "restart-1" })
		eventually(t, "the restart applies the change", func() error {
			s := getServer(t, name)
			if s.Status.ObservedRestartRequest != "restart-1" || s.Status.AppliedGeneration != s.Generation {
				return fmt.Errorf("observedRestartRequest = %q, appliedGeneration = %d of %d", s.Status.ObservedRestartRequest, s.Status.AppliedGeneration, s.Generation)
			}
			return optest.ExpectCondition(s, v1alpha1.ServerConditionUpdatePending, metav1.ConditionFalse, "UpToDate")
		})
		if templateHash(t, name) == firstHash {
			t.Error("the restart must roll out the new template")
		}
	})

	t.Run("a downgrade is held back", func(t *testing.T) {
		before := templateHash(t, name)
		update(t, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.Software.Version = "1.21.1" })
		eventually(t, "the downgrade is rejected", func() error {
			s := getServer(t, name)
			if len(s.Status.UnappliedFields) != 1 || s.Status.UnappliedFields[0].EffectiveValue != "Paper 1.21.4" {
				return fmt.Errorf("unappliedFields = %+v", s.Status.UnappliedFields)
			}
			return optest.ExpectCondition(s, v1alpha1.ServerConditionAccepted, metav1.ConditionFalse, v1alpha1.ServerReasonDowngradeRejected)
		})
		if templateHash(t, name) != before {
			t.Error("a rejected downgrade must not change the template")
		}
	})

	t.Run("stopping scales to zero and drains the route", func(t *testing.T) {
		if err := k8s.Get(ctx, optest.Key(name+"-0"), &corev1.Pod{}); err != nil {
			t.Fatalf("a running server must never be restarted twice for one request: %v", err)
		}
		update(t, srv, func(s *v1alpha1.MinecraftServer) { s.Spec.RunStrategy = v1alpha1.RunStopped })
		eventually(t, "the server stops", func() error {
			var sts appsv1.StatefulSet
			if err := k8s.Get(ctx, optest.Key(name), &sts); err != nil {
				return err
			}
			var route gatewayv1alpha1.MinecraftRoute
			if err := k8s.Get(ctx, optest.Key(name), &route); err != nil {
				return err
			}
			if *sts.Spec.Replicas != 0 || !route.Spec.Drain || route.Spec.Unavailable.MOTD != "Offline" || route.Spec.Unavailable.HoldTimeout != nil {
				return fmt.Errorf("replicas %d, drain %v, motd %q, hold %v", *sts.Spec.Replicas, route.Spec.Drain,
					route.Spec.Unavailable.MOTD, route.Spec.Unavailable.HoldTimeout)
			}
			if s := getServer(t, name); s.Status.Phase != v1alpha1.ServerStopping {
				return fmt.Errorf("phase = %s, want Stopping while the Pod exists", s.Status.Phase)
			}
			return nil
		})
		if err := k8s.Delete(ctx, pod, client.GracePeriodSeconds(0)); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the server is stopped", func() error {
			s := getServer(t, name)
			if s.Status.Phase != v1alpha1.ServerStopped || s.Status.LastStopTime == nil {
				return fmt.Errorf("phase = %s, lastStopTime = %v", s.Status.Phase, s.Status.LastStopTime)
			}
			return optest.ExpectCondition(s, v1alpha1.ServerConditionReady, metav1.ConditionFalse, "Stopped")
		})
	})

	t.Run("deletion removes the volume when no final backup is due", func(t *testing.T) {
		if err := k8s.Delete(ctx, srv); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the server is gone", func() error {
			if err := k8s.Get(ctx, optest.Key(name), &v1alpha1.MinecraftServer{}); !apierrors.IsNotFound(err) {
				return fmt.Errorf("server still exists: %v", err)
			}
			var pvc corev1.PersistentVolumeClaim
			err := k8s.Get(ctx, optest.Key(name+"-data"), &pvc)
			if apierrors.IsNotFound(err) || (err == nil && pvc.DeletionTimestamp != nil) {
				return nil
			}
			return fmt.Errorf("volume not deleted: %v", err)
		})
	})
}

// TestCRDDefaultsAgreeWithResolve checks that the API server's defaults
// resolve as resolve's own do: those cover objects written before a default
// existed.
func TestCRDDefaultsAgreeWithResolve(t *testing.T) {
	needEnvtest(t)
	name, cls := unique("defaults"), unique("defaults-class")
	fixtures(t, cls, false)
	srv := optest.NewServer(name, cls)
	srv.Spec.RunStrategy = ""
	omitted := srv.DeepCopy()
	mustCreate(t, srv)
	stored := getServer(t, name)
	if stored.Spec.JVM == nil || stored.Spec.JVM.HeapPercentage != 0 || stored.Spec.Resources == nil || stored.Spec.RunStrategy == "" {
		t.Fatalf("the API server did not default the spec: %+v", stored.Spec)
	}
	in := resolve.Input{Class: &v1alpha1.MinecraftServerClass{}, Catalog: &v1alpha1.MinecraftRuntimeCatalog{}}
	for _, obj := range []client.Object{in.Class, in.Catalog} {
		if err := k8s.Get(ctx, client.ObjectKey{Name: cls}, obj); err != nil {
			t.Fatal(err)
		}
	}
	in.Server = omitted
	want := resolve.Compute(in)
	in.Server = stored
	got := resolve.Compute(in)
	if want.Desired == nil || !want.Desired.Server.JVM.AdaptiveHeap || !equality.Semantic.DeepEqual(got, want) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		t.Errorf("resolved from the defaulted server:\n%s\nfrom the server as created:\n%s", g, w)
	}
}

// TestServerWatchesItsObjects checks the server controller's watches of its
// class and of the route, Service and ConfigMap it owns. Nothing else wakes
// a server without its class or Pod; the routed server settles during the
// other steps, so its own writes no longer wake it.
func TestServerWatchesItsObjects(t *testing.T) {
	needEnvtest(t)
	routed, routedClass := unique("routed"), unique("routed-class")
	fixtures(t, routedClass, false)
	createJavaGateway(t)
	mustCreate(t, optest.NewServer(routed, routedClass))
	eventually(t, "the route waits for the gateway", func() error {
		return optest.ExpectCondition(getServer(t, routed), v1alpha1.ServerConditionRoutable, metav1.ConditionFalse, v1alpha1.ServerReasonRouteNotAccepted)
	})

	name, cls := unique("watching"), unique("watching-class")
	srv := optest.NewServer(name, cls)
	srv.Spec.RunStrategy = v1alpha1.RunOnDemand
	mustCreate(t, srv)
	eventually(t, "the server waits for its class", func() error {
		s := getServer(t, name)
		if s.Status.Phase != v1alpha1.ServerPending {
			return fmt.Errorf("phase %s, want Pending", s.Status.Phase)
		}
		return optest.ExpectCondition(s, v1alpha1.ServerConditionAccepted, metav1.ConditionFalse, v1alpha1.ServerReasonClassNotFound)
	})
	if err := k8s.Get(ctx, optest.Key(name), &appsv1.StatefulSet{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no workload until the class exists, got %v", err)
	}
	mustCreate(t, &v1alpha1.MinecraftRuntimeCatalog{Name: cls,
		Spec: v1alpha1.MinecraftRuntimeCatalogSpec{Images: []v1alpha1.RuntimeImage{
			{Type: v1alpha1.SoftwarePaper, Version: "1.21.4", Image: optest.PaperImage, DataVersion: 4189},
		}}})
	mustCreate(t, &v1alpha1.MinecraftServerClass{Name: cls,
		Spec: v1alpha1.MinecraftServerClassSpec{CatalogName: v1alpha1.ObjectName(cls), Exposure: &v1alpha1.Exposure{Service: &v1alpha1.ExposureService{}}}})
	var svc corev1.Service
	eventually(t, "the server is provisioned once the class exists", func() error {
		if err := k8s.Get(ctx, optest.Key(name), &svc); err != nil {
			return err
		}
		return optest.ExpectCondition(getServer(t, name), v1alpha1.ServerConditionRoutable, metav1.ConditionFalse, v1alpha1.ServerReasonAddressPending)
	})

	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.7"}}
	if err := k8s.Status().Update(ctx, &svc); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the load balancer address is reported", func() error {
		if a := getServer(t, name).Status.Addresses; len(a) != 1 || a[0] != (v1alpha1.ServerAddress{Hostname: "203.0.113.7", Port: 25565}) {
			return fmt.Errorf("addresses = %+v", a)
		}
		return nil
	})

	cm := &corev1.ConfigMap{Namespace: "games", Name: server.ConfigName(srv, templateHash(t, name))}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(cm), cm); err != nil {
		t.Fatal(err)
	}
	deleted := cm.UID
	if err := k8s.Delete(ctx, cm); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the deleted configuration is written again", func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(cm), cm); err != nil {
			return err
		}
		if cm.UID == deleted {
			return errors.New("the deleted ConfigMap still exists")
		}
		return nil
	})

	acceptRoute(t, routed)
	eventually(t, "the server is routable once the gateway accepts its route", func() error {
		return optest.ExpectCondition(getServer(t, routed), v1alpha1.ServerConditionRoutable, metav1.ConditionTrue, "Routable")
	})
}

func createJavaGateway(t *testing.T) {
	t.Helper()
	createIfMissing(t, &gwapiv1.Gateway{
		Name: "minecraft", Namespace: optest.OperatorNamespace,
		Spec: gwapiv1.GatewaySpec{
			GatewayClassName: "qumine",
			Listeners:        []gwapiv1.Listener{{Name: "java", Port: 25565, Protocol: gatewayv1alpha1.ListenerProtocol}},
		},
	})
}
