package vision

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-rod/rod/lib/proto"
	gsonvalue "github.com/ysmood/gson"
)

//go:embed session_webmcp.js
var nativeWebMCP string

type WebMCPRequest struct {
	Operation string
	Query     string
	Origin    string
	ToolRef   string
	Input     json.RawMessage
}

// Bind refs to browser-owned metadata. Re-observe this on every invocation;
// the second, independent check is in the isolated document itself.
type webMCPBinding struct {
	frame                     proto.PageFrameID
	loader                    proto.NetworkLoaderID
	origin                    string
	urlHash                   [32]byte
	nav                       int
	expires                   time.Time
	inputSchema, outputSchema map[string]any
}

func (b webMCPBinding) current(f *proto.PageFrame, nav int) bool {
	return b.frame == f.ID && b.loader == f.LoaderID && b.urlHash == sha256.Sum256([]byte(f.URL+f.URLFragment)) &&
		b.origin == f.SecurityOrigin && b.nav == nav && time.Now().Before(b.expires)
}

func webMCPArgs(values ...any) []*proto.RuntimeCallArgument {
	args := make([]*proto.RuntimeCallArgument, len(values))
	for i, v := range values {
		args[i] = &proto.RuntimeCallArgument{Value: gsonvalue.New(v)}
	}
	return args
}

