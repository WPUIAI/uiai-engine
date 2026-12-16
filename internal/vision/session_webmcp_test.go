package vision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWebMCPPrincipal(t *testing.T) {
	s := new(Session)
	a, b := [32]byte{1}, [32]byte{2}
	if s.WebMCPPrincipalMatches([32]byte{}) {
		t.Fatal("empty principal matched")
	}
	s.BindWebMCPPrincipal(a)
	s.BindWebMCPPrincipal(b)
	if !s.WebMCPPrincipalMatches(a) || s.WebMCPPrincipalMatches(b) {
		t.Fatal("principal rebound")
	}

}

func TestWebMCPValidate(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal([]byte(`{"type":"object","required":["n"],"properties":{"n":{"type":"integer","minimum":1},"letters":{"type":"array","items":{"type":"string","enum":["a","b"]}}}}`), &schema); err != nil {
		t.Fatal(err)
	}
	for input, ok := range map[string]bool{`{"n":1}`: true, `{"n":2,"letters":["b"]}`: true, `{"n":-1}`: false, `{"n":1.1}`: false, `{"n":1,"letters":["c"]}`: false, `{"n":"8"}`: false, `{"n":2,"secret":"x"}`: false, `{}`: false} {
		var v any
		if err := json.Unmarshal([]byte(input), &v); err != nil {
			t.Fatal(err)
		}
		if webMCPValid(schema, v, 0) != ok {
			t.Errorf("unexpected validation for %s", input)
		}
	}
}

