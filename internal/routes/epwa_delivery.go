package routes

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/epwadelivery"
	"github.com/WPUIAI/uiai-engine/internal/evidenceartifact"
	"github.com/WPUIAI/uiai-engine/internal/evidenceshare"
	"github.com/WPUIAI/uiai-engine/internal/focusapacket"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

var ErrEPWAHTTPSUnavailable = errors.New("canonical EPWA HTTPS base URL unavailable")

type epwaPublishError struct {
	Schema         string                 `json:"schema"`
	State          epwadelivery.State     `json:"state"`
	ArtifactRef    string                 `json:"artifact_ref,omitempty"`
	ArtifactSHA256 string                 `json:"artifact_sha256,omitempty"`
	RecoveryRef    string                 `json:"recovery_ref"`
	Error          epwaPublishErrorDetail `json:"error"`
}

type epwaPublishErrorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

func publishScreenshotEPWA(req *http.Request, cfg *config.Config, input evidenceshare.Input, producers ...epwadelivery.ProducerID) (epwadelivery.Delivery, error) {
	producer := epwadelivery.ProducerScreenshot
	if len(producers) > 0 {
		producer = producers[0]
	}
	if !epwadelivery.ValidProducer(producer) {
		return epwadelivery.Delivery{}, errors.New("unregistered EPWA producer")
	}
	share, err := evidenceshare.Assemble(evidenceShareDir(cfg), input)
	if err != nil {
		return epwadelivery.Delivery{}, err
	}
	state := epwadelivery.StateReady
	scopePosture := epwadelivery.ScopeComplete
	access := epwadelivery.AccessPublicSafe
	recoveryRef, recordURL, portableURL := "", "", ""
	scopeMissing := ""
	if !input.Scope.Complete() || share.ProjectionRef == "" {
		state, scopePosture, access = epwadelivery.StateBlocked, epwadelivery.ScopeBlocked, epwadelivery.AccessRedacted
		recoveryRef = "reconcile:epwa-scope-required"
		// #236: name the exact missing bindings so the caller can repair
		// the scope envelope without guessing.
		scopeMissing = strings.Join(input.Scope.MissingRequirements(), ",")
		if input.Scope.Complete() && share.ProjectionRef == "" {
			scopeMissing = "epwa_projection_ref"
		}
	} else if base, baseErr := canonicalEPWABase(req); baseErr != nil {
		state = epwadelivery.StatePendingReconcile
		recoveryRef = "reconcile:epwa-https-required"
	} else {
		recordURL, portableURL = shortShareURLs(base, share.PackageID)
	}
	createdAt := input.CapturedAt.UTC()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	observedAt := time.Now().UTC()
	if observedAt.Before(createdAt) {
		observedAt = createdAt
	}
	delivery, err := epwadelivery.New(epwadelivery.Input{
		Producer: producer,
		Artifact: epwadelivery.ArtifactBinding{ArtifactRef: share.ArtifactRef, Revision: 1, ManifestSHA256: share.ManifestSHA256, OutputSHA256: share.OutputSHA256},
		EPWA: epwadelivery.EPWABinding{
			PackageID: share.PackageID, ProjectionRef: share.ProjectionRef, ProjectionSHA256: share.ProjectionSHA256,
			PackageRef: "uiai-epwa-package:sha256:" + share.PackageSHA256, PackageSHA256: share.PackageSHA256,
			RecordURL: recordURL, PortableURL: portableURL, Access: access,
		},
		Scope: epwadelivery.ScopeBinding{
			Posture: scopePosture, Missing: splitScopeMissing(scopeMissing),
			ProjectRef: input.Scope.ProjectRef, WorkstreamRef: input.Scope.WorkstreamRef,
			WorksetRef: input.Scope.WorksetRef, CallGraphRef: input.Scope.CallGraphRef,
			WorkpointRef: input.Scope.WorkpointRef, WorkItemRef: input.Scope.WorkItemRef, ContinuityRef: input.Scope.ContinuityRef,
		},
		State: state, IdempotencyKey: "capture:" + share.ArtifactRef,
		CreatedAt: createdAt, ObservedAt: observedAt, RecoveryRef: recoveryRef,
	})
	if err != nil {
		return epwadelivery.Delivery{}, err
	}
	return epwadelivery.Record(epwaDeliveryRoot(cfg), delivery)
}

