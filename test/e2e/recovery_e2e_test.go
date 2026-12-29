//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
)

// Reuse the shared world name so the helpers that target it (setRunStrategy)
// operate on this server.
const (
	wb     = world
	wbHost = worldHost
	// preBackup is the marker saved in the backup. postBackup is written to the
	// live world after the backup, so a successful recovery that brings preBackup
	// back proves the saved world actually replaced the live one, and a refused
	// recovery that leaves postBackup proves the live world was untouched.
	preBackup  = "pre-upgrade"
	postBackup = "post-backup"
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

// loaderServer is the directly-pinned modded case: the catalog carries this
// Fabric loader, so recovery resolves straight from the catalog. Kept always-on
// and off Bedrock to keep the scenario focused.
func loaderServer() *v1alpha1.MinecraftServer {
	s := newServer(wb, wbHost, true)
	s.Spec.Software = fabric
	s.Spec.Bedrock = nil
	s.Spec.RunStrategy = v1alpha1.RunAlways
	s.Spec.IdleTimeout = nil
	return s
}

// resolvedServer pins a Fabric loader the catalog does not carry, so the
// runtime must be resolved upstream and its installation verified by a Job.
// This is the path that exercises the operator's verified-installation gate,
// which the directly-pinned loaderServer does not reach.
func resolvedServer() *v1alpha1.MinecraftServer {
	s := loaderServer()
	s.Spec.Software.LoaderVersion = "0.16.14"
	return s
}

// requireRecoveryScenario gates the way-back scenarios behind an explicit
// opt-in. They create games/world and apply a whole replacement catalog, so
// they must never run in the default Dev Release suite: it supplies no
// CATALOG_V092 and leaves a games/world behind from TestWorld, which would
// collide with the server these create.
func requireRecoveryScenario(t *testing.T) {
	t.Helper()
	if os.Getenv("ACCEPT_MINECRAFT_EULA") != "true" {
		t.Skip("review https://aka.ms/MinecraftEULA and set ACCEPT_MINECRAFT_EULA=true if you accept it")
	}
	if os.Getenv("CATALOG_V092") == "" {
		t.Skip("set CATALOG_V092 to the v0.9.2 catalog.yaml to run the recovery scenario")
	}
}

// Each recovery scenario below drives games/world and moves the whole catalog
// to v0.9.2, so they are NOT isolated from one another: run each on its own
// fresh cluster (one -run at a time), never both in the same invocation, or the
// second starts on the already-upgraded catalog. requireRecoveryScenario keeps
// them out of the default suite.

// TestRecoverAcrossImageUpgrade is the whole way back for a directly-pinned
// Fabric world: backed up on the v0.9.1 catalog, the catalog moved to v0.9.2,
// then recovered with its saved versions (spec.recovery — the backend's path)
// onto the successor image.
//
// It is the before/after control for the fix. With Operator v0.12.0
// (EXPECT_RECOVERY=refused) recoveryCandidate refuses because the catalog image
// differs from the backup's, with that exact message. With v0.12.1 the same
// recovery completes, because the image is an approved successor, and the saved
// world comes back (the postBackup marker is replaced by preBackup).
func TestRecoverAcrossImageUpgrade(t *testing.T) {
	requireRecoveryScenario(t)
	connect(t).with(t).wayBack(loaderServer())
}

// TestRecoverResolvedAcrossImageUpgrade is the way back for an upstream-resolved
// Fabric world (a pinned loader the catalog does not carry). Because the runtime
// is resolved, v0.12.1 runs the verification Job and compares the verified
// installation against the backup, so this case exercises the
// verified-installation gate that the directly-pinned case never reaches.
// Operator v0.12.0 still refuses earlier, at the image comparison in
// recoveryCandidate, with the same image-mismatch message as the direct case.
func TestRecoverResolvedAcrossImageUpgrade(t *testing.T) {
	requireRecoveryScenario(t)
	connect(t).with(t).wayBack(resolvedServer())
}

// wayBack runs the whole return for srv and asserts the outcome. With
// EXPECT_RECOVERY=refused (the Operator v0.12.0 control) the recovery must fail
// and leave the live world (postBackup) untouched; otherwise it must complete
// onto the v0.9.2 successor image and bring the saved world (preBackup) back.
func (c *cluster) wayBack(srv *v1alpha1.MinecraftServer) {
	t := c.t
	install(c)
	wantRefused := os.Getenv("EXPECT_RECOVERY") == "refused"
	// v0.12.0 compares the catalog image to the backup's before anything else,
	// so both the direct and the resolved case are refused with this message.
	const refusalMessage = "The catalog no longer offers the exact runtime image saved with this world."
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("last server log:\n%s", c.logs("--tail=80"))
		}
		// t.Context() is already cancelled once cleanup runs; use a fresh one.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = c.Delete(ctx, &v1alpha1.MinecraftServer{Namespace: gamesNS, Name: wb})
	})
	good := &v1alpha1.MinecraftBackup{Namespace: gamesNS, Name: "wb-good", Spec: v1alpha1.MinecraftBackupSpec{ServerName: wb}}

	c.create(srv)
	c.waitPhase(wb, v1alpha1.ServerRunning, startLimit)
	oldImage := c.podImage(wb)
	if oldImage != c.catalogImage(fabric) {
		t.Fatalf("server image %s is not the catalog's %s", oldImage, c.catalogImage(fabric))
	}
	c.mark(preBackup)

	c.create(good)
	c.waitFor(10*time.Minute, "backup", func() (bool, string) {
		c.get(good.Name, good, gamesNS)
		if good.Status.Phase == v1alpha1.OperationFailed {
			t.Fatalf("backup failed: %+v", good.Status.Conditions)
		}
		return good.Status.Phase == v1alpha1.OperationCompleted, fmt.Sprintf("%+v", good.Status)
	})
	if good.Status.Runtime == nil || good.Status.Runtime.Image != oldImage {
		t.Fatalf("backup did not record the v0.9.1 runtime: %+v", good.Status.Runtime)
	}
	// Change the live world after the backup, so the recovery outcome is provable.
	c.mark(postBackup)

	c.bumpCatalogToV092()
	c.recover(wb, "recover", good)

	if wantRefused {
		c.waitFor(10*time.Minute, "recovery refused by Operator v0.12.0", func() (bool, string) {
			st := c.server(wb).Status.Recovery
			return st != nil && st.Phase == v1alpha1.OperationFailed, fmt.Sprintf("%+v", st)
		})
		if msg := c.server(wb).Status.Recovery.Message; msg != refusalMessage {
			t.Fatalf("refusal message %q, want %q", msg, refusalMessage)
		}
		// The live world must be untouched: it still runs and still shows the
		// marker written after the backup, never the saved one.
		c.clearRecovery(wb)
		c.setRunStrategy(v1alpha1.RunAlways)
		c.waitPhase(wb, v1alpha1.ServerRunning, startLimit)
		c.expectMark(postBackup)
		return
	}

	c.waitFor(20*time.Minute, "recovery completed on the successor image", func() (bool, string) {
		st := c.server(wb).Status.Recovery
		if st != nil && st.Phase == v1alpha1.OperationFailed {
			t.Fatalf("recovery refused a valid successor: %+v", st)
		}
		return st != nil && st.Phase == v1alpha1.OperationCompleted, fmt.Sprintf("%+v", st)
	})
	c.waitPhase(wb, v1alpha1.ServerRunning, startLimit)
	// The saved world came back: the marker from before the backup, not the one
	// written to the live world afterwards.
	c.expectMark(preBackup)
	img := c.podImage(wb)
	if img == oldImage || img != c.catalogImage(fabric) {
		t.Fatalf("recovered world not on the v0.9.2 successor image: old %s, now %s, catalog %s", oldImage, img, c.catalogImage(fabric))
	}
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
