//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

// Reuse the shared world name so the helpers that target it (setRunStrategy)
// operate on this server.
const (
	wb     = world
	wbHost = worldHost
)

var fabric = v1alpha1.Software{Type: v1alpha1.SoftwareFabric, Version: "1.21.1"}

func (c *cluster) podImage(name string) string {
	c.t.Helper()
	var pod corev1.Pod
	c.get(name+"-0", &pod, gamesNS)
	return pod.Spec.Containers[0].Image
}

// catalogImage is the default catalog's current image for the software.
func (c *cluster) catalogImage(sw v1alpha1.Software) string {
	c.t.Helper()
	var cat v1alpha1.MinecraftRuntimeCatalog
	c.get("default", &cat, "")
	for _, img := range cat.Spec.Images {
		if img.Type == sw.Type && img.Version == sw.Version {
			return img.Image
		}
	}
	c.t.Fatalf("no catalog image for %s %s", sw.Type, sw.Version)
	return ""
}

// bumpCatalogToV092 applies the real v0.9.2 release catalog (its path in
// CATALOG_V092), so every runtime image moves to its v0.9.2 successor digest,
// exactly as the production rollout did.
func (c *cluster) bumpCatalogToV092() {
	c.t.Helper()
	raw, err := os.ReadFile(os.Getenv("CATALOG_V092"))
	if err != nil {
		c.t.Fatalf("set CATALOG_V092 to the v0.9.2 catalog.yaml: %v", err)
	}
	var next v1alpha1.MinecraftRuntimeCatalog
	if err := yaml.Unmarshal(raw, &next); err != nil {
		c.t.Fatal(err)
	}
	var cat v1alpha1.MinecraftRuntimeCatalog
	c.get("default", &cat, "")
	cat.Spec = next.Spec
	if err := c.Update(c.t.Context(), &cat); err != nil {
		c.t.Fatal(err)
	}
}

// loaderServer is a fixed-loader server (the modded case this fix is for).
// Fabric is a resolved runtime, so this also exercises the verified-installation
// gate. Kept always-on and off Bedrock to keep the scenario focused.
func loaderServer() *v1alpha1.MinecraftServer {
	s := newServer(wb, wbHost, true)
	s.Spec.Software = v1alpha1.Software{Type: v1alpha1.SoftwareFabric, Version: "1.21.1"}
	s.Spec.Bedrock = nil
	s.Spec.RunStrategy = v1alpha1.RunAlways
	s.Spec.IdleTimeout = nil
	return s
}

