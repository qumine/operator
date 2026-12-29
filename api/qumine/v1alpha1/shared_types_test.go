package v1alpha1

import "testing"

// A backup must be restorable with its saved versions on an approved successor
// image (same game, loader, build, data version and installation, new digest),
// and refused when anything real differs.
func TestRuntimeStatusSameInstallation(t *testing.T) {
	base := RuntimeStatus{
		Type: "Forge", Version: "1.7.10", DataVersion: 73,
		LoaderVersion: "10.13.4.1614", Build: "", InstallSHA256: "a1",
		Image: "ghcr.io/qumine/server@sha256:1111111111111111111111111111111111111111111111111111111111111111",
	}
	if !base.SameInstallation(base) {
		t.Fatal("a runtime must be the same installation as itself")
	}
	successor := base
	successor.Image = "ghcr.io/qumine/server@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	if !base.SameInstallation(successor) {
		t.Error("an image-only difference must be a compatible successor")
	}
	if !successor.SameInstallation(base) {
		t.Error("SameInstallation must be symmetric")
	}
	for name, mutate := range map[string]func(*RuntimeStatus){
		"type":          func(r *RuntimeStatus) { r.Type = "Fabric" },
		"version":       func(r *RuntimeStatus) { r.Version = "1.12.2" },
		"dataVersion":   func(r *RuntimeStatus) { r.DataVersion = 3465 },
		"loaderVersion": func(r *RuntimeStatus) { r.LoaderVersion = "14.23.5.2859" },
		"build":         func(r *RuntimeStatus) { r.Build = "42" },
		"installSHA256": func(r *RuntimeStatus) { r.InstallSHA256 = "b2" },
	} {
		other := successor
		mutate(&other)
		if base.SameInstallation(other) {
			t.Errorf("a %s difference must not be treated as a compatible successor", name)
		}
	}
}
