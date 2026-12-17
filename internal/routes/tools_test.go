package routes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/WPUIAI/uiai-engine/internal/config"
	"github.com/go-chi/chi/v5"
)

func TestRankedToolSearchPrefersExactNameOverDescription(t *testing.T) {
	matches := rankedToolSearch(openAITools(), "eval_async")
	if len(matches) == 0 {
		t.Fatal("expected eval_async search matches")
	}
	if got := matches[0]["name"]; got != "browser_eval_async" {
		t.Fatalf("expected browser_eval_async first, got %v", got)
	}
}

func TestWebMCPBrokerToolsExposeBoundedAgentContract(t *testing.T) {
	matches := rankedToolSearch(openAITools(), "webmcp")
	if len(matches) != 4 {
		t.Fatalf("expected exactly four WebMCP broker tools, got %d", len(matches))
	}
	for _, source := range []struct {
		tools  []map[string]any
		schema string
	}{{matches, "parameters"}, {mcpTools()["tools"].([]map[string]any), "inputSchema"}} {
		for _, op := range []string{"status", "discover", "invoke", "verify"} {
			name := "browser_webmcp_" + op
			var found int
			for _, tool := range source.tools {
				if tool["name"] != name {
					continue
				}
				found++
				schema := tool[source.schema].(map[string]any)
				props := schema["properties"].(map[string]any)
				required := []string{"session_id"}
				optional := 1 // focusa_scope
				if op == "discover" || op == "verify" {
					optional++
					query := props["query"].(map[string]any)
					if query["type"] != "string" || query["maxLength"] != 128 || query["pattern"] == nil {
						t.Fatalf("%s missing bounded tool name query", name)
					}
				}
				if op == "invoke" {
					required = append(required, "origin", "tool_ref", "input", "confirmed")
					if props["input"].(map[string]any)["type"] != "object" || props["confirmed"].(map[string]any)["const"] != true {
						t.Fatal("invoke requires structured arguments and explicit confirmation")
					}
				}
				if !slices.Equal(schema["required"].([]string), required) || schema["additionalProperties"] != false || len(props) != len(required)+optional || props["focusa_scope"] == nil {
					t.Fatalf("%s %s unexpected inputs: %+v", source.schema, name, schema)
				}
				for _, key := range required {
					if props[key] == nil {
						t.Fatalf("%s missing %s", name, key)
					}
				}
				if !strings.Contains(strings.Join(tool["workflow_hints"].([]string), " "), "untrusted") {
					t.Fatalf("%s missing untrusted-content guidance", name)
				}
			}
			if found != 1 {
				t.Fatalf("%s: expected one %s, got %d", source.schema, name, found)
			}
		}
	}
}

func TestRankedToolSearchKeepsDiagnosticsDiscoverable(t *testing.T) {
	matches := rankedToolSearch(openAITools(), "diagnostics")
	if len(matches) == 0 {
		t.Fatal("expected diagnostics search matches")
	}
	found := false
	for _, match := range matches {
		if match["name"] == "browser_diagnostics" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected browser_diagnostics in diagnostics search results")
	}
}

func TestRankedToolSearchHandlesMultiTokenVisualFailureDiagnostics(t *testing.T) {
	matches := rankedToolSearch(openAITools(), "visual failure diagnostics")
	if len(matches) == 0 {
		t.Fatal("expected multi-token visual failure diagnostics search matches")
	}
	if got := matches[0]["name"]; got != "browser_diagnostics" {
		t.Fatalf("expected browser_diagnostics first, got %v", got)
	}
}

func TestAgentBootstrapCardOrientsLocalAndRemoteAgents(t *testing.T) {
	cfg := &config.Config{Server: config.ServerConfig{Host: "127.0.0.1", Port: 7456}}
	card := agentBootstrapCard(cfg)
	if got := card["service"]; got != "uiai-engine" {
		t.Fatalf("expected service uiai-engine, got %v", got)
	}
	if got := card["base_url"]; got != "http://127.0.0.1:7456" {
		t.Fatalf("expected real base_url, got %v", got)
	}
	discovery, ok := card["discovery"].(map[string]string)
	if !ok {
		t.Fatal("expected string discovery map")
	}
	for _, key := range []string{"agent_card", "search", "openai", "mcp", "health", "metrics"} {
		if discovery[key] == "" {
			t.Fatalf("expected discovery key %s", key)
		}
	}
	hints, ok := card["search_hints"].([]string)
	if !ok {
		t.Fatal("expected search_hints slice")
	}
	foundDiagnostics := false
	for _, hint := range hints {
		if hint == "diagnostics" {
			foundDiagnostics = true
			break
		}
	}
	if !foundDiagnostics {
		t.Fatal("expected diagnostics search hint")
	}
}