// TestRecoverAcrossImageUpgrade is the whole way back: a Fabric world backed up
// on the v0.9.1 images, the catalog moved to v0.9.2, then recovered with its
// saved versions (spec.recovery — the backend's path) onto the successor image,
// world intact.
//
// It is the before/after control for the fix. With Operator v0.12.0
// (EXPECT_RECOVERY=refused) the recovery must be refused at the
// verified-installation gate, because the catalog image differs from the
// backup's. With v0.12.1 the same recovery must complete, because the image is
// an approved successor (same game, loader, build, data version, installation).
// A genuine mismatch is refused — that narrowness is proven at the controller
// level in restore/scenario_test.go, where a dataVersion revert (forbidden on a
// live catalog by the monotonicity webhook) is not needed.
func TestRecoverAcrossImageUpgrade(t *testing.T) {
	if os.Getenv("ACCEPT_MINECRAFT_EULA") != "true" {
		t.Skip("review https://aka.ms/MinecraftEULA and set ACCEPT_MINECRAFT_EULA=true if you accept it")
	}
	c := connect(t)
	install(c)
	step := func(name string, f func(c *cluster)) {
		t.Helper()
		if !t.Run(name, func(t *testing.T) { f(c.with(t)) }) {
			t.FailNow()
		}
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("last server log:\n%s", c.logs(wb, "--tail=80"))
		}
	})

	// A failed run leaves the cluster for inspection; start from a clean slate.
	t.Cleanup(func() {
		for _, o := range []client.Object{
			&v1alpha1.MinecraftServer{Namespace: gamesNS, Name: wb},
		} {
			_ = c.Delete(t.Context(), o)
		}
	})
	good := &v1alpha1.MinecraftBackup{Namespace: gamesNS, Name: "wb-good", Spec: v1alpha1.MinecraftBackupSpec{ServerName: wb}}
	var oldImage string

	step("a Fabric world starts on the v0.9.1 catalog", func(c *cluster) {
		c.create(loaderServer())
		c.waitPhase(wb, v1alpha1.ServerRunning, startLimit)
		oldImage = c.podImage(wb)
		if oldImage != c.catalogImage(fabric) {
			c.t.Fatalf("server image %s is not the catalog's %s", oldImage, c.catalogImage(fabric))
		}
		c.mark(wb, "pre-upgrade")
	})

	step("a backup completes on the old image", func(c *cluster) {
		c.create(good)
		c.waitFor(10*time.Minute, "backup", func() (bool, string) {
			c.get(good.Name, good, gamesNS)
			if good.Status.Phase == v1alpha1.OperationFailed {
				c.t.Fatalf("backup failed: %+v", good.Status.Conditions)
			}
			return good.Status.Phase == v1alpha1.OperationCompleted, fmt.Sprintf("%+v", good.Status)
		})
		if good.Status.Runtime == nil || good.Status.Runtime.Image != oldImage {
			c.t.Fatalf("backup did not record the v0.9.1 runtime: %+v", good.Status.Runtime)
		}
	})

	step("the catalog moves to v0.9.2", func(c *cluster) {
		c.bumpCatalogToV092()
	})

	// EXPECT_RECOVERY=refused for the Operator v0.12.0 control (must refuse the
	// successor); anything else for v0.12.1 (must succeed).
	wantRefused := os.Getenv("EXPECT_RECOVERY") == "refused"

	step("recover with saved versions across the image change", func(c *cluster) {
		// Trigger the Operator's saved-versions recovery — what the backend does
		// — not an ordinary restore. The real agent runs the content check and
		// the safety backup, then the restore.
		c.recover(wb, "recover", good)
		if wantRefused {
			c.waitFor(10*time.Minute, "recovery refused by Operator v0.12.0", func() (bool, string) {
				st := c.server(wb).Status.Recovery
				return st != nil && st.Phase == v1alpha1.OperationFailed, fmt.Sprintf("%+v", st)
			})
			c.t.Logf("refusal message: %q", c.server(wb).Status.Recovery.Message)
			// The world must be untouched: it still runs under RequireExisting.
			c.clearRecovery(wb)
			c.setRunStrategy(v1alpha1.RunAlways)
			c.waitPhase(wb, v1alpha1.ServerRunning, startLimit)
			c.expectMark(wb, "pre-upgrade")
			return
		}
		c.waitFor(20*time.Minute, "recovery completed on the successor image", func() (bool, string) {
			st := c.server(wb).Status.Recovery
			if st != nil && st.Phase == v1alpha1.OperationFailed {
				c.t.Fatalf("recovery refused a valid successor: %+v", st)
			}
			return st != nil && st.Phase == v1alpha1.OperationCompleted, fmt.Sprintf("%+v", st)
		})
		c.t.Logf("completion message: %q", c.server(wb).Status.Recovery.Message)
		c.waitPhase(wb, v1alpha1.ServerRunning, startLimit)
		c.expectMark(wb, "pre-upgrade")
		img := c.podImage(wb)
		if img == oldImage || img != c.catalogImage(fabric) {
			c.t.Fatalf("recovered world not on the v0.9.2 successor image: old %s, now %s, catalog %s", oldImage, img, c.catalogImage(fabric))
		}
	})
}

// recover asks the Operator to recover the server from a backup with its saved
// versions (the backend's path), identified by name.
func (c *cluster) recover(server, name string, backup *v1alpha1.MinecraftBackup) {
	c.t.Helper()
	var srv v1alpha1.MinecraftServer
	c.get(server, &srv, gamesNS)
	srv.Spec.Recovery = &v1alpha1.RecoveryRequest{Name: v1alpha1.ObjectName(name),
		Backup: &v1alpha1.LocalBackupReference{Name: v1alpha1.ObjectName(backup.Name), UID: v1alpha1.UID(backup.UID)}}
	if err := c.Update(c.t.Context(), &srv); err != nil {
		c.t.Fatal(err)
	}
}

func (c *cluster) clearRecovery(server string) {
	c.t.Helper()
	var srv v1alpha1.MinecraftServer
	c.get(server, &srv, gamesNS)
	srv.Spec.Recovery = nil
	if err := c.Update(c.t.Context(), &srv); err != nil {
		c.t.Fatal(err)
	}
}
