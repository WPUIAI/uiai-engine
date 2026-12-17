// Package server wires up the HTTP server and all route modules.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/ai"
	"github.com/WPUIAI/uiai-engine/internal/auth"
	"github.com/WPUIAI/uiai-engine/internal/buildinfo"
	captchaPkg "github.com/WPUIAI/uiai-engine/internal/captcha"
	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/credits"
	"github.com/WPUIAI/uiai-engine/internal/desktop"
	"github.com/WPUIAI/uiai-engine/internal/epwadelivery"
	"github.com/WPUIAI/uiai-engine/internal/evidenceartifact"
	"github.com/WPUIAI/uiai-engine/internal/evidenceregistry"
	"github.com/WPUIAI/uiai-engine/internal/identity"
	"github.com/WPUIAI/uiai-engine/internal/intelligence"
	"github.com/WPUIAI/uiai-engine/internal/license"
	"github.com/WPUIAI/uiai-engine/internal/media"
	"github.com/WPUIAI/uiai-engine/internal/observability"
	"github.com/WPUIAI/uiai-engine/internal/privatectx"
	"github.com/WPUIAI/uiai-engine/internal/proxypool"
	"github.com/WPUIAI/uiai-engine/internal/ratelimit"
	"github.com/WPUIAI/uiai-engine/internal/routes"
	"github.com/WPUIAI/uiai-engine/internal/storage"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// startTime tracks when the engine was created (for /health uptime).
var startTime = time.Now()

// Engine is the main server instance.
type Engine struct {
	cfg               *config.Config
	router            chi.Router
	server            *http.Server
	auth              *auth.Authenticator
	ai                *ai.Provider
	credits           *credits.Service
	limiter           *ratelimit.Limiter
	usage             *storage.UsageStore
	vision            vision.PoolSource
	sessions          *vision.SessionManager
	presenter         desktop.DesktopPresenter
	mediaJobs         *media.JobStore
	captcha           *captchaPkg.Solver
	identities        *identity.Store       // #338 first-class browser identities
	privateCtx        *privatectx.Admission // #333 provider-auth capacity in isolated contexts
	evidenceArtifacts *evidenceartifact.Store
	evidenceRegistry  *evidenceregistry.Manager
	evidenceSync      *evidenceregistry.ContinuousSync
	attachRegistry    *vision.AttachRegistry
}

