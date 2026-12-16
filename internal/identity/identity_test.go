package identity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeriveIsDeterministicAndSeedSeparated(t *testing.T) {
	a := &Identity{ID: "a", Seed: 12345}
	a.Derive()
	b := &Identity{ID: "b", Seed: 12345}
	b.Derive()
	if a.HardwareConcurrency != b.HardwareConcurrency || a.DeviceMemoryGB != b.DeviceMemoryGB ||
		a.FingerprintPreset != b.FingerprintPreset || a.WebGLVendor != b.WebGLVendor {
		t.Fatal("same seed produced different derivations — not deterministic")
	}

	c := &Identity{ID: "c", Seed: 987654321}
	c.Derive()
	if a.HardwareConcurrency == c.HardwareConcurrency && a.DeviceMemoryGB == c.DeviceMemoryGB &&
		a.FingerprintPreset == c.FingerprintPreset {
		t.Fatal("different seeds produced identical fingerprints — correlated identities")
	}
}

func TestDeriveNeverOverwritesExplicitValues(t *testing.T) {
	id := &Identity{ID: "pinned", Seed: 42, FingerprintPreset: PresetLinux,
		HardwareConcurrency: 2, DeviceMemoryGB: 64, Locale: "de-DE",
		Languages: []string{"de-DE", "de"}, WebGLVendor: "Vendor", WebGLRenderer: "Renderer"}
	id.Derive()
	if id.HardwareConcurrency != 2 || id.DeviceMemoryGB != 64 || id.Locale != "de-DE" ||
		id.WebGLVendor != "Vendor" || id.WebGLRenderer != "Renderer" || id.FingerprintPreset != PresetLinux {
		t.Fatalf("Derive overwrote explicit values: %+v", id)
	}
}

func TestExportImportRoundTrip(t *testing.T) {
	id := &Identity{ID: "round", Seed: 777}
	id.Derive()
	data, err := id.Export()
	if err != nil {
		t.Fatal(err)
	}
	back, err := Import(data)
	if err != nil {
		t.Fatal(err)
	}
	if back.ID != id.ID || back.Seed != id.Seed || back.HardwareConcurrency != id.HardwareConcurrency ||
		back.FingerprintPreset != id.FingerprintPreset || back.Locale != id.Locale {
		t.Fatalf("round trip mismatch:\n%+v\n%+v", id, back)
	}
}

func TestStoreSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(filepath.Join(dir, "identities"))
	if err != nil {
		t.Fatal(err)
	}
	id := &Identity{ID: "durable", Seed: 31337, Timezone: "America/Los_Angeles"}
	if err := store.Save(id); err != nil {
		t.Fatal(err)
	}
	// "Restart": fresh store over the same directory.
	reloaded, err := NewStore(filepath.Join(dir, "identities"))
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reloaded.Get("durable")
	if !ok {
		t.Fatal("identity lost across restart")
	}
	if got.Seed != 31337 || got.Timezone != "America/Los_Angeles" || got.HardwareConcurrency == 0 {
		t.Fatalf("reloaded identity mismatch: %+v", got)
	}
}

func TestStoreSkipsCorruptFiles(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&Identity{ID: "good", Seed: 1}); err != nil {
		t.Fatal(err)
	}
	// A corrupt file must not brick the store.
	writeFile(t, dir, "bad.json", "{not json")
	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.Get("good"); !ok {
		t.Fatal("valid identity lost due to corrupt neighbour")
	}
	if _, ok := reloaded.Get("bad"); ok {
		t.Fatal("corrupt file loaded as identity")
	}
}

func TestValidateRejectsBadIdentities(t *testing.T) {
	if err := (&Identity{Seed: 5}).Validate(); err == nil {
		t.Fatal("empty id accepted")
	}
	if err := (&Identity{ID: "x"}).Validate(); err == nil {
		t.Fatal("zero seed accepted")
	}
	if err := (&Identity{ID: "x", Seed: 1, FingerprintPreset: "plan9"}).Validate(); err == nil {
		t.Fatal("unknown preset accepted")
	}
}

func TestUACoherencePerPreset(t *testing.T) {
	cases := map[string]string{
		PresetMacOS:   "Macintosh",
		PresetLinux:   "X11; Linux",
		PresetWindows: "Windows NT",
	}
	for preset, token := range cases {
		id := &Identity{ID: "ua-" + preset, Seed: 9, FingerprintPreset: preset}
		ua := id.UAFor(0)
		if !strings.Contains(ua, token) {
			t.Fatalf("preset %s UA %q missing platform token %q", preset, ua, token)
		}
		if id.Platform() == "" {
			t.Fatalf("preset %s has no platform", preset)
		}
	}
	pinned := &Identity{ID: "pin", Seed: 9, UserAgent: "Mozilla/5.0 (Custom)"}
	if pinned.UAFor(0) != "Mozilla/5.0 (Custom)" {
		t.Fatal("explicit UA pin ignored")
	}
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