func publishGenericEPWA(req *http.Request, cfg *config.Config, input evidenceshare.GenericInput) (epwadelivery.Delivery, error) {
	base, _ := canonicalEPWABase(req)
	return publishGenericEPWAAtBase(cfg, input, base)
}

func publishGenericEPWAAtBase(cfg *config.Config, input evidenceshare.GenericInput, base *url.URL) (epwadelivery.Delivery, error) {
	share, err := evidenceshare.AssembleGeneric(evidenceShareDir(cfg), input)
	if err != nil {
		return epwadelivery.Delivery{}, err
	}
	state, scopePosture, access := epwadelivery.StatePendingReconcile, epwadelivery.ScopeComplete, epwadelivery.AccessPublicSafe
	recoveryRef := "reconcile:epwa-https-required"
	recordURL, portableURL := "", ""
	scopeMissing := ""
	if !input.Scope.Complete() {
		state, scopePosture, access = epwadelivery.StateBlocked, epwadelivery.ScopeBlocked, epwadelivery.AccessRedacted
		recoveryRef = "reconcile:epwa-scope-required"
		scopeMissing = strings.Join(input.Scope.MissingRequirements(), ",")
	} else if base != nil && base.Scheme == "https" && base.Host != "" {
		state, recoveryRef = epwadelivery.StateReady, ""
		recordURL, portableURL = shortShareURLs(base, share.PackageID)
	}
	createdAt := input.CapturedAt.UTC()
	revision := input.Revision
	if revision == 0 {
		revision = 1
	}
	observedAt := time.Now().UTC()
	if observedAt.Before(createdAt) {
		observedAt = createdAt
	}
	delivery, err := epwadelivery.New(epwadelivery.Input{
		Producer: epwadelivery.ProducerForArtifactKind(input.Kind),
		Artifact: epwadelivery.ArtifactBinding{ArtifactRef: share.ArtifactRef, Revision: revision, ManifestSHA256: share.ManifestSHA256, OutputSHA256: share.OutputSHA256},
		EPWA: epwadelivery.EPWABinding{
			PackageID: share.PackageID, ProjectionRef: share.ProjectionRef, ProjectionSHA256: share.ProjectionSHA256,
			PackageRef: "uiai-epwa-package:sha256:" + share.PackageSHA256, PackageSHA256: share.PackageSHA256,
			RecordURL: recordURL, PortableURL: portableURL, Access: access,
		},
		Scope: epwadelivery.ScopeBinding{
			Posture: scopePosture, Missing: splitScopeMissing(scopeMissing),
			ProjectRef: input.Scope.ProjectRef, WorkstreamRef: input.Scope.WorkstreamRef,
			WorksetRef: input.Scope.WorksetRef, CallGraphRef: input.Scope.CallGraphRef, WorkpointRef: input.Scope.WorkpointRef,
			WorkItemRef: input.Scope.WorkItemRef, ContinuityRef: input.Scope.ContinuityRef,
		},
		State: state, IdempotencyKey: "artifact:" + share.ArtifactRef + ":" + share.ManifestSHA256,
		CreatedAt: createdAt, ObservedAt: observedAt, RecoveryRef: recoveryRef,
	})
	if err != nil {
		return epwadelivery.Delivery{}, err
	}
	return epwadelivery.Record(epwaDeliveryRoot(cfg), delivery)
}