// New creates a new Engine with all routes wired.
func New(cfg *config.Config) *Engine {
	r := chi.NewRouter()

	// Global middleware
	r.Use(middleware.RequestID)
	r.Use(errorRecovery)
	r.Use(middleware.Compress(5))
	r.Use(routes.CostMiddleware)         // C-010-05        // gzip compression — reduces transfer size for JSON + screenshot data
	r.Use(maxBodySize(10 * 1024 * 1024)) // 10MB max request body
	r.Use(requestLogger)
	r.Use(corsMiddleware(cfg))

	authenticator := auth.New(cfg)
	aiProvider := ai.NewProvider(cfg)
	creditSvc := credits.New(cfg)
	limiter := ratelimit.New(cfg)
	usage := storage.NewUsageStore(cfg.Storage.DataDir, cfg.Storage.UsageFile)

	// Captcha solver — uses AI provider + session API. Built before the
	// vision pool so the pool can inherit the stealth fingerprint patch.
	captchaCfg := captchaPkg.DefaultCaptchaConfig()
	// Merge proxy config from config.yaml
	captchaCfg.Proxy.Enabled = cfg.Captcha.Proxy.Enabled
	captchaCfg.Proxy.LocalIPs = cfg.Captcha.Proxy.LocalIPs
	captchaCfg.Proxy.Proxies = cfg.Captcha.Proxy.Proxies
	if cfg.Captcha.Proxy.Strategy != "" {
		captchaCfg.Proxy.Strategy = cfg.Captcha.Proxy.Strategy
	}
	if cfg.Captcha.Proxy.MaxConcurrentPerIP > 0 {
		captchaCfg.Proxy.MaxConcurrentPerIP = cfg.Captcha.Proxy.MaxConcurrentPerIP
	}
	if cfg.Captcha.Proxy.CooldownMinutes > 0 {
		captchaCfg.Proxy.CooldownMinutes = cfg.Captcha.Proxy.CooldownMinutes
	}
	if cfg.Captcha.Proxy.HealthFile != "" {
		captchaCfg.Proxy.HealthFile = cfg.Captcha.Proxy.HealthFile
	}
	if cfg.Captcha.Proxy.HealthProbeURL != "" {
		captchaCfg.Proxy.HealthProbeURL = cfg.Captcha.Proxy.HealthProbeURL
	}
	if cfg.Captcha.Proxy.HealthProbeSeconds > 0 {
		captchaCfg.Proxy.HealthProbeSeconds = cfg.Captcha.Proxy.HealthProbeSeconds
	}
	if cfg.Captcha.Proxy.MaxRetries > 0 {
		captchaCfg.Proxy.MaxRetries = cfg.Captcha.Proxy.MaxRetries
	}
	// #298: apply captcha.stats from config.yaml (previously parsed but never
	// applied) and default the log file into storage.data_dir instead of a
	// hard-coded /var/log path, so a fresh start on any OS writes only inside
	// its data directory unless the operator sets an explicit log_file.
	if cfg.Captcha.Stats != nil {
		if v, ok := cfg.Captcha.Stats["enabled"].(bool); ok {
			captchaCfg.Stats.Enabled = v
		}
		if v, ok := cfg.Captcha.Stats["log_file"].(string); ok && v != "" {
			captchaCfg.Stats.LogFile = v
		}
	}
	if captchaCfg.Stats.LogFile == "" {
		captchaCfg.Stats.LogFile = filepath.Join(cfg.Storage.DataDir, "captcha-stats.jsonl")
	}
	if cfg.Captcha.DefaultProvider != "" {
		captchaCfg.DefaultProvider = cfg.Captcha.DefaultProvider
	}
	if cfg.Captcha.DefaultModel != "" {
		captchaCfg.DefaultModel = cfg.Captcha.DefaultModel
	}
	// Merge stealth config from config.yaml.
	if v, ok := cfg.Captcha.Stealth["patch_webdriver"].(bool); ok {
		captchaCfg.Stealth.PatchWebdriver = v
	}
	if v, ok := cfg.Captcha.Stealth["random_user_agent"].(bool); ok {
		captchaCfg.Stealth.RandomUserAgent = v
	}
	if v, ok := cfg.Captcha.Stealth["apply_to_sessions"].(bool); ok {
		captchaCfg.Stealth.ApplyToSessions = v
	}
	if v, ok := cfg.Captcha.Stealth["timezone"].(string); ok {
		if tz := strings.TrimSpace(v); tz != "" {
			if _, err := time.LoadLocation(tz); err == nil {
				captchaCfg.Stealth.Timezone = tz
			}
		}
	}
	if v, ok := cfg.Captcha.Stealth["user_agents"].([]any); ok {
		captchaCfg.Stealth.UserAgents = nil
		for _, ua := range v {
			if s, ok := ua.(string); ok && s != "" {
				captchaCfg.Stealth.UserAgents = append(captchaCfg.Stealth.UserAgents, s)
			}
		}
	}
	// Pool-session stealth — #351: stealth is ON by default for agent browsers.
	// apply_to_sessions defaults to true; opt out with apply_to_sessions: false
	// for deterministic mode (raw fingerprint).
	poolStealth := vision.StealthFromYAML(vision.StealthWithShippedDefaults(cfg.Captcha.Stealth))
	captchaSolver := captchaPkg.NewSolver(aiProvider, captchaCfg)

	// Vision pool (Rod/Chromium) — optional, degrades gracefully.
	// vision.browsers > 1 starts independent Chromium processes inside this worker.
	var visionPool vision.PoolSource
	if !cfg.Server.DisableVision {
		browsers := cfg.Vision.Browsers
		if browsers <= 0 {
			browsers = 1
		}
		pages := cfg.Vision.PoolPages
		if pages <= 0 {
			pages = cfg.Server.VisionPoolSize
		}
		if pages <= 0 {
			pages = cfg.Vision.PoolSize
		}
		poolConfig := vision.PoolConfig{
			MaxPages:         pages,
			AllowPrivateURLs: cfg.Vision.AllowPrivateURLs,
			Headless:         cfg.Vision.Headless,
			WebMCP:           cfg.Vision.WebMCP,
			WindowSize:       cfg.Vision.WindowSize,
			Locale:           cfg.Vision.Locale,
			Timezone:         cfg.Vision.Timezone,
			Stealth:          poolStealth,
		}
		if browsers == 1 {
			p, err := vision.NewPoolWithConfig(poolConfig)
			if err != nil {
				log.Printf("[vision] WARNING: Pool init failed: %v (screenshot/share will return 503)", err)
			} else {
				visionPool = p
			}
		} else {
			cfgs := make([]vision.PoolConfig, browsers)
			for i := range cfgs {
				cfgs[i] = poolConfig
			}
			mp, err := vision.NewMultiPool(cfgs)
			if err != nil {
				log.Printf("[vision] WARNING: MultiPool init failed: %v (screenshot/share will return 503)", err)
			} else {
				visionPool = mp
				log.Printf("[vision] multi-pool enabled (browsers=%d, pages_per_browser=%d)", browsers, pages)
			}
		}
	}

	// Auth middleware on all /api/* except health/status
	r.Use(authenticator.Middleware)

	// Media job store + periodic cleanup
	mediaJobs := media.NewJobStore(cfg.Storage.DataDir)
	evidenceRegistry, err := evidenceregistry.NewManager(filepath.Join(cfg.Storage.DataDir, "evidence-registry"))
	if err != nil {
		log.Printf("[evidence-registry] WARNING: manager unavailable: %v", err)
	}
	var evidenceArtifacts *evidenceartifact.Store
	if evidenceRegistry != nil && cfg.EvidenceRegistry.ArtifactStoreEnabled {
		root := strings.TrimSpace(cfg.EvidenceRegistry.ArtifactStoreRoot)
		if root == "" {
			root = filepath.Join(cfg.Storage.DataDir, "evidence-artifacts")
		}
		maxStoreBytes := cfg.EvidenceRegistry.MaxArtifactBytes
		if maxStoreBytes <= 0 {
			maxStoreBytes = 10 << 30
		}
		maxArtifacts := cfg.EvidenceRegistry.MaxArtifactCount
		if maxArtifacts <= 0 {
			maxArtifacts = 100000
		}
		maxAssetBytes := cfg.EvidenceRegistry.MaxAssetBytes
		if maxAssetBytes <= 0 {
			maxAssetBytes = 512 << 20
		}
		evidenceArtifacts, _, err = evidenceartifact.OpenStore(evidenceartifact.StoreConfig{Root: root, MaxStoreBytes: maxStoreBytes, MaxArtifacts: maxArtifacts, MaxAssetBytes: maxAssetBytes, StagingQuarantineAge: time.Hour, GCGrace: 24 * time.Hour})
		if err != nil {
			log.Printf("[evidence-registry] WARNING: immutable artifact store unavailable: %v", err)
			evidenceArtifacts = nil
		} else if result, rebuildErr := evidenceRegistry.RebuildFromArtifactStore(context.Background(), evidenceArtifacts); rebuildErr != nil {
			log.Printf("[evidence-registry] WARNING: immutable rebuild incomplete: %v", rebuildErr)
		} else {
			log.Printf("[evidence-registry] projected %d immutable artifacts across %d projects", result.Artifacts, result.Projects)
		}
	}
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			removed := mediaJobs.CleanOld(7 * 24 * time.Hour)
			if removed > 0 {
				log.Printf("[media] Cleaned %d old jobs", removed)
			}
		}
	}()

	// Session manager for persistent browser sessions (LLM tool API)
	var sessionMgr *vision.SessionManager
	if visionPool != nil {
		// #303: idle lifetime and concurrency caps come from config (zero
		// values keep the built-in defaults) instead of compile-time constants.
		downloadsRoot := cfg.Storage.DataDir
		if runtimeDir := os.Getenv("RUNTIME_DIRECTORY"); runtimeDir != "" {
			// Downloads are session data, not durable evidence. Keep them in
			// worker-owned temporary storage when supervised by systemd.
			downloadsRoot = runtimeDir
		}
		sessionMgr = vision.NewSessionManagerWithPoolsOptions(visionPool, vision.SessionLimits{
			IdleTTL:       time.Duration(cfg.Session.IdleTTLMinutes) * time.Minute,
			MaxPerScope:   cfg.Session.MaxPerScope,
			MaxGlobal:     cfg.Session.MaxGlobal,
			DownloadsRoot: downloadsRoot,
		})
		// Spec 76 pillar 3 — self-healing lifecycle: periodic registry↔CDP
		// diff closes orphan targets and reaps dead sessions (#45).
		// #335: captcha proxied solve pages enter the same store governance
		// (lease + caps + reconciler visibility) instead of running detached.
		captchaSolver.SetSessionManager(sessionMgr)

		// #339: shared egress proxy pool for per-identity proxy bindings.
		// Absent config = direct egress (historic behavior).
		if len(cfg.Vision.ProxyPool.Endpoints) > 0 {
			eps := make([]proxypool.Endpoint, 0, len(cfg.Vision.ProxyPool.Endpoints))
			for _, e := range cfg.Vision.ProxyPool.Endpoints {
				eps = append(eps, proxypool.Endpoint{Server: e.Server, Label: e.Label, Region: e.Region})
			}
			pp, perr := proxypool.NewWithPolicy(eps, cfg.Vision.ProxyPool.Rotation, cfg.Vision.ProxyPool.AuthorizedTargets, cfg.Vision.ProxyPool.CoherenceMode)
			if perr != nil {
				log.Printf("[proxy] egress pool disabled: %v", perr)
			} else {
				pp.SetDefaultScope(cfg.Vision.ProxyPool.RotationScope)
				sessionMgr.SetProxyPool(pp)
				log.Printf("[proxy] egress pool ready: %d endpoint(s), rotation=%s, scope=%s, guardrail=%d target(s), coherence=%s", len(eps), pp.Rotation(), pp.DefaultScope(), len(cfg.Vision.ProxyPool.AuthorizedTargets), pp.CoherenceMode())
			}
		}
	}

	presenter := desktop.NewPresenter(func(sessionID string) bool {
		if sessionMgr == nil {
			return false
		}
		_, ok := sessionMgr.Get(sessionID)
		return ok
	}, desktop.NewPlatformLauncher())

	var evidenceSync *evidenceregistry.ContinuousSync
	if evidenceRegistry != nil && cfg.EvidenceRegistry.ProviderSyncEnabled {
		evidenceSync, err = evidenceregistry.StartContinuousSync(evidenceRegistry, evidenceregistry.FocusaSyncConfig{
			BaseURL: cfg.EvidenceRegistry.FocusaURL, TokenFile: cfg.EvidenceRegistry.FocusaTokenFile, BRPath: cfg.EvidenceRegistry.BRPath,
			ProjectIDs: cfg.EvidenceRegistry.ProjectIDs, AllowedRootPrefixes: cfg.EvidenceRegistry.AllowedRootPrefixes,
			MaxProjects: cfg.EvidenceRegistry.MaxProjects, MaxItems: cfg.EvidenceRegistry.MaxItems,
		}, cfg.EvidenceRegistry.ReconcileInterval)
		if err != nil {
			log.Printf("[evidence-registry] WARNING: continuous sync unavailable: %v", err)
		}
	}

	// #338: first-class identity store — durable, exportable fingerprint/
	// locale/timezone/proxy bundles sessions present via POST /api/session.
	identityStore, identityErr := identity.NewStore(filepath.Join(cfg.Storage.DataDir, "identities"))
	if identityErr != nil {
		log.Printf("[identity] store unavailable: %v (identity routes disabled)", identityErr)
	}

	// #333: provider-auth capacity in isolated contexts, separate from page
	// slots. 0 (or negative) disables private contexts; shared/public profiles
	// fail closed for provider credentials.
	privateSlots := cfg.Vision.PrivateContextSlots
	if privateSlots < 0 {
		privateSlots = 0
	}
	privateAdm := privatectx.NewAdmission(privateSlots, cfg.Vision.PrivateContextTTL)
	if privateSlots > 0 {
		log.Printf("[private] provider-auth context slots: %d (ttl=%s)", privateSlots, cfg.Vision.PrivateContextTTL)
	}

	e := &Engine{
		cfg:               cfg,
		router:            r,
		auth:              authenticator,
		ai:                aiProvider,
		credits:           creditSvc,
		limiter:           limiter,
		usage:             usage,
		vision:            visionPool,
		sessions:          sessionMgr,
		presenter:         presenter,
		mediaJobs:         mediaJobs,
		captcha:           captchaSolver,
		identities:        identityStore,
		privateCtx:        privateAdm,
		evidenceArtifacts: evidenceArtifacts,
		evidenceRegistry:  evidenceRegistry,
		evidenceSync:      evidenceSync,
		attachRegistry:    vision.NewAttachRegistry(),
	}

	e.mountRoutes()
	return e
}

