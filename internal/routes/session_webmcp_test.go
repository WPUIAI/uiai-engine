package routes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/WPUIAI/uiai-engine/internal/auth"
	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/WPUIAI/uiai-engine/internal/observability"
	"github.com/WPUIAI/uiai-engine/internal/vision"
	"github.com/go-chi/chi/v5"
)

func TestWebMCPHTTPStrictRequest(t *testing.T) {
	const good = `{"confirmed":true,"origin":"https://test.invalid","tool_ref":"ref","input":{"nested":[1,false,null,"ok"]}}`
	for _, op := range []string{"status", "discover"} {
		if got, code := decodeWebMCPRequest(strings.NewReader("{}"), op); code != "" || got.Operation != op {
			t.Fatalf("%s: valid request rejected", op)
		}
		if _, code := decodeWebMCPRequest(strings.NewReader(good), op); code == "" {
			t.Fatalf("%s accepted invocation data", op)
		}
	}
	got, code := decodeWebMCPRequest(strings.NewReader(good), "invoke")
	if code != "" || got.ToolRef != "ref" || got.Origin != "https://test.invalid" || string(got.Input) != `{"nested":[1,false,null,"ok"]}` {
		t.Fatal("lost validated fields")
	}
	for i, raw := range []string{
		"", "null", "[]", "{}", good + "{}", good[:len(good)-1],
		strings.Replace(good, `"confirmed"`, `"query":"show","confirmed"`, 1),
		strings.Replace(good, "true", "false", 1),
		strings.Replace(good, "true", `"true"`, 1),
		strings.Replace(good, `"confirmed"`, `"confirmed":false,"confirmed"`, 1),
		strings.Replace(good, "confirmed", "CONFIRMED", 1),
		strings.Replace(good, "test.invalid", "test.invalid/path", 1),
		strings.Replace(good, "test.invalid", "user@test.invalid", 1),
		strings.Replace(good, `"nested"`, `"nested":true,"nested"`, 1),
		strings.Replace(good, "nested", "password", 1),
		strings.Replace(good, `"ok"`, `"Bearer synthetic-value"`, 1),
		strings.Replace(good, `"ok"`, `"`+strings.Repeat("x", 16384)+`"`, 1),
		strings.Replace(good, `"ok"`, strings.Repeat("[", 33)+"0"+strings.Repeat("]", 33), 1),
		strings.Replace(good, `"input":`, `"input":null,"extra":`, 1),
		strings.Replace(good, `"input":`, `"input":[],"override":`, 1),
	} {
		if _, code := decodeWebMCPRequest(strings.NewReader(raw), "invoke"); code == "" {
			t.Errorf("unsafe input %d allowed", i)
		}
	}
}

func TestWebMCPHTTPDiscoveryQuery(t *testing.T) {
	for _, query := range []string{"", "save draft", strings.Repeat("界", 128)} {
		raw := fmt.Sprintf(`{"query":%q}`, query)
		if body, code := decodeWebMCPRequest(strings.NewReader(raw), "discover"); code != "" || body.Query != query {
			t.Fatal("lost valid query")
		}
		if _, code := decodeWebMCPRequest(strings.NewReader(raw), "status"); code == "" {
			t.Fatal("status accepted query")
		}
	}
	for i, raw := range []string{
		`{"query":null}`, `{"query":1}`, `{"query":[]}`, `{"Query":"show"}`,
		`{"query":"a","query":"b"}`, `{"query":"a","other":false}`,
		`{"query":"a\nb"}`, `{"query":"\u0000"}`, `{"query":"\u0085"}`,
		fmt.Sprintf(`{"query":%q}`, strings.Repeat("界", 129)),
	} {
		if _, code := decodeWebMCPRequest(strings.NewReader(raw), "discover"); code == "" {
			t.Errorf("invalid discovery query %d allowed", i)
		}
	}
}

func TestWebMCPHTTPPrincipal(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/session", nil)
	if webMCPPrincipal(req) != [32]byte{} {
		t.Fatal("unauthenticated remote caller admitted")
	}
	req.RemoteAddr = "127.0.0.1:1234"
	local := webMCPPrincipal(req)
	req.Header.Set("Authorization", "Bearer invalid")
	if local == [32]byte{} || webMCPPrincipal(req) != [32]byte{} {
		t.Fatal("invalid credential treated as anonymous local principal")
	}
	key := func(token string) [32]byte {
		return webMCPPrincipal(req.WithContext(auth.ContextWithIdentity(req.Context(), &auth.Identity{ClientID: "local-vps", APIKey: token})))
	}
	if key("one") == local || key("one") != key("one") || key("one") == key("two") {
		t.Fatal("incorrect caller binding")
	}
}

func TestWebMCPHTTPAmbiguousEffect(t *testing.T) {
	for _, phase := range []string{"dispatch", "publication"} {
		w := httptest.NewRecorder()
		if phase == "dispatch" {
			webMCPFailure(w, nil, &vision.SessionActionError{Operation: "webmcp", Phase: phase, Cause: context.Canceled, EffectsPossible: true})
		} else {
			req := httptest.NewRequest(http.MethodPost, "/api/session/id/webmcp/invoke", nil)
			writeWebMCPResult(w, req, &config.Config{}, nil, "invoke", map[string]any{"output": "unverified"}, &vision.SnapResult{Screenshot: "invalid-base64!"})
		}
		var body observability.ErrorEnvelope
		if json.Unmarshal(w.Body.Bytes(), &body) != nil || w.Code != 409 || body.Retryable || body.ErrorClass != "pending_side_effect_unknown" ||
			body.Details["retry_requires_reobservation"] != true || body.Details["action_phase"] != phase || strings.Contains(w.Body.String(), "unverified") {
			t.Fatalf("%s: uncertain effect must not be repeated", phase)
		}
	}
}