func TestMountToolsDiscoveryServesDocsEndpoint(t *testing.T) {
	r := chi.NewRouter()
	MountToolsDiscovery(r, nil)
	req := httptest.NewRequest(http.MethodGet, "/docs", nil)
	res := httptest.NewRecorder()
	r.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", res.Code, res.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if body["schema"] != "uiai.agent_docs.v1" {
		t.Fatalf("unexpected schema: %#v", body)
	}
}

func TestAgentDocsExamplesShape(t *testing.T) {
	docs := agentDocsExamples()
	if docs["schema"] != "uiai.agent_docs.v1" {
		t.Fatalf("unexpected docs schema: %v", docs["schema"])
	}
	links, ok := docs["doc_links"].([]map[string]string)
	if !ok || len(links) == 0 {
		t.Fatalf("expected doc links, got %#v", docs["doc_links"])
	}
	foundRemoteAuth := false
	for _, link := range links {
		if link["path"] == "docs/REMOTE_AUTH_EXAMPLES.md" {
			foundRemoteAuth = true
		}
	}
	if !foundRemoteAuth {
		t.Fatalf("expected remote auth doc link in %#v", links)
	}
	examples, ok := docs["quick_examples"].([]map[string]any)
	if !ok || len(examples) < 3 {
		t.Fatalf("expected quick examples, got %#v", docs["quick_examples"])
	}
	auth := docs["auth_classification"].(map[string]string)
	if auth["endpoint"] != "/api/tools/docs" || auth["mode"] != "public" {
		t.Fatalf("unexpected auth classification: %#v", auth)
	}
	tools := docs["relevant_tools"].([]string)
	if !containsString(tools, "uiai_focusa_packet_compose") {
		t.Fatalf("expected packet composer in relevant tools: %#v", tools)
	}
}

func TestUtilityToolsExposeAgentCardAndSearch(t *testing.T) {
	tools := openAITools()
	found := map[string]bool{}
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		if name == "uiai_agent_card" || name == "uiai_tool_search" {
			found[name] = true
		}
	}
	for _, name := range []string{"uiai_agent_card", "uiai_tool_search"} {
		if !found[name] {
			t.Fatalf("expected %s in OpenAI tool definitions", name)
		}
	}

	matches := rankedToolSearch(tools, "agent card")
	if len(matches) == 0 || matches[0]["name"] != "uiai_agent_card" {
		t.Fatalf("expected agent card search to prefer uiai_agent_card, got %#v", matches)
	}
}

func TestBrowserReadToolIsDiscoverableForWebSurfing(t *testing.T) {
	tools := openAITools()
	matches := rankedToolSearch(tools, "read")
	if len(matches) == 0 || matches[0]["name"] != "browser_read" {
		t.Fatalf("expected read search to prefer browser_read, got %#v", matches)
	}
	matches = rankedToolSearch(tools, "extract")
	found := false
	for _, match := range matches {
		if match["name"] == "browser_read" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected extract search to include browser_read")
	}
}

func TestToolGraphIncludesFocusaAndRelations(t *testing.T) {
	graph := toolGraph()
	if graph["schema"] != "uiai.tool_graph.v1" {
		t.Fatalf("unexpected graph schema: %v", graph["schema"])
	}
	focusa, ok := graph["focusa_integration"].(map[string]any)
	if !ok {
		t.Fatal("expected focusa_integration metadata")
	}
	evidenceRefs, ok := focusa["evidence_refs"].([]string)
	if !ok || !containsString(evidenceRefs, "uiai-search:<provider>:<query-hash>:<rank>") {
		t.Fatalf("expected search evidence ref in Focusa graph metadata: %#v", focusa["evidence_refs"])
	}
	relations := toolRelations()
	if !containsString(relations["browser_diagnostics"], "focusa_browser_diagnostics_intake") {
		t.Fatalf("expected browser_diagnostics to route to Focusa intake: %#v", relations["browser_diagnostics"])
	}
	tools := openAITools()
	foundGraph := false
	for _, tool := range tools {
		if tool["name"] == "uiai_tool_graph" {
			foundGraph = true
		}
		if tool["name"] == "browser_open" && !containsString(tool["related_tools"].([]string), "focusa_browser_diagnostics_intake") {
			t.Fatalf("expected browser_open related_tools to include Focusa intake: %#v", tool["related_tools"])
		}
	}
	if !foundGraph {
		t.Fatal("expected uiai_tool_graph in tool list")
	}
}

