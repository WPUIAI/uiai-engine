#!/usr/bin/env bash
set -euo pipefail
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TIMEOUT_SECONDS="${UIAI_SMOKE_TIMEOUT_SECONDS:-20}"
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/uiai-http-auth.sh"
need(){ command -v "$1" >/dev/null 2>&1 || { echo "missing required command: $1" >&2; exit 1; }; }
need curl
need jq
need python3
need go
TMP="$(mktemp)"
ENGINE_CONFIG="$(mktemp)"
ENGINE_LOG="${UIAI_TOOL_PARITY_ENGINE_LOG:-/tmp/uiai-tool-parity-engine.log}"
ENGINE_PID=""
ENGINE_PORT="$(python3 - <<'PY'
import socket
with socket.socket() as sock:
    sock.bind(('127.0.0.1', 0))
    print(sock.getsockname()[1])
PY
)"
ENGINE_URL="http://127.0.0.1:$ENGINE_PORT"
cleanup(){
  rm -f "$TMP" "$ENGINE_CONFIG"
  if [[ -n "$ENGINE_PID" ]]; then
    kill "$ENGINE_PID" >/dev/null 2>&1 || true
    wait "$ENGINE_PID" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT
python3 - <<'PY' "$ROOT_DIR/config.yaml" "$ENGINE_CONFIG" "$ENGINE_PORT"
from pathlib import Path
import sys
src = Path(sys.argv[1]).read_text()
out = Path(sys.argv[2])
port = sys.argv[3]
base = Path('/tmp/uiai-tool-parity-runtime')
replacements = {
    'port: 7456': f'port: {port}',
    '"/home/wpuiai/ai-api/shares"': '"/tmp/uiai-tool-parity-runtime/shares"',
    '"/home/wpuiai/uiai-engine/data"': '"/tmp/uiai-tool-parity-runtime/data"',
    '"/var/log/uiai/ip-pool-health.json"': '"/tmp/uiai-tool-parity-runtime/ip-pool-health.json"',
    '"/var/log/uiai/captcha-stats.jsonl"': '"/tmp/uiai-tool-parity-runtime/captcha-stats.jsonl"',
    '"/var/log/uiai/engine.log"': '"/tmp/uiai-tool-parity-runtime/engine.log"',
}
for old, new in replacements.items():
    src = src.replace(old, new, 1)
base.mkdir(parents=True, exist_ok=True)
out.write_text(src)
PY
(cd "$ROOT_DIR" && go run ./cmd/uiai-engine -config "$ENGINE_CONFIG" > "$ENGINE_LOG" 2>&1) &
ENGINE_PID=$!
for _ in $(seq 1 240); do
  if curl -fsS --max-time 2 "$ENGINE_URL/health" >/dev/null 2>&1; then
    break
  fi
  if ! kill -0 "$ENGINE_PID" >/dev/null 2>&1; then
    echo "tool parity engine exited early; log: $ENGINE_LOG" >&2
    sed -n '1,120p' "$ENGINE_LOG" >&2 || true
    exit 1
  fi
  sleep 0.5
done
uiai_curl_auth -fsS --max-time "$TIMEOUT_SECONDS" "$ENGINE_URL/api/tools/mcp" > "$TMP"
UIAI_ENGINE_URL="$ENGINE_URL" "$ROOT_DIR/scripts/smoke-mcp-tool-routes.sh"
UIAI_ENGINE_URL="$ENGINE_URL" "$ROOT_DIR/scripts/smoke-pi-extension-registration.sh"
python3 - <<'PY' "$ROOT_DIR" "$TMP"
import json, re, sys
from pathlib import Path
root=Path(sys.argv[1])
tools_json=Path(sys.argv[2])
mcp_tools=json.loads(tools_json.read_text()).get('tools',[])
mcp_names={t.get('name') for t in mcp_tools if t.get('name')}
boundary=json.loads((root/'config/agent-adapter-boundaries.json').read_text())
excluded=set(boundary.get('generic_agent_excluded_tools',{}))
agent_mcp_names=mcp_names-excluded
pi_src=(root/'integrations/pi/uiai-engine.ts').read_text()
mcp_src=(root/'mcp/browser-session-mcp.mjs').read_text()
cli_src=(root/'scripts/uiai').read_text()
readme=(root/'README.md').read_text()
parity=(root/'docs/PUBLIC_API_PARITY_MATRIX.md').read_text()
quickstart=(root/'docs/UIAI_FOR_AGENTS_QUICKSTART.md').read_text()
pi_tools=set(re.findall(r'registerTool\s*\(\s*\{[^{}]*?name:\s*"([^"]+)"', pi_src, re.S))
pi_commands=set(re.findall(r'registerCommand\s*\(\s*"([^"]+)"', pi_src))
route_cases=set(re.findall(r'case\s+"([^"]+)"\s*:', mcp_src))
normalized={
 'browser_search':'uiai_search',
 'frame_catalog':'uiai_frame_catalog',
 'frame_render':'uiai_frame_render',
 'uiai_agent_card':'pi_uiai_agent_card',
 'uiai_tool_search':'pi_uiai_tool_search',
 'uiai_tool_graph':'pi_uiai_tool_graph',
}
def pi_candidates(name):
    out={name,'uiai_'+name}
    if name in normalized: out.add(normalized[name])
    if name.startswith('browser_'): out.add('uiai_'+name)
    if name.startswith('frame_'): out.add('uiai_'+name)
    if name.startswith('critique_'): out.add('uiai_'+name)
    if name.startswith('uiai_'): out.add('pi_'+name)
    return out
missing_pi=sorted(name for name in agent_mcp_names if not (pi_candidates(name) & pi_tools))
missing_mcp_routes=sorted(name for name in agent_mcp_names if name not in route_cases)
unexpected_restricted_pi=sorted(name for name in excluded if pi_candidates(name) & pi_tools)
unexpected_restricted_mcp=sorted(excluded & route_cases)
missing_boundary_tools=sorted(excluded-mcp_names)
required_cli=['status','health','errors','tools','packet compose','markdown <url>','research packet','session open','session read','session diagnostics','session auth resolve','session auth cancel','session close','smoke agent','smoke browser','smoke packet']
required_cli.extend(['session webmcp status','session webmcp discover','session webmcp invoke','session webmcp verify'])
missing_cli=[cmd for cmd in required_cli if cmd not in cli_src]
required_docs=['PUBLIC_API_PARITY_MATRIX.md','scripts/uiai research packet','scripts/uiai markdown','uiai_source_to_markdown','source_to_markdown','uiai_focusa_packet_compose','uiai_browser_diagnostics','smoke-mcp-tool-routes.sh','smoke-pi-extension-registration.sh']
doc_blob='\n'.join([readme,parity,quickstart])
missing_docs=[needle for needle in required_docs if needle not in doc_blob]
required_pi_phrases=['/uiai research <query>','/uiai proof <url>','/uiai diagnose <session_id>','runGuidedPacketWorkflow']
missing_pi_phrases=[needle for needle in required_pi_phrases if needle not in pi_src]
problems=[]
for operation in ('status', 'discover', 'invoke', 'verify'):
    name='browser_webmcp_'+operation
    if name not in agent_mcp_names: problems.append('missing native WebMCP broker tool: '+name)
if missing_pi: problems.append('missing Pi mirrors: '+', '.join(missing_pi))
if missing_mcp_routes: problems.append('missing MCP routes: '+', '.join(missing_mcp_routes))
if unexpected_restricted_pi: problems.append('restricted tools exposed through Pi: '+', '.join(unexpected_restricted_pi))
if unexpected_restricted_mcp: problems.append('restricted tools routed through generic MCP: '+', '.join(unexpected_restricted_mcp))
if missing_boundary_tools: problems.append('adapter boundary references unknown engine tools: '+', '.join(missing_boundary_tools))
if missing_cli: problems.append('missing CLI help/commands: '+', '.join(missing_cli))
if missing_docs: problems.append('missing docs mentions: '+', '.join(missing_docs))
if missing_pi_phrases: problems.append('missing Pi guided execution phrases: '+', '.join(missing_pi_phrases))
report={
 'ok': not problems,
 'mcp_tools': len(mcp_names),
 'generic_agent_tools': len(agent_mcp_names),
 'excluded_tools': sorted(excluded),
 'pi_tools': len(pi_tools),
 'mcp_routes': len(route_cases),
 'pi_commands': sorted(pi_commands),
 'cli_required': required_cli,
 'problems': problems,
}
print(json.dumps(report, indent=2))
if problems:
    raise SystemExit('tool parity check failed')
PY