func TestWebMCPHTTPBrowser(t *testing.T) {
	if os.Getenv("UIAI_WEBMCP_TESTS") != "1" {
		t.Skip("set UIAI_WEBMCP_TESTS=1 to require native browser support")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/challenge" {
			fmt.Fprint(w, `<!doctype html><input type="password">`)
			return
		}
		fmt.Fprint(w, `<!doctype html><p id="answer">initial</p><script>
document.modelContext.registerTool({name:"show",description:"Write the message",
 inputSchema:{type:"object",properties:{msg:{type:"string"}},required:["msg"]},
 execute:async ({msg})=>{document.getElementById("answer").textContent=msg;return "ok";}});
</script>`)
	}))
	defer site.Close()
	pool, err := vision.NewPoolWithConfig(vision.PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	sm := vision.NewSessionManager(pool)
	defer sm.CloseAll()
	cfg := &config.Config{Storage: config.StorageConfig{DataDir: t.TempDir()}}
	router := chi.NewRouter()
	router.Use(auth.New(cfg).Middleware)
	router.Route("/api/session", func(r chi.Router) { MountSessionRoutes(r, cfg, sm, nil) })
	// Use two separately authenticated principals, not actor_ref labels.
	t.Setenv("UIAI_LOCAL_API_TOKENS", "fixture-one,fixture-two")
	post := func(path, raw, caller, origin string, want int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/session"+path, strings.NewReader(raw))
		if caller != "" {
			req.Header.Set("Authorization", "Bearer "+caller)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var out map[string]any
		if w.Code != want || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: status %d, want %d", path, w.Code, want)
		}
		return out
	}
	const owner = "fixture-one"
	open := post("", fmt.Sprintf(`{"url":%q}`, site.URL), owner, "", 200)
	id := open["session"].(map[string]any)["id"].(string)
	root := "/" + id + "/webmcp/"
	for _, op := range []string{"status", "discover", "invoke"} {
		post(root+op, "{}", "", "", 401)
		post(root+op, "{}", "fixture-two", "", 404)
		post(root+op, "{}", owner, "https://untrusted.invalid", 403)
	}
	status := post(root+"status", "{}", owner, "", 200)
	if status["result"].(map[string]any)["supported"] != true || status["untrusted"] != true || status["epwa_delivery"] == nil {
		t.Fatal("native status or evidence missing")
	}
	catalog := post(root+"discover", "{}", owner, "", 200)["result"].(map[string]any)
	tools, _ := catalog["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("expected one native tool, found %d", len(tools))
	}
	ref := tools[0].(map[string]any)["tool_ref"].(string)
	raw := fmt.Sprintf(`{"confirmed":true,"origin":%q,"tool_ref":%q,"input":{"msg":"verified"}}`, site.URL, ref)
	post(root+"invoke", strings.Replace(raw, "true", "false", 1), owner, "", 403)
	post(root+"invoke", strings.Replace(raw, "verified", "password=synthetic", 1), owner, "", 400)
	post(root+"invoke", strings.Replace(raw, `"verified"`, "42", 1), owner, "", 409)
	post(root+"invoke", raw, "fixture-two", "", 404)
	done := post(root+"invoke", raw, owner, "", 200)
	if done["requires_verification"] != true || done["untrusted"] != true || done["artifact_ref"] == nil {
		t.Fatal("invocation lost trust/evidence boundaries")
	}
	post(root+"invoke", raw, owner, "", 409)
	s, ok := sm.Get(id)
	if !ok {
		t.Fatal("lost session")
	}
	page, err := s.ReadPage(vision.ReadOptions{Selector: "#answer"})
	if err != nil || !strings.Contains(page.Text, "verified") {
		t.Fatal("missing independent readback")
	}
	post("/"+id+"/navigate", fmt.Sprintf(`{"url":%q}`, site.URL+"/challenge"), owner, "", 200)
	blocked := post(root+"discover", "{}", owner, "", 409)
	if blocked["code"] != "auth_challenge_pending" || blocked["session"] != nil {
		t.Fatal("challenge must suppress page tool data")
	}
	post(root+"status", "{}", "fixture-two", "", 404)
}

// #342: verify accepts an empty body (verify-all) or a query (verify a named
// tool), and rejects invocation-shaped data the way status/discover do.
func TestWebMCPHTTPVerifyQuery(t *testing.T) {
	for _, query := range []string{"", "save_form", strings.Repeat("界", 128)} {
		raw := fmt.Sprintf(`{"query":%q}`, query)
		if body, code := decodeWebMCPRequest(strings.NewReader(raw), "verify"); code != "" || body.Query != query {
			t.Fatal("lost valid verify query")
		}
	}
	if _, code := decodeWebMCPRequest(strings.NewReader("{}"), "verify"); code != "" {
		t.Fatal("verify-all (empty body) rejected")
	}
	if _, code := decodeWebMCPRequest(strings.NewReader(`{"confirmed":true}`), "verify"); code == "" {
		t.Fatal("verify accepted invocation data")
	}
	if _, code := decodeWebMCPRequest(strings.NewReader(`{"query":"x"}`), "status"); code == "" {
		t.Fatal("status accepted query")
	}
	for i, raw := range []string{
		`{"query":null}`, `{"query":1}`, `{"query":[]}`, `{"Query":"x"}`,
		`{"query":"a","query":"b"}`, `{"query":"a\nb"}`,
		fmt.Sprintf(`{"query":%q}`, strings.Repeat("界", 129)),
	} {
		if _, code := decodeWebMCPRequest(strings.NewReader(raw), "verify"); code == "" {
			t.Errorf("invalid verify query %d allowed", i)
		}
	}
}