// Exercise the same managed UIAI session and privacy boundary as the HTTP
// routes. Loopback is a secure context; no browser security overrides, page
// polyfill or alternate automation driver are used by this test.
func TestWebMCPNativeSession(t *testing.T) {
	if os.Getenv("UIAI_WEBMCP_TESTS") != "1" {
		t.Skip("set UIAI_WEBMCP_TESTS=1 to require native browser support")
	}
	const fixture = `<!doctype html><meta charset="utf-8">
<form toolname="save_form" tooldescription="Save via form" toolautosubmit>
<input name="text" type="text" required><button type=submit>Save</button></form>
<button id="remove">Remove</button><button id="refresh">Replace</button><p id="result">initial</p>
<script>
const result=document.querySelector('#result');
document.forms[0].onsubmit=e=>{
 e.preventDefault();
 result.textContent="form:"+document.forms[0].elements.text.value;
 e.respondWith(Promise.resolve("saved"));
};
let cancel=new AbortController();
document.querySelector('#remove').onclick=()=>cancel.abort();
const register=()=>document.modelContext.registerTool({name:"save_script",description:"Save via script",
inputSchema:{type:"object",properties:{text:{type:"string"}},required:["text"]},
outputSchema:{type:"object",properties:{saved:{type:"boolean"}},required:["saved"],additionalProperties:true},
execute:async({text})=>{
  result.textContent="script:"+text;
  if(text==="ambiguous") throw Error("private-callback-error");
  if(text==="slow") return await new Promise(resolve=>setTimeout(()=>resolve("saved"),3000));
  if(text==="catalog") return {saved:true,items:"x".repeat(20570)};
  if(text==="oversize") return {saved:true,items:"x".repeat(65536)};
  if(text==="bad_schema") return "invalid-output";
  if(text==="redact") return {saved:true,sensitive:"synthetic-bound-private"};
  return {saved:true};
}},{signal:cancel.signal});
register();
for(let i=0;i<22;i++){
  document.modelContext.registerTool({
    name:"fixture_"+i, description:"Large registry entry "+i,
    inputSchema:{type:"object",properties:{}},
    execute:async()=>{result.textContent="fixture_"+i;return "saved";}
  });
}
document.querySelector('#refresh').onclick=async()=>{
  cancel.abort(); cancel=new AbortController(); await register();
};

</script>`
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<form toolname="child_frame" tooldescription="Not a top-level tool"><input name="text"></form>`)
	}))
	defer child.Close()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/frame" {
			fmt.Fprint(w, `<form toolname="local_frame" tooldescription="Not a top-level tool"><input name="text"></form>`)
			return
		}
		fmt.Fprint(w, fixture, `<iframe src="/frame"></iframe><iframe src="`, child.URL, `"></iframe>`)
	}))
	defer site.Close()
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := NewSessionManager(pool)
	defer manager.CloseAll()
	s, _, err := manager.Open(site.URL, 640, 480)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	run := func(req WebMCPRequest) map[string]any {
		t.Helper()
		out, snap, e := s.WebMCPContext(ctx, req)
		if e != nil || snap == nil {
			t.Fatalf("%s: %v (%v)", req.Operation, e, errors.Unwrap(e))
		}
		if out["supported"] != true || out["origin"] != site.URL || out["untrusted"] != true {
			t.Fatalf("wrong status: %v", out)
		}
		return out
	}
	status := run(WebMCPRequest{Operation: "status"})
	t.Logf("Native browser %s, methods: %v", status["browser_version"], status["methods"])
	if !strings.Contains(fmt.Sprint(status["native_members"]), "getTools") {
		t.Fatal("missing runtime member discovery")
	}
	if status["methods"].(map[string]any)["toolchange"] != true {
		t.Fatal("native registry invalidation events not supported")
	}
	discover := func(name string) WebMCPRequest {
		t.Helper()
		out := run(WebMCPRequest{Operation: "discover", Query: strings.ToUpper(name)})
		tools, _ := out["tools"].([]any)
		for _, row := range tools {
			if strings.Contains(row.(map[string]any)["name"].(string), "_frame") {
				t.Fatal("iframe tool crossed main-frame boundary")
			}
		}
		for _, row := range tools {
			tool := row.(map[string]any)
			if tool["name"] == name {
				return WebMCPRequest{Operation: "invoke", Origin: site.URL, ToolRef: tool["tool_ref"].(string), Input: json.RawMessage(`{"text":"done"}`)}
			}
		}
		t.Fatalf("missing native tool %s; got %v", name, out)
		return WebMCPRequest{}
	}
	reject := func(req WebMCPRequest) {
		t.Helper()
		_, _, err := s.WebMCPContext(ctx, req)
		var ae *SessionActionError
		if !errors.As(err, &ae) || ae.EffectsPossible {
			t.Fatalf("expected predispatch rejection, got %v", err)
		}
	}
	reject(WebMCPRequest{Operation: "discover", Query: "bad\nfilter"})
	reject(WebMCPRequest{Operation: "discover", Query: strings.Repeat("長", 129)})
	run(WebMCPRequest{Operation: "discover", Query: strings.Repeat("長", 128)})
	frames := run(WebMCPRequest{Operation: "discover", Query: "_frame"})
	if len(frames["tools"].([]any)) != 0 {
		t.Fatal("child-frame tool escaped into discovery")
	}
	initial := run(WebMCPRequest{Operation: "discover"})
	visible := map[string]bool{}
	for _, item := range initial["tools"].([]any) {
		visible[item.(map[string]any)["name"].(string)] = true
	}
	if len(visible) != 16 || initial["truncated"] != true {
		t.Fatalf("discovery bounds missing: %d tools", len(visible))
	}
	for i := 0; i < 22; i++ {
		name := fmt.Sprintf("fixture_%d", i)
		if visible[name] {
			continue
		}
		// Exercise a tool outside the initial window without assuming
		// registration order or querying an exact case-sensitive key.
		req := discover(name)
		req.Input = json.RawMessage(`{}`)
		run(req)
		page, err := s.ReadPage(ReadOptions{Selector: "#result"})
		if err != nil || strings.TrimSpace(page.Text) != name {
			t.Fatalf("filtered tool result missing: %v %v", page, err)
		}
		break
	}
	for _, kind := range []string{"script", "form"} {
		req := discover("save_" + kind)
		bad := req
		bad.Origin = "https://other.invalid"
		reject(bad)
		bad = req
		bad.Input = json.RawMessage(`{"text":42}`)
		reject(bad)
		s.BindSecret("synthetic-bound-private", "private")
		bad.Input = json.RawMessage(`{"text":"synthetic-bound-\u0070rivate"}`)
		reject(bad)
		out := run(req)
		if kind == "script" && out["output_schema_valid"] == false {
			t.Fatalf("valid native output withheld: %v", out)
		}
		if out["requires_verification"] != true {
			t.Fatal("missing independent verification requirement")
		}
		page, err := s.ReadPage(ReadOptions{Selector: "#result"})
		if err != nil || !strings.Contains(page.Text, kind+":done") {
			t.Fatalf("native %s result missing: %v %v", kind, page, err)
		}
		reject(req)
	}
	req := discover("save_script")
	req.Input = json.RawMessage(`{"text":"redact"}`)
	redacted, err := json.Marshal(run(req))
	if err != nil || strings.Contains(string(redacted), "synthetic-bound-private") {
		t.Fatal("native callback result leaked bound credential")
	}
	req = discover("save_script")
	req.Input = json.RawMessage(`{"text":"catalog"}`)
	catalog, _ := run(req)["output"].(map[string]any)
	if items, _ := catalog["items"].(string); len(items) != 20570 {
		t.Fatal("a normal catalog should not be truncated to the input budget")
	}
	req = discover("save_script")
	req.Input = json.RawMessage(`{"text":"oversize"}`)
	if large := run(req); large["output"] != nil || large["omission_reason"] != "output_size_limit" {
		t.Fatal("oversized output must be explicitly withheld")
	}
	req = discover("save_script")
	req.Input = json.RawMessage(`{"text":"bad_schema"}`)
	badResult := run(req)
	if badResult["output_schema_valid"] != nil && (badResult["output_schema_valid"] != false || badResult["output"] != nil) {
		t.Fatal("invalid native output passed declared schema")
	}
	t.Logf("native output schema surfaced: %t", badResult["output_schema_valid"] != nil)
	for _, value := range []string{"ambiguous", "slow"} {
		req = discover("save_script")
		req.Input = json.RawMessage(fmt.Sprintf(`{"text":"%s"}`, value))
		caller, cancel := context.WithTimeout(ctx, time.Second)
		_, _, e := s.WebMCPContext(caller, req)
		cancel()
		var ae *SessionActionError
		if !errors.As(e, &ae) || !ae.EffectsPossible || strings.Contains(e.Error(), "private-callback-error") {
			t.Fatalf("ambiguous dispatch lost its uncertainty or privacy: %v", e)
		}
		reject(req)
		page, readErr := s.ReadPage(ReadOptions{Selector: "#result"})
		if readErr != nil || !strings.Contains(page.Text, "script:"+value) {
			t.Fatalf("uncertain operation was not dispatched: %v %v", page, readErr)
		}
	}
	req = discover("save_script")
	if _, err := s.Click("#refresh"); err != nil {
		t.Fatal(err)
	}
	reject(req)
	req = discover("save_script")
	if _, err := s.Click("#remove"); err != nil {
		t.Fatal(err)
	}
	reject(req)
	req = discover("save_form")
	if _, err := s.Navigate(site.URL); err != nil {
		t.Fatal(err)
	}
	reject(req)
}

func TestWebMCPDisabledIgnoresPageShim(t *testing.T) {
	if os.Getenv("UIAI_WEBMCP_TESTS") != "1" {
		t.Skip("set UIAI_WEBMCP_TESTS=1 to check managed opt-out")
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<p>Page-defined object is not native</p><script>
Object.defineProperty(Document.prototype,"modelContext",{get(){return {
 registerTool(){}, getTools(){return []}, executeTool(){}, ontoolchange:null
}}});</script>`)
	}))
	defer site.Close()
	disabled := false
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 1, AllowPrivateURLs: true, WebMCP: &disabled})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := NewSessionManager(pool)
	defer manager.CloseAll()
	s, _, err := manager.Open(site.URL, 640, 480)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := s.WebMCPContext(context.Background(), WebMCPRequest{Operation: "discover"})
	if err != nil || out["supported"] != false || out["reason"] == nil || out["tools"] != nil {
		t.Fatalf("disabled native API reported an empty or supported registry: %v %v", out, err)
	}
}