func publishStoredArtifactEPWA(req *http.Request, cfg *config.Config, artifacts *evidenceartifact.Store, artifactID string, revision uint64, idempotencyKey string) (epwadelivery.Delivery, error) {
	manifest, _, err := artifacts.GetManifest(artifactID, revision)
	if err != nil {
		return epwadelivery.Delivery{}, err
	}
	assetData := make(map[string][]byte, len(manifest.Assets))
	for _, asset := range manifest.Assets {
		file, record, err := artifacts.OpenAsset(asset.SHA256)
		if err != nil {
			return epwadelivery.Delivery{}, err
		}
		data, readErr := io.ReadAll(io.LimitReader(file, record.ByteSize+1))
		closeErr := file.Close()
		if readErr != nil {
			return epwadelivery.Delivery{}, readErr
		}
		if closeErr != nil {
			return epwadelivery.Delivery{}, closeErr
		}
		if int64(len(data)) != record.ByteSize {
			return epwadelivery.Delivery{}, evidenceartifact.ErrAssetMismatch
		}
		assetData[asset.AssetID] = data
	}
	share, err := evidenceshare.AssembleArtifact(evidenceShareDir(cfg), evidenceshare.ArtifactInput{Manifest: manifest, Assets: assetData})
	if err != nil {
		return epwadelivery.Delivery{}, err
	}
	state := epwadelivery.StateBlocked
	access := epwadelivery.AccessPrivate
	scopePosture := epwadelivery.ScopeComplete
	recoveryRef := "reconcile:epwa-access-required"
	recordURL, portableURL := "", ""
	if strings.TrimSpace(manifest.Scope.ContinuityRef) == "" {
		scopePosture, access, recoveryRef = epwadelivery.ScopeBlocked, epwadelivery.AccessRedacted, "reconcile:epwa-scope-required"
	}
	if manifest.Policy.AccessClass == evidenceartifact.AccessUnlisted {
		access = epwadelivery.AccessUnlisted
	}
	if manifest.Policy.RedactionState == evidenceartifact.RedactionBlocked || artifactHasBlockedAssets(manifest) {
		state, access, recoveryRef = epwadelivery.StateRedacted, epwadelivery.AccessRedacted, "reconcile:epwa-redaction-required"
	} else if scopePosture == epwadelivery.ScopeComplete && manifest.Policy.AccessClass == evidenceartifact.AccessPublicSafe && manifest.Policy.RedactionState == evidenceartifact.RedactionPublicSafe {
		access = epwadelivery.AccessPublicSafe
		if base, baseErr := canonicalEPWABase(req); baseErr != nil {
			state, recoveryRef = epwadelivery.StatePendingReconcile, "reconcile:epwa-https-required"
		} else {
			state, recoveryRef = epwadelivery.StateReady, ""
			recordURL, portableURL = shortShareURLs(base, share.PackageID)
		}
	}
	createdAt, err := time.Parse(time.RFC3339Nano, manifest.CreatedAt)
	if err != nil {
		return epwadelivery.Delivery{}, err
	}
	observedAt := time.Now().UTC()
	if observedAt.Before(createdAt) {
		observedAt = createdAt
	}
	delivery, err := epwadelivery.New(epwadelivery.Input{
		Producer: epwadelivery.ProducerArtifactCommit,
		Artifact: epwadelivery.ArtifactBinding{ArtifactRef: manifest.ArtifactID, Revision: manifest.Revision, ManifestSHA256: manifest.Integrity.ManifestSHA256, OutputSHA256: manifest.Integrity.BundleSHA256},
		EPWA: epwadelivery.EPWABinding{
			PackageID: share.PackageID, ProjectionRef: share.ProjectionRef, ProjectionSHA256: share.ProjectionSHA256,
			PackageRef: "uiai-epwa-package:sha256:" + share.PackageSHA256, PackageSHA256: share.PackageSHA256,
			RecordURL: recordURL, PortableURL: portableURL, Access: access,
		},
		Scope: epwadelivery.ScopeBinding{
			Posture: scopePosture, ProjectRef: manifest.Scope.Project.ProjectRef, WorkstreamRef: manifest.Scope.Workstream.WorkstreamRef,
			WorksetRef: manifest.Scope.Workset.WorksetRef, CallGraphRef: manifest.Scope.CallGraph.RunRef,
			WorkpointRef: manifest.Scope.Workpoint.WorkpointRef, WorkItemRef: manifest.Scope.WorkItems[0].WorkItemRef,
			ContinuityRef: manifest.Scope.ContinuityRef,
		},
		State: state, IdempotencyKey: idempotencyKey, CreatedAt: createdAt, ObservedAt: observedAt, RecoveryRef: recoveryRef,
	})
	if err != nil {
		return epwadelivery.Delivery{}, err
	}
	recorded, recordErr := epwadelivery.Record(epwaDeliveryRoot(cfg), delivery)
	if recordErr == nil {
		return recorded, nil
	}
	delivery.State = epwadelivery.StatePendingReconcile
	delivery.EPWA.RecordURL = ""
	delivery.EPWA.PortableURL = ""
	delivery.RecoveryRef = "reconcile:epwa-delivery-record"
	delivery.ObservedAt = time.Now().UTC()
	if validationErr := epwadelivery.Validate(delivery); validationErr != nil {
		return epwadelivery.Delivery{}, errors.Join(recordErr, validationErr)
	}
	return delivery, recordErr
}

