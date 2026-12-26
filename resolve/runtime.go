package resolve

import (
	"cmp"
	"reflect"
	"slices"

	"k8s.io/utils/ptr"

	v1alpha1 "github.com/qumine/operator/api/qumine/v1alpha1"
	runtimev1 "github.com/qumine/operator/api/runtime/v1"
)

// The qumine.io types map to the runtime/v1 wire types here.

func runtimeOf(rt v1alpha1.RuntimeStatus) runtimev1.Runtime {
	return runtimev1.Runtime{Type: runtimev1.SoftwareType(rt.Type), Version: string(rt.Version), Image: rt.Image, DataVersion: rt.DataVersion,
		LoaderVersion: rt.LoaderVersion, Build: rt.Build, InstallSHA256: rt.InstallSHA256}
}

// RuntimeStatus is rt as statuses record it.
func RuntimeStatus(rt runtimev1.Runtime) v1alpha1.RuntimeStatus {
	return v1alpha1.RuntimeStatus{Type: v1alpha1.SoftwareType(rt.Type), Version: v1alpha1.GameVersion(rt.Version), Image: rt.Image,
		DataVersion: rt.DataVersion, LoaderVersion: rt.LoaderVersion, Build: rt.Build, InstallSHA256: rt.InstallSHA256}
}

func softwareOf(sw v1alpha1.Software) runtimev1.Software {
	return runtimev1.Software{Type: runtimev1.SoftwareType(sw.Type), Version: string(sw.Version), Build: sw.Build, BuildSHA256: sw.BuildSHA256, LoaderVersion: sw.LoaderVersion}
}

func propertiesOf(props []v1alpha1.ServerProperty) []runtimev1.Property {
	var out []runtimev1.Property
	for _, p := range props {
		out = append(out, runtimev1.Property{Name: p.Name, Value: p.Value})
	}
	return out
}

func addonsOf(addons []v1alpha1.Addon) []runtimev1.Addon {
	var out []runtimev1.Addon
	for _, a := range addons {
		out = append(out, runtimev1.Addon{Name: a.Name, Kind: runtimev1.AddonKind(a.Kind), URL: string(a.URL), Checksum: string(a.Checksum)})
	}
	return out
}

// modpackOf sorts exclude, a set, so that its order changes neither the
// configuration nor its hash.
func modpackOf(mp *v1alpha1.Modpack) *runtimev1.Modpack {
	if mp == nil {
		return nil
	}
	// Preserve the existing JSON and content hash for Modrinth, including
	// when a client explicitly names the default format.
	out := &runtimev1.Modpack{URL: string(mp.URL), Checksum: string(mp.Checksum), File: mp.File}
	if mp.Format != "Modrinth" {
		out.Format = mp.Format
	}
	for _, p := range mp.Exclude {
		out.Exclude = append(out.Exclude, string(p))
	}
	slices.Sort(out.Exclude)
	return out
}

// SameModpack reports whether a and b install the same pack the same way.
func SameModpack(a, b *runtimev1.Modpack) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Format == b.Format && a.File == b.File && a.URL == b.URL && a.Checksum == b.Checksum && slices.Equal(a.Exclude, b.Exclude)
}

func systemPropertiesOf(props []v1alpha1.SystemProperty) []runtimev1.SystemProperty {
	var out []runtimev1.SystemProperty
	for _, p := range props {
		out = append(out, runtimev1.SystemProperty{Name: p.Name, Value: p.Value})
	}
	return out
}

// bootstrapOf is nil for a backup source, which a restore Job fills before
// the server starts.
func bootstrapOf(ds *v1alpha1.DataSource) *runtimev1.Bootstrap {
	if ds == nil || ds.Backup != nil {
		return nil
	}
	b := &runtimev1.Bootstrap{}
	if nw := ds.NewWorld; nw != nil {
		b.NewWorld = &runtimev1.NewWorld{Seed: nw.Seed, LevelType: nw.LevelType, GeneratorSettings: nw.GeneratorSettings,
			GenerateStructures: nw.GenerateStructures}
	}
	if a := ds.Archive; a != nil {
		b.Archive = &runtimev1.Archive{URL: string(a.URL), Checksum: string(a.Checksum)}
	}
	return b
}

// Access is the access file of srv. Its generation is srv's, unless live,
// the access file last written (nil when there is none), lists the same:
// then live's generation stays, so a change outside spec.access (a restart
// request, a MOTD, a start) never makes the runtime re-assert the lists over
// in-game changes. A live file without a generation, from an operator before
// generations, takes srv's.
func Access(srv *v1alpha1.MinecraftServer, live *runtimev1.Access) runtimev1.Access {
	a := accessLists(srv)
	a.Generation = srv.Generation
	if live != nil && live.Generation != 0 {
		lists := *live
		lists.Generation = a.Generation
		if reflect.DeepEqual(lists, a) {
			a.Generation = live.Generation
		}
	}
	return a
}

func accessLists(srv *v1alpha1.MinecraftServer) runtimev1.Access {
	var a runtimev1.Access
	if b := srv.Spec.BedrockAccess; b != nil {
		a.Bedrock = bedrockLists(b)
	}
	acc := srv.Spec.Access
	if acc == nil {
		return a
	}
	for _, o := range acc.Operators {
		a.Operators = append(a.Operators, runtimev1.Operator{UUID: o.UUID, Name: string(o.Name), Level: cmp.Or(o.Level, 4),
			BypassesPlayerLimit: o.BypassesPlayerLimit})
	}
	if al := acc.Allowlist; al != nil {
		a.Allowlist = &runtimev1.Allowlist{Enabled: al.Enabled, Enforce: ptr.Deref(al.Enforce, true)}
		for _, p := range al.Players {
			a.Allowlist.Players = append(a.Allowlist.Players, runtimev1.Player{Name: string(p.Name), UUID: p.UUID})
		}
	}
	return a
}

func bedrockLists(b *v1alpha1.BedrockAccess) *runtimev1.BedrockAccess {
	a := &runtimev1.BedrockAccess{}
	for _, o := range b.Operators {
		a.Operators = append(a.Operators, runtimev1.BedrockPlayer{XUID: string(o.XUID), Name: string(o.Name)})
	}
	if al := b.Allowlist; al != nil {
		a.Allowlist = &runtimev1.BedrockAllowlist{Enabled: al.Enabled}
		for _, p := range al.Players {
			a.Allowlist.Players = append(a.Allowlist.Players, runtimev1.BedrockPlayer{XUID: string(p.XUID), Name: string(p.Name)})
		}
	}
	return a
}