func TestVisualToolContractsAdvertiseOnlyMandatoryEPWADelivery(t *testing.T) {
	var screenshot, fpv map[string]any
	for _, tool := range openAITools() {
		switch tool["name"] {
		case "browser_screenshot":
			screenshot = tool
		case "browser_fpv_share":
			fpv = tool
		}
	}
	if screenshot == nil || fpv == nil {
		t.Fatalf("missing visual tool definitions: screenshot=%v fpv=%v", screenshot != nil, fpv != nil)
	}
	properties := screenshot["parameters"].(map[string]any)["properties"].(map[string]any)
	output := properties["output"].(map[string]any)
	enums := output["enum"].([]string)
	if output["default"] != "epwa" || len(enums) != 1 || enums[0] != "epwa" {
		t.Fatalf("browser_screenshot advertises a raw output escape: %#v", output)
	}
	if description := screenshot["description"].(string); !strings.Contains(description, "durable HTTPS viewer") || strings.Contains(description, "base64") {
		t.Fatalf("browser_screenshot delivery description drifted: %q", description)
	}
	if description := fpv["description"].(string); !strings.Contains(description, "ephemeral and never evidence delivery") || !strings.Contains(description, "EPWA") {
		t.Fatalf("FPV description does not separate operational mirrors from delivery: %q", description)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestToolGraphIncludesFocusaPacketWorkflow(t *testing.T) {
	graph := toolGraph()
	focusa := graph["focusa_integration"].(map[string]any)
	if focusa["packet_schema"] != "uiai.focusa_research_diagnostics_packet.v1" {
		t.Fatalf("missing packet schema: %#v", focusa)
	}
	surfaces := focusa["packet_metadata_surfaces"].([]string)
	for _, want := range []string{"search", "browser_read", "browser_snapshot", "browser_diagnostics", "structured_errors", "screenshot", "share"} {
		if !containsString(surfaces, want) {
			t.Fatalf("missing packet surface %s in %#v", want, surfaces)
		}
	}
	workflows := graph["workflows"].([]map[string]any)
	found := false
	for _, workflow := range workflows {
		if workflow["name"] == "focusa_research_packet" {
			found = true
			if workflow["schema"] != "uiai.focusa_research_diagnostics_packet.v1" {
				t.Fatalf("workflow schema mismatch: %#v", workflow)
			}
			steps := workflow["steps"].([]string)
			for _, want := range []string{"uiai_focusa_packet_build", "focusa_evidence_capture or focusa_browser_diagnostics_intake"} {
				if !containsString(steps, want) {
					t.Fatalf("missing workflow step %s in %#v", want, steps)
				}
			}
		}
	}
	if !found {
		t.Fatal("missing focusa_research_packet workflow")
	}
	relations := toolRelations()
	if !containsString(relations["browser_read"], "uiai_focusa_packet_build") || !containsString(relations["browser_diagnostics"], "uiai_focusa_packet_build") {
		t.Fatalf("missing packet builder relations: %#v", relations)
	}
}

func TestCaptureToolSchemasExposeCallerEvidenceScope(t *testing.T) {
	required := map[string]bool{"browser_open": false, "browser_screenshot": false, "screenshot": false, "uiai_focusa_packet_compose": false}
	for _, tool := range openAITools() {
		name, _ := tool["name"].(string)
		if _, ok := required[name]; !ok {
			continue
		}
		params := tool["parameters"].(map[string]any)
		props := params["properties"].(map[string]any)
		scope, ok := props["focusa_scope"].(map[string]any)
		if !ok || scope["type"] != "object" {
			t.Fatalf("%s drops caller evidence scope from discovery", name)
		}
		required[name] = true
	}
	for name, found := range required {
		if !found {
			t.Fatalf("missing capture tool %s", name)
		}
	}
}

func TestExactQualifiedToolLookupDoesNotExpandIntoUnrelatedSchemas(t *testing.T) {
	for _, query := range []string{"browser_screenshot", " BROWSER_SCREENSHOT ", "browser_eval_async"} {
		got := rankedToolSearch(openAITools(), query)
		if len(got) != 1 || !strings.EqualFold(got[0]["name"].(string), strings.TrimSpace(query)) {
			t.Fatalf("exact query %q returned %d definitions", query, len(got))
		}
	}
	for _, query := range []string{"screenshot", "visual failure diagnostics", "unknown_qualified_identifier"} {
		matches := rankedToolSearch(openAITools(), query)
		if query == "unknown_qualified_identifier" && len(matches) != 0 {
			t.Fatal("unknown identifier manufactured a match")
		}
		if query != "unknown_qualified_identifier" && len(matches) == 0 {
			t.Fatalf("keyword discovery regressed for %q", query)
		}
	}
}

func TestExactToolLookupHTTPIsCompactAndConsistent(t *testing.T) {
	r := chi.NewRouter()
	MountToolsDiscovery(r, nil)
	res := httptest.NewRecorder()
	r.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/search?q=browser_screenshot", nil))
	var body struct {
		Count int              `json:"count"`
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if res.Code != 200 || body.Count != 1 || len(body.Tools) != 1 || body.Tools[0]["name"] != "browser_screenshot" {
		t.Fatalf("inconsistent compact lookup: %s", res.Body.String())
	}
	if res.Body.Len() > 4096 {
		t.Fatalf("exact lookup returned excessive schema bytes: %d", res.Body.Len())
	}
}

func TestSearchResearchToolSchemaIsBoundedAndOptional(t *testing.T) {
	matches := rankedToolSearch(openAITools(), "browser_search")
	if len(matches) != 1 {
		t.Fatal("exact search discovery not bounded")
	}
	params := matches[0]["parameters"].(map[string]any)
	properties := params["properties"].(map[string]any)
	research := properties["providers"].(map[string]any)
	if research["minItems"] != 2 || research["maxItems"] != 3 || research["uniqueItems"] != true {
		t.Fatal("research fanout bounds missing from catalog")
	}
	for _, required := range params["required"].([]string) {
		if required != "query" {
			t.Fatal("optional research became mandatory")
		}
	}
	if _, forced := properties["provider"].(map[string]any)["default"]; forced {
		t.Fatal("catalog silently pinned an omitted provider")
	}
}

func TestAuthChallengeToolsAreDiscoverableAndSecretSafe(t *testing.T) {
	wanted := map[string]bool{"browser_auth_resolve": false, "browser_auth_cancel": false}
	for _, tool := range openAITools() {
		name, _ := tool["name"].(string)
		if _, ok := wanted[name]; !ok {
			continue
		}
		params := tool["parameters"].(map[string]any)
		if params["additionalProperties"] != false {
			t.Fatalf("%s accepts undeclared auth inputs", name)
		}
		props := params["properties"].(map[string]any)
		if _, ok := props["session_id"]; !ok {
			t.Fatalf("%s missing session_id", name)
		}
		if name == "browser_auth_resolve" {
			resume := props["resume_token"].(map[string]any)
			if resume["writeOnly"] != true {
				t.Fatal("resume_token is not marked write-only")
			}
		}
		wanted[name] = true
	}
	for name, found := range wanted {
		if !found {
			t.Fatalf("missing auth tool %s", name)
		}
		matches := rankedToolSearch(openAITools(), name)
		if len(matches) != 1 || matches[0]["name"] != name {
			t.Fatalf("exact auth tool lookup failed for %s", name)
		}
	}
	mcp := mcpTools()["tools"].([]map[string]any)
	for name := range wanted {
		found := false
		for _, tool := range mcp {
			if tool["name"] == name {
				found = true
			}
		}
		if !found {
			t.Fatalf("MCP catalog missing %s", name)
		}
	}
}

func TestAuthChallengePendingGuidanceNamesExecutableToolsWithoutToken(t *testing.T) {
	payload := authChallengePendingPayload(map[string]any{"error": "invalid auth challenge resume token"})
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, name := range []string{"browser_auth_resolve", "browser_auth_cancel"} {
		if !strings.Contains(text, name) {
			t.Fatalf("pending guidance omits %s: %s", name, text)
		}
	}
	if strings.Contains(text, "resume_canary") {
		t.Fatalf("pending guidance leaked a resume token: %s", text)
	}
}