func TestWebMCPOutputExtensionsAreNotInputPermissions(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"state": map[string]any{"type": "string"}}, "required": []any{"state"}, "additionalProperties": true}
	value := map[string]any{"state": "read", "result": map[string]any{"observed": true}}
	if webMCPValid(schema, value, 0) || !webMCPValidateSchema(schema, value, 0, true) {
		t.Fatal("incorrect direction for response extensions")
	}
	delete(value, "state")
	if webMCPValidateSchema(schema, value, 0, true) {
		t.Fatal("missing required field")
	}
}

// #342: the verify leg is an INDEPENDENT read-back that does not depend on a
// tool_ref, so it still works after invoke consumed the ref. It re-reads the
// live registry (confirming a named tool is still registered) and the caller
// cross-checks the invoke's effect against the returned snapshot.
func TestWebMCPVerifyReadback(t *testing.T) {
	if os.Getenv("UIAI_WEBMCP_TESTS") != "1" {
		t.Skip("set UIAI_WEBMCP_TESTS=1 to require native browser support")
	}
	const fixture = `<!doctype html><meta charset="utf-8">
<p id="result">initial</p>
<script>
const result=document.querySelector('#result');
document.modelContext.registerTool({name:"write_result",description:"Write to #result",
inputSchema:{type:"object",properties:{text:{type:"string"}},required:["text"]},
outputSchema:{type:"object",properties:{ok:{type:"boolean"}},required:["ok"],additionalProperties:true},
execute:async({text})=>{result.textContent="wrote:"+text;return {ok:true};}});
</script>`
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, fixture)
	}))
	defer site.Close()
	pool, err := NewPoolWithConfig(PoolConfig{MaxPages: 1, AllowPrivateURLs: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	manager := NewSessionManager(pool)
	defer manager.CloseAll()
	s, _, err := manager.Open(site.URL, 640, 480)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	run := func(req WebMCPRequest) map[string]any {
		t.Helper()
		out, snap, e := s.WebMCPContext(ctx, req)
		if e != nil || snap == nil {
			t.Fatalf("%s: %v (%v)", req.Operation, e, errors.Unwrap(e))
		}
		if out["supported"] != true {
			t.Fatalf("webmcp unsupported: %v", out)
		}
		return out
	}
	disc := run(WebMCPRequest{Operation: "discover"})
	var ref string
	for _, row := range disc["tools"].([]any) {
		if row.(map[string]any)["name"] == "write_result" {
			ref = row.(map[string]any)["tool_ref"].(string)
		}
	}
	if ref == "" {
		t.Fatal("write_result not discovered")
	}
	inv := run(WebMCPRequest{Operation: "invoke", Origin: site.URL, ToolRef: ref, Input: json.RawMessage(`{"text":"hello"}`)})
	if inv["requires_verification"] != true {
		t.Fatal("invoke should require verification")
	}
	// The invoke's effect must be independently visible on the page.
	page, err := s.ReadPage(ReadOptions{Selector: "#result"})
	if err != nil || strings.TrimSpace(page.Text) != "wrote:hello" {
		t.Fatalf("invoke effect not visible: %q %v", page.Text, err)
	}
	// Verify by name AFTER invoke consumed the ref: registration must survive.
	ver := run(WebMCPRequest{Operation: "verify", Query: "write_result"})
	if ver["verified"] != true || ver["tool_name"] != "write_result" {
		t.Fatalf("verify should confirm registration post-invoke: %v", ver)
	}
	tools, _ := ver["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("verify should return exactly the named tool: %v", ver["tools"])
	}
	// A missing tool verifies false, not an error.
	if miss := run(WebMCPRequest{Operation: "verify", Query: "no_such_tool"}); miss["verified"] != false {
		t.Fatalf("verify of missing tool should be false: %v", miss)
	}
	// Verify-all (no query) lists the registry.
	if all := run(WebMCPRequest{Operation: "verify"}); all["verified"] != true {
		t.Fatalf("verify-all should be true: %v", all)
	}
}
