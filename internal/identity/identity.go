// Package identity implements first-class browser identities (#338, keystone
// of the #88 IP-rotation epic): a named, seeded, exportable bundle of
// fingerprint, locale, state, and proxy bindings that sessions consume
// instead of hardcoded presets.
//
// The package is dependency-free by design: browserprofile, vision, captcha,
// and the routes layer all import it; it imports none of them.
package identity

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Presets are the coherent fingerprint shapes an identity can pin. "custom"
// leaves every field to explicit values or seed derivation.
const (
	PresetWindows = "windows"
	PresetMacOS   = "macos"
	PresetLinux   = "linux"
	PresetCustom  = "custom"
)

// Identity is one durable browser identity (#338). Seed drives every
// deterministic derivation, so the same identity always reproduces the same
// fingerprint; two identities with different seeds never correlate.
type Identity struct {
	ID                  string   `json:"id"`
	Seed                int64    `json:"seed"`
	FingerprintPreset   string   `json:"fingerprint_preset,omitempty"`
	UserAgent           string   `json:"user_agent,omitempty"` // explicit pin; "" derives from preset
	Locale              string   `json:"locale,omitempty"`
	Languages           []string `json:"languages,omitempty"`
	Timezone            string   `json:"timezone,omitempty"`
	HardwareConcurrency int      `json:"hardware_concurrency,omitempty"`
	DeviceMemoryGB      int      `json:"device_memory_gb,omitempty"`
	WebGLVendor         string   `json:"webgl_vendor,omitempty"`
	WebGLRenderer       string   `json:"webgl_renderer,omitempty"`
	CanvasProfile       string   `json:"canvas_profile,omitempty"`
	AudioProfile        string   `json:"audio_profile,omitempty"`
	FontsProfile        string   `json:"fonts_profile,omitempty"`
	ProxyBinding        string   `json:"proxy_binding,omitempty"` // pool endpoint ref; "" = direct
	// ProxyRotation (#340): per_request | per_session | per_identity | manual.
	// "" defers to the pool default. A non-empty ProxyBinding always means
	// manual pin regardless of this field.
	ProxyRotation    string    `json:"proxy_rotation,omitempty"`
	CookieJarFile    string    `json:"cookie_jar_file,omitempty"`
	StorageStateFile string    `json:"storage_state_file,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

// hardwareLadders mirror the seeded hardware tables in internal/vision
// (stealth.go CORES/MEMS) so identity-derived and stealth-derived values
// agree. Kept here as the canonical source; vision reads these.
var (
	HardwareCores = []int{4, 8, 8, 16, 16, 32}
	HardwareMemGB = []int{4, 8, 8, 16, 16, 32}
)

// presetPlatforms maps presets to the coherent (platform, UA fragment,
// languages, locale) bundles.
var presetPlatforms = map[string]struct {
	platform string
	langs    []string
	locale   string
	vendors  [][2]string // webgl vendor/renderer pairs
}{
	PresetWindows: {
		platform: "Windows", langs: []string{"en-US", "en"}, locale: "en-US",
		vendors: [][2]string{{"Google Inc. (Google)", "ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device)"}},
	},
	PresetMacOS: {
		platform: "macOS", langs: []string{"en-US", "en"}, locale: "en-US",
		vendors: [][2]string{{"Apple", "Apple GPU"}, {"Google Inc. (Apple)", "ANGLE (Apple, Apple M1 OpenGL engine)"}},
	},
	PresetLinux: {
		platform: "Linux", langs: []string{"en-US", "en"}, locale: "en-US",
		vendors: [][2]string{{"Google Inc. (Google)", "ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device)"}},
	},
}

// Derive fills every unset deterministic field from the seed. Already-set
// fields are never overwritten: explicit values always win over derivation.
func (id *Identity) Derive() {
	if id == nil {
		return
	}
	if id.CreatedAt.IsZero() {
		id.CreatedAt = time.Now().UTC()
	}
	h := seedHash(id.Seed)
	if strings.TrimSpace(id.FingerprintPreset) == "" {
		switch h % 3 {
		case 0:
			id.FingerprintPreset = PresetWindows
		case 1:
			id.FingerprintPreset = PresetMacOS
		default:
			id.FingerprintPreset = PresetLinux
		}
	}
	if id.HardwareConcurrency == 0 {
		// Modulo in uint64 space BEFORE the int conversion: h can exceed
		// MaxInt64, and int(h) alone would go negative (index panic).
		id.HardwareConcurrency = HardwareCores[int(h%uint64(len(HardwareCores)))]
	}
	if id.DeviceMemoryGB == 0 {
		id.DeviceMemoryGB = HardwareMemGB[int((h>>3)%uint64(len(HardwareMemGB)))]
	}
	bundle, ok := presetPlatforms[id.FingerprintPreset]
	if !ok || id.FingerprintPreset == PresetCustom {
		return
	}
	if len(id.Languages) == 0 {
		id.Languages = append([]string(nil), bundle.langs...)
	}
	if id.Locale == "" {
		id.Locale = bundle.locale
	}
	if id.WebGLVendor == "" || id.WebGLRenderer == "" {
		v := bundle.vendors[int((h/7)%uint64(len(bundle.vendors)))]
		if id.WebGLVendor == "" {
			id.WebGLVendor = v[0]
		}
		if id.WebGLRenderer == "" {
			id.WebGLRenderer = v[1]
		}
	}
}

// UAFor returns the user-agent string this identity advertises: the explicit
// pin when set, otherwise a coherent Chrome string for the preset platform.
// version is the Chrome major version the engine will actually run (#349
// derives it from the browser; callers pass 0 for the legacy default).
func (id *Identity) UAFor(version int) string {
	if id == nil {
		return ""
	}
	if pin := strings.TrimSpace(id.UserAgent); pin != "" {
		return pin
	}
	if version <= 0 {
		version = 155
	}
	switch id.FingerprintPreset {
	case PresetMacOS:
		return fmt.Sprintf("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36", version)
	case PresetLinux:
		return fmt.Sprintf("Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36", version)
	default: // windows + custom fall back to a Windows string
		return fmt.Sprintf("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36", version)
	}
}

// Platform returns the OS token this identity's UA advertises.
func (id *Identity) Platform() string {
	if id == nil {
		return ""
	}
	switch id.FingerprintPreset {
	case PresetMacOS:
		return "macOS"
	case PresetLinux:
		return "Linux"
	default:
		return "Windows"
	}
}

// AcceptLanguage renders the identity's language bundle for UA-CH headers.
func (id *Identity) AcceptLanguage() string {
	if id == nil || len(id.Languages) == 0 {
		return "en-US,en"
	}
	return strings.Join(id.Languages, ",")
}

// Validate rejects identities that cannot be stored or applied.
func (id *Identity) Validate() error {
	if strings.TrimSpace(id.ID) == "" {
		return fmt.Errorf("identity requires an id")
	}
	if id.Seed == 0 {
		return fmt.Errorf("identity %q requires a non-zero seed", id.ID)
	}
	switch id.FingerprintPreset {
	case "", PresetWindows, PresetMacOS, PresetLinux, PresetCustom:
	default:
		return fmt.Errorf("identity %q: unknown fingerprint_preset %q", id.ID, id.FingerprintPreset)
	}
	for _, lang := range id.Languages {
		if strings.TrimSpace(lang) == "" {
			return fmt.Errorf("identity %q: empty language entry", id.ID)
		}
	}
	return nil
}

// envelope is the versioned export shape (#338: identities export/import
// like #81 storage states and survive engine restarts).
type envelope struct {
	Version  int      `json:"version"`
	Kind     string   `json:"kind"`
	Identity Identity `json:"identity"`
}

// Export renders the versioned JSON envelope for this identity.
func (id *Identity) Export() ([]byte, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	env := envelope{Version: 1, Kind: "uiai.identity", Identity: *id}
	return json.MarshalIndent(env, "", "  ")
}

// Import parses an exported identity envelope. Version mismatches and wrong
// kinds are rejected rather than silently coerced.
func Import(data []byte) (*Identity, error) {
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("identity import: %w", err)
	}
	if env.Kind != "uiai.identity" {
		return nil, fmt.Errorf("identity import: kind %q, want uiai.identity", env.Kind)
	}
	if env.Version != 1 {
		return nil, fmt.Errorf("identity import: unsupported version %d", env.Version)
	}
	id := env.Identity
	if err := id.Validate(); err != nil {
		return nil, err
	}
	id.Derive()
	return &id, nil
}

// seedHash maps a seed to a stable 64-bit value (no crypto requirement; this
// drives cosmetic fingerprint choices, not secrets).
func seedHash(seed int64) uint64 {
	buf := make([]byte, 8)
	binary.LittleEndian.PutUint64(buf, uint64(seed))
	sum := sha256.Sum256(buf)
	return binary.LittleEndian.Uint64(sum[:8])
}