// mountRoutes registers all route modules — mirrors the Bun server exactly.
func (e *Engine) mountRoutes() {
	r := e.router
	searchRuntime := routes.NewSearchRuntime()

	// Root
	r.Get("/", e.handleRoot)

	// Health (no auth)
	visionEnabled := !e.cfg.Server.DisableVision
	// #357: wire the search→browser escalation glue so a challenged HTTP search
	// provider can be re-run in a managed browser session. Gated on vision so a
	// vision-disabled engine keeps today's hard-challenge behavior.
	if visionEnabled {
		searchRuntime.SetBrowserEscalator(routes.NewBrowserEscalator(e.vision, e.cfg))
	}
	r.Route("/api/health", func(r chi.Router) {
		routes.MountHealth(r, e.cfg, e.ai)
		routes.MountBrowserHealth(r, e.vision, visionEnabled, e.sessions, e.cfg, searchRuntime)
	})
	r.Route("/api/metrics", func(r chi.Router) {
		routes.MountBrowserHealth(r, e.vision, visionEnabled, e.sessions, e.cfg, searchRuntime)
	})

	// Also respond to /health for PHP API compat + health monitor
	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"status":      "healthy",
			"service":     "uiai-engine",
			"browserless": true,
			"dev_mode":    false,
			"uptime":      int(time.Since(startTime).Seconds()),
		})
	})

	// API status
	r.Get("/api/status", e.handleStatus)

	// Machine-readable contracts — MR-P0-03/MR-P0-04: OpenAPI 3.1 + per-schema serve
	r.Get("/api/openapi.json", routes.HandleOpenAPI)
	r.Get("/api/schema/{id}", routes.HandleSchema)

	// -- All /api/* routes below get auth middleware in Phase A2 --

	// AI endpoints — critique is real, rest are stubs until implemented
	r.Route("/api/critique", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureCritique))
		routes.MountCritiqueReal(r, e.cfg, e.ai, e.credits, e.limiter, e.usage)
	})
	r.Route("/api/ui-reverse", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureUIReverse))
		routes.MountUIReverseReal(r, e.cfg, e.ai, e.credits, e.limiter, e.usage)
	})
	r.Route("/api/section-detect", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureSectionDetect))
		routes.MountSectionDetectReal(r, e.cfg, e.ai, e.credits, e.limiter, e.usage)
	})
	r.Route("/api/layout-compare", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureLayoutCompare))
		routes.MountLayoutCompareReal(r, e.cfg, e.ai, e.credits, e.limiter, e.usage)
	})
	r.Route("/api/style-enhance", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureStyleEnhance))
		routes.MountStyleEnhanceReal(r, e.cfg, e.ai, e.credits, e.limiter, e.usage)
	})
	r.Route("/api/copilot", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureCopilot))
		routes.MountCopilotReal(r, e.cfg, e.ai, e.credits, e.limiter, e.usage)
	})

	// Supporting endpoints
	r.Route("/api/intake", func(r chi.Router) {
		routes.MountIntakeReal(r, e.cfg, e.ai)
	})
	r.Route("/api/workflow", func(r chi.Router) {
		routes.MountWorkflowReal(r, e.cfg)
	})
	r.Route("/api/usage", func(r chi.Router) {
		routes.MountUsageReal(r, e.cfg, e.usage)
	})
	r.Route("/api/extension", func(r chi.Router) {
		routes.MountExtensionReal(r, e.cfg, e.auth)
	})
	r.Route("/api/memory", func(r chi.Router) {
		routes.MountMemoryReal(r, e.cfg)
	})
	r.Route("/api/admin", func(r chi.Router) {
		routes.MountAdminReal(r, e.cfg, e.usage, e.limiter, e.auth)
		// #86: broker revocation entry - fences the cached credential
		// snapshot immediately (global auth middleware gates this path).
		routes.MountCredentialRevocationRoutes(r, e.ai)
	})
	r.Route("/api/reference", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureReferenceAccess))
		routes.MountReferenceReal(r, e.cfg, e.ai, e.credits, e.limiter, e.usage)
	})
	r.Route("/api/intelligence", func(r chi.Router) {
		intel := intelligence.NewLayer(e.cfg, e.ai)
		intel.SetArtifactPublisher(func(req *http.Request, artifactRef, title, kind, mediaType, extension string, payload []byte) (epwadelivery.Delivery, error) {
			return routes.PublishGenericArtifactEPWA(req, e.cfg, artifactRef, title, kind, mediaType, extension, payload)
		})
		intel.Mount(r)
	})
	r.Route("/api/training", func(r chi.Router) {
		routes.MountTrainingReal(r, e.cfg)
	})
	r.Route("/api/2fa", func(r chi.Router) {
		routes.MountTwoFactor(r, e.cfg)
	})

	// Media production (mockups, GIFs, videos)
	r.Route("/api/media", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureMediaAccess))
		routes.MountMediaReal(r, e.cfg, e.credits, e.limiter, e.usage, e.mediaJobs)
	})

	// Friendly EPWA share URLs at the host root (/e/{short}/)
	routes.MountShortShare(r, e.cfg)

	// Screenshot & Share (Rod vision pool — Phase A8)
	r.Route("/api/screenshot", func(r chi.Router) {
		r.Use(routes.WithDeadline(45 * time.Second)) // C-010-04
		routes.MountScreenshotReal(r, e.cfg, e.vision, e.usage, e.evidenceArtifacts)
		routes.MountScreenshotCompare(r, e.cfg, e.vision, e.ai, e.credits, e.limiter, e.usage)
	})
	if e.evidenceRegistry != nil && e.evidenceArtifacts != nil {
		r.Route("/api/evidence/artifacts", func(r chi.Router) {
			routes.MountEvidenceArtifacts(r, e.cfg, e.evidenceArtifacts, e.evidenceRegistry)
		})
	}
	if e.evidenceRegistry != nil {
		r.Route("/api/evidence/registry", func(r chi.Router) {
			r.Route("/public", func(r chi.Router) {
				routes.MountPublicEvidenceRegistry(r, e.evidenceRegistry, e.evidenceArtifacts, e.cfg.EvidenceRegistry.PublicProjectRefs)
			})
			if e.cfg.EvidenceRegistry.ProviderSyncEnabled {
				routes.MountEvidenceRegistry(r, e.evidenceRegistry, evidenceregistry.FocusaSyncConfig{
					BaseURL: e.cfg.EvidenceRegistry.FocusaURL, TokenFile: e.cfg.EvidenceRegistry.FocusaTokenFile, BRPath: e.cfg.EvidenceRegistry.BRPath,
					ProjectIDs: e.cfg.EvidenceRegistry.ProjectIDs, AllowedRootPrefixes: e.cfg.EvidenceRegistry.AllowedRootPrefixes,
					MaxProjects: e.cfg.EvidenceRegistry.MaxProjects,
					MaxItems:    e.cfg.EvidenceRegistry.MaxItems,
				})
				return
			}
			routes.MountEvidenceRegistry(r, e.evidenceRegistry)
		})
	}
	r.Route("/api/share", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureShareAccess))
		routes.MountShareReal(r, e.cfg, e.vision)
	})
	r.Route("/api/fpv", func(r chi.Router) {
		routes.MountFPVRoutes(r, e.cfg, e.sessions)
	})
	r.Route("/m", func(r chi.Router) {
		routes.MountFPVPublicRoutes(r, e.sessions)
	})

	// Vision Interactive (replaces PHP daemon at port 3011)
	r.Route("/vision", func(r chi.Router) {
		routes.MountVisionInteractive(r, e.cfg, e.vision)
	})

	// Browser Sessions — persistent pages for LLM tool use
	// Open → interact → screenshot → close (page stays alive between calls)
	// C-010-01/C-010-03 — intent verbs + budget governors
	r.Route("/api/intent", func(r chi.Router) {
		r.Use(routes.CostMiddleware)
		routes.MountIntentRoutes(r, e.sessions)
	})
	r.Route("/api/budget", func(r chi.Router) {
		routes.MountBudgetRoutes(r)
	})
	routes.MountFocusaEvents(r) // C-010-02
	// #338: first-class identity CRUD + export/import.
	r.Route("/api/identities", func(r chi.Router) {
		routes.MountIdentityRoutes(r, e.identities)
	})
	// #339/#341: egress proxy pool health + endpoints.
	r.Route("/api/proxy-pool", func(r chi.Router) {
		routes.MountProxyPoolRoutes(r, e.sessions)
	})
	// #333: provider-auth private-context capacity (separate from page slots).
	r.Route("/api/private-contexts", func(r chi.Router) {
		routes.MountPrivateContextRoutes(r, e.privateCtx)
	})

	r.Route("/api/session", func(r chi.Router) {
		r.Use(routes.CostMiddleware)                 // C-010-05 innermost-instrumented
		r.Use(routes.WithDeadline(45 * time.Second)) // C-010-04
		routes.MountSessionRoutes(r, e.cfg, e.sessions, e.identities, e.captcha)
		routes.MountSessionPresentationRoute(r, e.presenter)
	})
	// #360: conventional plural enumeration alias. The singular /api/session
	// already lists sessions; this is the discoverable REST collection path that
	// operators and agents expect (GET /api/sessions).
	r.Get("/api/sessions", func(w http.ResponseWriter, req *http.Request) {
		routes.WriteSessionList(w, e.sessions)
	})
	// #143: attach to an operator-owned, already-running browser over CDP.
	// Strictly allow-list driven; disabled unless configured.
	r.Route("/api/attach", func(r chi.Router) {
		r.Use(routes.CostMiddleware)
		r.Use(routes.WithDeadline(45 * time.Second))
		routes.MountAttachRoutes(r, e.cfg, e.sessions, e.attachRegistry)
	})
	// #106: durable Browser Proof report publication.
	r.Route("/api/proof", func(r chi.Router) {
		r.Use(routes.CostMiddleware)
		r.Use(routes.WithDeadline(30 * time.Second))
		routes.MountProofPublishRoutes(r, e.cfg)
	})
	r.Route("/api/presentation", func(r chi.Router) {
		routes.MountPresentationRoutes(r, e.presenter)
	})

	// Captcha solver — stateless image solve + status
	r.Route("/api/captcha", func(r chi.Router) {
		routes.MountCaptchaRoutes(r, e.captcha)
	})

	// Provider-neutral web search/discovery for browser agents
	r.Route("/api/search", func(r chi.Router) {
		routes.MountSearchRoutes(r, e.cfg, searchRuntime)
	})

	// One-shot Source-to-Markdown API for agent research/citation workflows
	r.Route("/api/markdown", func(r chi.Router) {
		routes.MountMarkdownRoutes(r, e.cfg, e.sessions)
	})

	// Agent packet composer — bounded Focusa-compatible packet from existing UIAI responses
	r.Route("/api/agent", func(r chi.Router) {
		routes.MountAgentPacketRoutes(r, e.cfg)
	})

	// Engine/browser error history — bounded and redacted for agent/operator troubleshooting
	r.Route("/api/errors", func(r chi.Router) {
		routes.MountErrorsRoutes(r)
	})

	// Tool Discovery — LLM agents search/discover tools without loading all definitions
	// GET /api/tools/search?q=screenshot → find specific tools (minimal context)
	// GET /api/tools/openai → OpenAI function calling format
	// GET /api/tools/mcp → MCP tool definitions
	r.Route("/api/tools", func(r chi.Router) {
		routes.MountToolsDiscovery(r, e.cfg, searchRuntime)
	})

	// Pipeline operations (cloud-capable build steps)
	r.Route("/api/design-system", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureDesignSystem))
		routes.MountDesignSystemRoute(r, e.cfg, e.ai, e.credits, e.limiter, e.usage)
	})
	r.Route("/api/content-map", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureContentMap))
		routes.MountContentMapRoute(r, e.cfg, e.ai, e.credits, e.limiter, e.usage)
	})
	r.Route("/api/block-recipes", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureBlockRecipes))
		routes.MountBlockRecipesRoute(r, e.cfg, e.ai, e.credits, e.limiter, e.usage)
	})
	r.Route("/api/comparison", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureComparison))
		routes.MountComparisonRoute(r, e.cfg, e.ai, e.credits, e.limiter, e.usage)
	})

	// Data migration API
	r.Route("/api/migration", func(r chi.Router) {
		r.Use(license.RequireFeatureMiddleware(license.FeatureMigration))
		routes.MountMigrationAPI(r, e.cfg)
	})

	// SSE real-time event stream
	r.Get("/api/events", routes.MountSSEStream(e.cfg))

	// Share viewer (public, no /api prefix)
	r.Get("/v/{token}", routes.HandleShareViewer(e.cfg))

	// Dashboard HTML
	r.Get("/dashboard", routes.HandleDashboard(e.cfg))
}