// WebMCPContext executes one native action. No raw script, frame selector,
// alternate origin or user gesture may be supplied by the caller. A successful
// callback is only a candidate result, not proof of the requested effect.
func (s *Session) WebMCPContext(caller context.Context, req WebMCPRequest) (map[string]any, *SnapResult, error) {
	fail := func(phase string, err error, effects bool) (map[string]any, *SnapResult, error) {
		return nil, nil, &SessionActionError{Operation: "webmcp", Phase: phase, Cause: err, EffectsPossible: effects}
	}
	before := func(err error) (map[string]any, *SnapResult, error) { return fail("before_dispatch", err, false) }
	if err := caller.Err(); err != nil {
		return before(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.page == nil || s.authChallenge != nil {
		return before(errors.New("session unavailable"))
	}
	if req.Query != "" && (req.Operation != "discover" && req.Operation != "verify" ||
		!utf8.ValidString(req.Query) ||
		utf8.RuneCountInString(req.Query) > 128 || strings.IndexFunc(req.Query, unicode.IsControl) >= 0 ||
		webMCPBoundSecret(s.boundSecrets, req.Query)) {
		return before(errors.New("invalid tool query"))
	}
	if req.Operation != "status" && req.Operation != "discover" && req.Operation != "invoke" && req.Operation != "verify" {
		return before(errors.New("invalid operation"))
	}
	if err := caller.Err(); err != nil {
		return before(err)
	}
	start := time.Now()
	s.touch()
	defer s.touch()
	ctx, cancel := sessionActionContext(s.page.GetContext(), caller, 15*time.Second)
	defer cancel()
	page := s.page.Context(ctx)
	tree, err := (proto.PageGetFrameTree{}).Call(page)
	if err != nil {
		return before(err)
	}
	if tree.FrameTree == nil || tree.FrameTree.Frame == nil {
		return before(errors.New("missing document"))
	}
	frame := tree.FrameTree.Frame
	origin := storageOrigin(frame.URL)
	if origin == "" || frame.SecurityOrigin != origin || frame.ParentID != "" || frame.LoaderID == "" || frame.UnreachableURL != "" {
		return before(errors.New("unverified origin"))
	}
	invoke := req.Operation == "invoke"
	var input map[string]any
	binding, ok := s.webMCPRefs[req.ToolRef]
	if invoke {
		if !ok || req.Origin != origin || !binding.current(frame, s.NavCount) {
			return before(errors.New("stale ref or wrong origin"))
		}
		if len(req.Input) > 16384 || json.Unmarshal(req.Input, &input) != nil || input == nil || webMCPBoundSecret(s.boundSecrets, input) || !webMCPValid(binding.inputSchema, input, 0) {
			return before(errors.New("invalid tool input"))
		}
	} else if req.Operation == "discover" {
		s.webMCPRefs = nil
	}
	version, err := (proto.BrowserGetVersion{}).Call(page)
	if err != nil {
		return before(err)
	}
	world, err := (proto.PageCreateIsolatedWorld{FrameID: frame.ID, WorldName: "UIAI.WebMCP"}).Call(page)
	if err != nil {
		return before(err)
	}
	if err := ctx.Err(); err != nil {
		return before(err)
	}
	if invoke {
		delete(s.webMCPRefs, req.ToolRef)
	}
	result, err := (proto.RuntimeCallFunctionOn{
		ExecutionContextID: world.ExecutionContextID, FunctionDeclaration: nativeWebMCP,
		Arguments: webMCPArgs(req.Operation, origin, req.ToolRef, input, req.Query),
		Silent:    true, AwaitPromise: true, ReturnByValue: true,
	}).Call(page)
	if err != nil {
		if invoke && ctx.Err() != nil {
			// Stop the native operation where supported. An abort is not proof
			// of no effect; consume the ref even when the caller disconnected.
			abortCtx, abortCancel := context.WithTimeout(s.page.GetContext(), 250*time.Millisecond)
			defer abortCancel()
			_, _ = (proto.RuntimeCallFunctionOn{
				ExecutionContextID: world.ExecutionContextID, Silent: true,
				FunctionDeclaration: `function(ref) {
					const state = globalThis[Symbol.for("uiai.webmcp")];
					if (state?.pending === ref) state.pending = undefined;
					if (state?.running?.ref === ref) state.running.controller.abort();
				}`,
				Arguments: webMCPArgs(req.ToolRef),
			}).Call(s.page.Context(abortCtx))
		}
		return fail("dispatch", err, invoke)
	}
	if result.ExceptionDetails != nil || result.Result == nil {
		return fail("dispatch", errors.New("native API call failed"), invoke)
	}
	raw, err := result.Result.Value.MarshalJSON()
	if err != nil || len(raw) > 256<<10 {
		return fail("result", errors.New("invalid native response"), invoke)
	}
	var response map[string]any
	if json.Unmarshal(raw, &response) != nil || response == nil {
		return fail("result", errors.New("invalid native response"), invoke)
	}
	if reason, _ := response["rejection"].(string); reason != "" {
		return before(errors.New(reason))
	}
	s.URL = safeEvalStr(page, `()=>location.href`)
	title, clean := safePageProjection(page, string(raw))
	s.Title = title
	var out map[string]any
	if json.Unmarshal([]byte(s.boundSecrets.scrub(clean[0])), &out) != nil || out == nil || webMCPBoundSecret(s.boundSecrets, out) {
		return fail("result", errors.New("native result withheld"), invoke)
	}
	out["browser_version"] = version.Product
	out["untrusted"] = true
	if invoke {
		out["requires_verification"] = true
		if binding.outputSchema != nil && response["output_omitted"] != true {
			valid := webMCPValidateSchema(binding.outputSchema, response["output"], 0, true)
			out["output_schema_valid"] = valid
			if !valid {
				delete(out, "output")
				out["output_omitted"] = true
				out["omission_reason"] = "output_schema_mismatch"
			}
		}
	}
	if req.Operation == "discover" {
		s.webMCPRefs = make(map[string]webMCPBinding)
		tools, _ := out["tools"].([]any)
		for _, row := range tools {
			tool, _ := row.(map[string]any)
			ref, _ := tool["tool_ref"].(string)
			schema, _ := tool["input_schema"].(map[string]any)
			if ref == "" || schema == nil {
				continue
			}
			output, _ := tool["output_schema"].(map[string]any)
			s.webMCPRefs[ref] = webMCPBinding{
				frame: frame.ID, loader: frame.LoaderID, origin: origin,
				urlHash: sha256.Sum256([]byte(frame.URL + frame.URLFragment)), nav: s.NavCount, expires: start.Add(time.Minute),
				inputSchema: schema, outputSchema: output,
			}
		}
	}
	snapshot, err := s.snapWithPage(page, start)
	if err != nil {
		return fail("snapshot", err, invoke)
	}
	return out, snapshot, nil
}

// BindWebMCPPrincipal captures the authenticated caller when the HTTP
// session opens. A later actor cannot inherit or rebind its authority.
func (s *Session) BindWebMCPPrincipal(id [32]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.webMCPPrincipal == [32]byte{} {
		s.webMCPPrincipal = id
	}
}

func (s *Session) WebMCPPrincipalMatches(id [32]byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return id != [32]byte{} && s.webMCPPrincipal == id
}