func artifactHasBlockedAssets(manifest evidenceartifact.Manifest) bool {
	for _, asset := range manifest.Assets {
		if asset.RedactionState == evidenceartifact.RedactionBlocked {
			return true
		}
	}
	return false
}

func epwaDeliveryRoot(cfg *config.Config) string {
	if cfg != nil && strings.TrimSpace(cfg.Storage.DataDir) != "" {
		return cfg.Storage.DataDir
	}
	return screenshotStoreDir()
}

// writeSessionSnapshot returns false only when it wrote an EPWA publication
// error instead of a successful snapshot response; session-opening routes use
// that to close a session the caller never saw (#45 session-cap leak class).
func writeSessionSnapshot(w http.ResponseWriter, req *http.Request, cfg *config.Config, sess *vision.Session, snap *vision.SnapResult, successStatus int, extra map[string]any) bool {
	if err := publishAndWriteSessionSnapshot(w, req, cfg, sess, snap, successStatus, extra); err != nil {
		writeEPWAPublishError(w, http.StatusServiceUnavailable, "epwa_publication_failed", err, "", "", "reconcile:session-snapshot-epwa-publication")
		return false
	}
	return true
}

// Let effect-bearing callers report an ambiguous outcome without advising a
// second invocation when only the publication of its evidence failed.
func publishAndWriteSessionSnapshot(w http.ResponseWriter, req *http.Request, cfg *config.Config, sess *vision.Session, snap *vision.SnapResult, successStatus int, extra map[string]any) error {
	delivery, err := publishSessionSnapshotEPWA(req, cfg, sess, snap, epwadelivery.ProducerSessionVisual)
	if err != nil {
		return err
	}
	response := map[string]any{
		"schema": "uiai.session_visual_result.v2", "width": snap.Width, "height": snap.Height,
		"format": snap.Format, "size": snap.Size, "url": focusapacket.SanitizeURL(snap.URL), "title": snap.Title,
		"duration_ms": snap.Duration, "artifact_ref": delivery.Artifact.ArtifactRef,
		"delivery_state": delivery.State, "epwa_delivery": delivery,
	}
	if delivery.State == epwadelivery.StateReady {
		response["artifact_url"] = delivery.EPWA.RecordURL
		response["portable_url"] = delivery.EPWA.PortableURL
	}
	if snap.DOM != nil {
		response["dom_posture"] = "withheld_pending_epwa_projection"
	}
	for key, value := range extra {
		if key != "screenshot" && key != "artifact_path" && key != "artifact_url" && key != "portable_url" && key != "epwa_delivery" {
			response[key] = value
		}
	}
	// #299: a session that never attempted a Focusa/evidence binding works ad
	// hoc by default — the capture succeeded and the caller gets viewable
	// pixels through the private short-lived route, while the formal EPWA
	// sub-envelope stays truthfully blocked and no public evidence is minted.
	if sess != nil && sess.FocusaScope == nil && delivery.State == epwadelivery.StateBlocked {
		if data, decodeErr := base64.StdEncoding.DecodeString(snap.Screenshot); decodeErr == nil {
			adhocUnsealedResponse(response, data, snap.Format)
		}
	}
	if response["delivery_state"] == "unsealed" {
		successStatus = http.StatusOK
	} else if delivery.State != epwadelivery.StateReady {
		successStatus = http.StatusAccepted
	}
	writeJSON(w, successStatus, response)
	return nil
}