// handleRoot returns service info — same shape as Bun.
func (e *Engine) handleRoot(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"service": "WPUIAI AI Server",
		"version": buildinfo.Version,
		"status":  "running",
		"runtime": "go",
		"endpoints": map[string]string{
			"critique":      "/api/critique",
			"uiReverse":     "/api/ui-reverse",
			"sectionDetect": "/api/section-detect",
			"layoutCompare": "/api/layout-compare",
			"styleEnhance":  "/api/style-enhance",
			"copilot":       "/api/copilot/chat",
			"intake":        "/api/intake",
			"workflow":      "/api/workflow",
			"usage":         "/api/usage",
			"health":        "/api/health",
			"extension":     "/api/extension/token",
			"memory":        "/api/memory/:userId",
			"admin":         "/api/admin/*",
			"intelligence":  "/api/intelligence/*",
			"dashboard":     "/dashboard",
			"screenshot":    "/api/screenshot",
			"media":         "/api/media",
			"share":         "/api/share",
			"search":        "/api/search",
			"agentPacket":   "/api/agent/research-packet",
		},
	})
}

// handleStatus returns service status — same shape as Bun, now with machine schema id.
func (e *Engine) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"schema": "uiai.status.v1",
		"type":   "status",
		"services": map[string]any{
			"uiai-engine": map[string]any{
				"id":      "uiai-engine",
				"name":    "UIAI Engine",
				"running": true,
				"port":    e.cfg.Server.Port,
				"health":  "healthy",
			},
		},
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	})
}

