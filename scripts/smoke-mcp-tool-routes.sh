#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ENGINE_URL="${UIAI_ENGINE_URL:-http://localhost:7456}"
TIMEOUT_SECONDS="${UIAI_SMOKE_TIMEOUT_SECONDS:-20}"
BRIDGE="$ROOT_DIR/mcp/browser-session-mcp.mjs"
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/uiai-http-auth.sh"

need(){ command -v "$1" >/dev/null 2>&1 || { echo "missing required command: $1" >&2; exit 1; }; }
need curl
need jq
need python3

ENGINE_TOOLS_JSON="$(mktemp)"
trap 'rm -f "$ENGINE_TOOLS_JSON"' EXIT
uiai_curl_auth -fsS --max-time "$TIMEOUT_SECONDS" "$ENGINE_URL/api/tools/mcp" > "$ENGINE_TOOLS_JSON"

python3 - <<'PY' "$BRIDGE" "$ENGINE_TOOLS_JSON" "$ROOT_DIR/config/agent-adapter-boundaries.json"
import json
import re
import sys
from pathlib import Path

bridge = Path(sys.argv[1]).read_text()
engine_tools = json.loads(Path(sys.argv[2]).read_text()).get("tools", [])
engine_names = {tool.get("name") for tool in engine_tools if tool.get("name")}
boundary = json.loads(Path(sys.argv[3]).read_text())
excluded = set(boundary.get("generic_agent_excluded_tools", {}))

core_match = re.search(r"const\s+BRIDGE_CORE_TOOLS\s*=\s*\[(.*?)\];", bridge, re.S)
if not core_match:
    raise SystemExit("BRIDGE_CORE_TOOLS block not found")
core_names = set(re.findall(r"\bname:\s*\"([^\"]+)\"", core_match.group(1)))

call_match = re.search(r"async\s+function\s+toolsCall\s*\([^)]*\)\s*\{(.*?)(?:\n}\n?$)", bridge, re.S)
if not call_match:
    raise SystemExit("toolsCall function not found")
call_names = set(re.findall(r"case\s+\"([^\"]+)\"\s*:", call_match.group(1)))

advertised = (engine_names - excluded) | core_names
missing = sorted(advertised - call_names)
stale_cases = sorted(call_names - advertised)
unknown_exclusions = sorted(excluded - engine_names)
restricted_routes = sorted(excluded & call_names)
if "GENERIC_AGENT_EXCLUDED_TOOLS.has(tool.name)" not in bridge:
    raise SystemExit("MCP bridge does not filter the governed generic-agent exclusion policy")
if missing:
    print("MCP advertised tools missing toolsCall route:", ", ".join(missing), file=sys.stderr)
    raise SystemExit(1)
if unknown_exclusions:
    raise SystemExit("MCP boundary references unknown engine tools: " + ", ".join(unknown_exclusions))
if restricted_routes:
    raise SystemExit("MCP restricted tools must remain unrouted: " + ", ".join(restricted_routes))
print(f"mcp tool route parity ok: advertised={len(advertised)} routed={len(call_names)} excluded={len(excluded)} extra_routes={len(stale_cases)}")
if stale_cases:
    print("extra routed-only tools:", ", ".join(stale_cases))
PY