func publishSessionSnapshotEPWA(req *http.Request, cfg *config.Config, sess *vision.Session, snap *vision.SnapResult, producers ...epwadelivery.ProducerID) (epwadelivery.Delivery, error) {
	data, err := base64.StdEncoding.DecodeString(snap.Screenshot)
	if err != nil {
		return epwadelivery.Delivery{}, fmt.Errorf("decode screenshot: %w", err)
	}
	return publishScreenshotEPWA(req, cfg, evidenceshare.Input{
		Screenshot: data, Format: snap.Format, Width: snap.Width, Height: snap.Height,
		SourceURL: snap.URL, CapturedAt: time.Now().UTC(), DurationMS: snap.Duration,
		Scope: evidenceScopeFromSession(sess),
	}, producers...)
}

func evidenceScopeFromSession(sess *vision.Session) evidenceshare.Scope {
	if sess == nil {
		return evidenceshare.Scope{}
	}
	return evidenceScopeFromFocusa(sess.FocusaScope)
}

// splitScopeMissing turns the joined missing-binding list into the delivery
// ScopeBinding.Missing slice; an empty string means nothing was missing.
func splitScopeMissing(joined string) []string {
	if joined == "" {
		return nil
	}
	parts := strings.Split(joined, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func evidenceScopeFromRequest(req *http.Request) evidenceshare.Scope {
	if req == nil {
		return evidenceshare.Scope{}
	}
	scope := evidenceshare.Scope{
		ProjectRef: req.Header.Get("X-UIAI-Project-Ref"), WorkstreamRef: req.Header.Get("X-UIAI-Workstream-Ref"),
		WorksetRef: req.Header.Get("X-UIAI-Workset-Ref"), CallGraphRef: req.Header.Get("X-UIAI-CallGraph-Ref"),
		WorkpointRef: req.Header.Get("X-UIAI-Workpoint-Ref"), WorkItemRef: req.Header.Get("X-UIAI-Work-Item-Ref"),
		ContinuityRef: req.Header.Get("X-UIAI-Continuity-Ref"),
	}
	if raw := strings.TrimSpace(req.Header.Get("X-UIAI-Work-Items")); raw != "" {
		_ = json.Unmarshal([]byte(raw), &scope.WorkItems)
	}
	return scope
}

func evidenceScopeAttempted(scope evidenceshare.Scope) bool {
	return scope.ProjectRef != "" || scope.WorkstreamRef != "" || scope.WorksetRef != "" ||
		scope.CallGraphRef != "" || scope.WorkpointRef != "" || scope.WorkItemRef != "" ||
		scope.ContinuityRef != "" || len(scope.WorkItems) > 0
}

func publishLegacyVisualEPWA(req *http.Request, cfg *config.Config, pixels []byte, format string, width, height int, sourceURL string, producers ...epwadelivery.ProducerID) (epwadelivery.Delivery, error) {
	if width <= 0 || height <= 0 {
		dimensions, _, err := image.DecodeConfig(bytes.NewReader(pixels))
		if err != nil {
			return epwadelivery.Delivery{}, err
		}
		width, height = dimensions.Width, dimensions.Height
	}
	return publishScreenshotEPWA(req, cfg, evidenceshare.Input{
		Screenshot: pixels, Format: format, Width: width, Height: height,
		SourceURL: sourceURL, CapturedAt: time.Now().UTC(), Scope: evidenceScopeFromRequest(req),
	}, producers...)
}

func writeLegacyVisualEPWA(w http.ResponseWriter, req *http.Request, cfg *config.Config, pixels []byte, format string, width, height int, sourceURL string, extra map[string]any, producers ...epwadelivery.ProducerID) {
	delivery, err := publishLegacyVisualEPWA(req, cfg, pixels, format, width, height, sourceURL, producers...)
	if err != nil {
		writeEPWAPublishError(w, http.StatusServiceUnavailable, "epwa_publication_failed", err, screenshotEvidenceRef(pixels), "", "reconcile:legacy-visual-epwa-publication")
		return
	}
	status := http.StatusAccepted
	if delivery.State == epwadelivery.StateReady {
		status = http.StatusCreated
	}
	response := map[string]any{
		"schema": "uiai.visual_artifact_result.v2", "artifact_ref": delivery.Artifact.ArtifactRef,
		"delivery_state": delivery.State, "epwa_delivery": delivery,
		"inline_posture": "withheld_by_mandatory_epwa_delivery",
	}
	for key, value := range extra {
		if key != "screenshot" && key != "imageBase64" && key != "artifact_path" {
			response[key] = value
		}
	}
	if delivery.State == epwadelivery.StateReady {
		response["artifact_url"] = delivery.EPWA.RecordURL
		response["portable_url"] = delivery.EPWA.PortableURL
	}
	writeJSON(w, status, response)
}

func writeJSONArtifactEPWA(w http.ResponseWriter, req *http.Request, cfg *config.Config, scope evidenceshare.Scope, sourceRef, title, kind string, payload any, successStatus int, childArtifactRefs ...string) {
	body, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		writeEPWAPublishError(w, http.StatusServiceUnavailable, "artifact_serialization_failed", err, "", "", "reconcile:json-artifact-serialization")
		return
	}
	body = append(body, '\n')
	delivery, err := publishGenericEPWA(req, cfg, evidenceshare.GenericInput{
		Title: title, Kind: kind, MediaType: "application/json", Extension: "json", Payload: body,
		SourceRef: sourceRef, CapturedAt: time.Now().UTC(), Scope: scope, ChildArtifactRefs: childArtifactRefs,
	})
	if err != nil {
		writeEPWAPublishError(w, http.StatusServiceUnavailable, "epwa_publication_failed", err, "", "", "reconcile:json-artifact-epwa-publication")
		return
	}
	status := http.StatusAccepted
	response := map[string]any{
		"schema": "uiai.artifact_result.v2", "artifact_ref": delivery.Artifact.ArtifactRef,
		"delivery_state": delivery.State, "epwa_delivery": delivery, "artifact_payload_posture": "withheld_until_epwa_ready",
	}
	includePayload := delivery.State == epwadelivery.StateReady
	if includePayload {
		status = successStatus
		response["artifact_payload_posture"] = "included_with_epwa_delivery"
	} else if scope.Empty() {
		// No evidence scope was supplied at all, so the caller is not doing
		// evidence-bound work: serve the content unsealed instead of withholding
		// it. Nothing is published or delivered — the epwa sub-envelope still
		// says so — and no EPWA URLs are minted. A present-but-incomplete scope
		// keeps the strict path: the caller attempted evidence binding and must
		// reconcile. #299: the delivered content is productive ad hoc work, so
		// the top-level work state must not read as a formal-evidence failure.
		response["artifact_payload_posture"] = "unsealed_no_epwa_scope"
		response["epwa_unsealed_reason"] = "no_evidence_scope_supplied: content served without EPWA publication; not sealed evidence"
		response["delivery_state"] = "unsealed"
		response["ok"] = true
		response["capture_posture"] = "adhoc_unsealed_not_formal_evidence"
		includePayload = true
		status = successStatus
	}
	if includePayload {
		var object map[string]any
		if json.Unmarshal(body, &object) == nil && object != nil {
			for key, value := range object {
				if key == "schema" {
					response["artifact_schema"] = value
					continue
				}
				if _, reserved := response[key]; !reserved {
					response[key] = value
				}
			}
		} else {
			response["artifact"] = payload
		}
	}
	if delivery.State == epwadelivery.StateReady {
		response["artifact_url"] = delivery.EPWA.RecordURL
		response["portable_url"] = delivery.EPWA.PortableURL
	}
	writeJSON(w, status, response)
}

// PublishGenericArtifactEPWA binds a nonvisual artifact to the shared delivery contract.
// It is exported for server-owned packages that cannot import routes without a cycle.
func PublishGenericArtifactEPWA(req *http.Request, cfg *config.Config, artifactRef, title, kind, mediaType, extension string, payload []byte) (epwadelivery.Delivery, error) {
	return publishGenericEPWA(req, cfg, evidenceshare.GenericInput{
		ArtifactRef: artifactRef, Revision: 1, Title: title, Kind: kind, MediaType: mediaType,
		Extension: extension, Payload: payload, CapturedAt: time.Now().UTC(), Scope: evidenceScopeFromRequest(req),
	})
}

func writeBinaryArtifactEPWA(w http.ResponseWriter, req *http.Request, cfg *config.Config, artifactRef, title, mediaType, extension string, payload []byte, successStatus int) {
	delivery, err := PublishGenericArtifactEPWA(req, cfg, artifactRef, title, "runtime_binary", mediaType, extension, payload)
	if err != nil {
		writeEPWAPublishError(w, http.StatusServiceUnavailable, "epwa_publication_failed", err, screenshotEvidenceRef(payload), "", "reconcile:binary-artifact-epwa-publication")
		return
	}
	status := http.StatusAccepted
	response := map[string]any{
		"schema": "uiai.binary_artifact_result.v2", "artifact_ref": delivery.Artifact.ArtifactRef,
		"delivery_state": delivery.State, "epwa_delivery": delivery, "raw_output_posture": "withheld_by_mandatory_epwa_delivery",
	}
	if delivery.State == epwadelivery.StateReady {
		status = successStatus
		response["artifact_url"] = delivery.EPWA.RecordURL
		response["portable_url"] = delivery.EPWA.PortableURL
	}
	writeJSON(w, status, response)
}

func evidenceScopeFromFocusa(scope *vision.FocusaScope) evidenceshare.Scope {
	if scope == nil {
		return evidenceshare.Scope{}
	}
	// The session scope carries the workpoint and continuity under two spellings:
	// `workpoint_id`/`continuity_id` and the Focusa-native `workpoint_ref`/
	// `continuity_ref`. Callers legitimately send either, and the session echoes
	// back whichever it received, so reading only the *_id spelling silently
	// produced an empty binding and blocked every delivery with
	// `reconcile:epwa-scope-required`. Prefer the id and fall back to the ref,
	// mirroring DerivedWorkstreamKey's continuity fallback.
	workpointRef, continuityRef := scope.WorkpointID, scope.ContinuityID
	if workpointRef == "" {
		workpointRef = scope.WorkpointRef
	}
	if continuityRef == "" {
		continuityRef = scope.ContinuityRef
	}
	return evidenceshare.Scope{
		ProjectRef: scope.ProjectRef, WorkstreamRef: scope.WorkstreamRef, WorksetRef: scope.WorksetRef,
		CallGraphRef: scope.CallGraphRef, WorkpointRef: workpointRef, WorkItemRef: scope.WorkItemRef,
		WorkItems: scope.WorkItems, ContinuityRef: continuityRef,
	}
}

func mountEPWADelivery(r chi.Router, cfg *config.Config) {
	r.Get("/delivery/{sha256}", func(w http.ResponseWriter, req *http.Request) {
		deliveryID, ok := deliveryIDFromParam(chi.URLParam(req, "sha256"))
		if !ok {
			http.NotFound(w, req)
			return
		}
		delivery, err := epwadelivery.Load(epwaDeliveryRoot(cfg), deliveryID)
		if err != nil {
			http.NotFound(w, req)
			return
		}
		writeJSON(w, http.StatusOK, delivery)
	})
	r.Post("/delivery/{sha256}/reconcile", func(w http.ResponseWriter, req *http.Request) {
		deliveryID, ok := deliveryIDFromParam(chi.URLParam(req, "sha256"))
		if !ok {
			http.NotFound(w, req)
			return
		}
		current, err := epwadelivery.Load(epwaDeliveryRoot(cfg), deliveryID)
		if err != nil {
			http.NotFound(w, req)
			return
		}
		updated, err := reconcileEPWADelivery(req, cfg, current)
		if err != nil {
			writeEPWAPublishError(w, http.StatusServiceUnavailable, "epwa_reconciliation_failed", err, current.Artifact.ArtifactRef, current.Artifact.OutputSHA256, current.RecoveryRef)
			return
		}
		status := http.StatusAccepted
		if updated.State == epwadelivery.StateReady {
			status = http.StatusOK
		} else if updated.State == epwadelivery.StateCorrupt {
			status = http.StatusConflict
		}
		writeJSON(w, status, updated)
	})
}

func deliveryIDFromParam(value string) (string, bool) {
	if !validShareID(value) {
		return "", false
	}
	return "uiai-epwa-delivery:sha256:" + value, true
}

func reconcileEPWADelivery(req *http.Request, cfg *config.Config, current epwadelivery.Delivery) (epwadelivery.Delivery, error) {
	if current.Scope.Posture != epwadelivery.ScopeComplete || current.EPWA.Access != epwadelivery.AccessPublicSafe {
		return current, nil
	}
	next := current
	next.ObservedAt = time.Now().UTC()
	directory := filepath.Join(evidenceShareDir(cfg), current.EPWA.PackageID)
	if _, err := loadPublicPackage(directory, current.EPWA.PackageID); err != nil {
		next.State, next.EPWA.RecordURL, next.EPWA.PortableURL = epwadelivery.StateCorrupt, "", ""
		next.RecoveryRef = "reconcile:epwa-package-corrupt"
		return epwadelivery.Record(epwaDeliveryRoot(cfg), next)
	}
	packageSHA, err := evidenceshare.EnsurePortableArchive(evidenceShareDir(cfg), current.EPWA.PackageID)
	if err != nil || packageSHA != current.EPWA.PackageSHA256 {
		next.State, next.EPWA.RecordURL, next.EPWA.PortableURL = epwadelivery.StateCorrupt, "", ""
		next.RecoveryRef = "reconcile:epwa-package-corrupt"
		return epwadelivery.Record(epwaDeliveryRoot(cfg), next)
	}
	if current.State == epwadelivery.StateReady {
		return current, nil
	}
	base, err := canonicalEPWABase(req)
	if err != nil {
		return current, nil
	}
	next.State, next.RecoveryRef = epwadelivery.StateReady, ""
	next.EPWA.RecordURL, next.EPWA.PortableURL = shortShareURLs(base, current.EPWA.PackageID)
	return epwadelivery.Record(epwaDeliveryRoot(cfg), next)
}

// shortShareURLs builds the friendly EPWA URLs for a package: the viewer
// webpage (trailing slash) and the portable download — the default publish
// shape, per 106r ("shorter, easier, cleaner URLs by default").
func shortShareURLs(base *url.URL, packageID string) (string, string) {
	short := packageID
	if len(short) > shortShareIDLength {
		short = short[:shortShareIDLength]
	}
	recordURL := base.ResolveReference(&url.URL{Path: "e/" + short + "/"}).String()
	portableURL := base.ResolveReference(&url.URL{Path: "e/" + short + ".zip"}).String()
	return recordURL, portableURL
}

func canonicalEPWABase(req *http.Request) (*url.URL, error) {
	// Fully dynamic, zero-config resolution: env override first, then standard
	// proxy headers (X-Forwarded-Proto/X-Forwarded-Host), then request URL/TLS.
	raw := strings.TrimSpace(os.Getenv("UIAI_EPWA_PUBLIC_BASE_URL"))
	if raw == "" && req != nil {
		scheme, host := "", ""
		if req.URL != nil {
			scheme, host = req.URL.Scheme, req.URL.Host
		}
		if proto := strings.TrimSpace(req.Header.Get("X-Forwarded-Proto")); proto == "https" || proto == "http" {
			scheme = proto
		}
		if fwd := strings.TrimSpace(req.Header.Get("X-Forwarded-Host")); fwd != "" {
			if part := strings.TrimSpace(strings.Split(fwd, ",")[0]); part != "" {
				host = part
			}
		}
		if scheme == "" && req.TLS != nil {
			scheme = "https"
		}
		if host == "" {
			host = req.Host
		}
		if scheme != "" && host != "" {
			raw = scheme + "://" + host + "/"
		}
	}
	base, err := url.Parse(raw)
	// 106a server-portability contract: works unchanged on localhost/LAN (plain
	// http) as well as behind https proxies/tunnels — origin is trusted from
	// proxy headers, TLS state, or the request itself; never hard-coded.
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, ErrEPWAHTTPSUnavailable
	}
	if !strings.HasSuffix(base.Path, "/") {
		base.Path += "/"
	}
	return base, nil
}

func writeEPWAPublishError(w http.ResponseWriter, status int, code string, err error, artifactRef, artifactSHA, recoveryRef string) {
	writeJSON(w, status, epwaPublishError{
		Schema: "uiai.epwa_delivery_error.v1", State: epwadelivery.StatePendingReconcile,
		ArtifactRef: artifactRef, ArtifactSHA256: artifactSHA, RecoveryRef: recoveryRef,
		Error: epwaPublishErrorDetail{Code: code, Message: err.Error(), Retryable: true},
	})
}