// Run starts the server and blocks until shutdown signal.
func (e *Engine) Run() error {
	e.server = &http.Server{
		Addr: e.cfg.Addr(),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/focusa-events" { // C-010-02: raw writer, no compress/cost wrappers (SSE needs Flusher)
				routes.FocusaEventsRaw(w, r)
				return
			}
			e.router.ServeHTTP(w, r)
		}),
		ReadTimeout:  e.cfg.Server.ReadTimeout,
		WriteTimeout: e.cfg.Server.WriteTimeout,
	}

	// Graceful shutdown on SIGINT/SIGTERM
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	errCh := make(chan error, 1)
	go func() {
		log.Printf("🚀 UIAI Engine listening on %s", e.cfg.Addr())
		if err := e.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("server error: %w", err)
	case sig := <-stop:
		log.Printf("Received %s, shutting down...", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Close browser sessions first (returns pages to pool)
		if e.sessions != nil {
			log.Printf("Closing browser sessions...")
			e.sessions.StopIdleSweep()
			e.sessions.CloseAll()
		}
		// Close vision pool (kills Chrome) before server shutdown
		if e.vision != nil {
			log.Printf("Closing vision pool...")
			e.vision.Close()
		}
		if e.evidenceSync != nil {
			e.evidenceSync.Close()
		}
		if e.evidenceRegistry != nil {
			if err := e.evidenceRegistry.Close(); err != nil {
				log.Printf("[evidence-registry] close failed: %v", err)
			}
		}
		return e.server.Shutdown(ctx)
	}
}

// --- Helpers ---

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		duration := time.Since(start)
		status := ww.Status()
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, status, duration.Round(time.Millisecond))
		if status >= 400 {
			observability.Record(observability.ErrorEvent{
				Source:  "http",
				Class:   httpErrorClass(status),
				Status:  status,
				Method:  r.Method,
				Path:    r.URL.Path,
				Message: http.StatusText(status),
				Context: map[string]any{"duration_ms": duration.Milliseconds(), "request_id": middleware.GetReqID(r.Context())},
			})
		}
	})
}

func errorRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				event := observability.Record(observability.ErrorEvent{
					Source:              "panic",
					Class:               "panic",
					Status:              http.StatusInternalServerError,
					Method:              r.Method,
					Path:                r.URL.Path,
					Message:             "internal server error",
					SuggestedNextAction: "Call uiai_errors or GET /api/errors?source=panic, then inspect service logs around the matching error_id.",
					Context:             map[string]any{"request_id": middleware.GetReqID(r.Context()), "panic_preview": fmt.Sprint(rec)},
				})
				log.Printf("[panic] %s %s %s: %v", r.Method, r.URL.Path, event.ID, event.Message)
				writeJSON(w, http.StatusInternalServerError, observability.NewErrorEnvelope(event, "internal server error", nil))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func httpErrorClass(status int) string {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "auth_failed"
	case status == http.StatusNotFound:
		return "not_found"
	case status == http.StatusTooManyRequests:
		return "rate_limited"
	case status >= 500:
		return "server_error"
	case status >= 400:
		return "client_error"
	default:
		return "unknown"
	}
}

// maxBodySize limits request body size to prevent OOM from oversized POSTs.
func maxBodySize(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func corsMiddleware(cfg *config.Config) func(http.Handler) http.Handler {
	origins := make(map[string]bool)
	for _, o := range cfg.CORS.Origins {
		origins[o] = true
	}
	methods := strings.Join(cfg.CORS.Methods, ", ")
	headers := strings.Join(cfg.CORS.Headers, ", ")

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if origins[origin] || origins["*"] {
				w.Header().Set("Access-Control-Allow-Origin", origin)
			}
			w.Header().Set("Access-Control-Allow-Methods", methods)
			w.Header().Set("Access-Control-Allow-Headers", headers)
			w.Header().Set("Access-Control-Allow-Credentials", "true")

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
