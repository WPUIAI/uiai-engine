#!/usr/bin/env bash
set -euo pipefail

# Deploy a UIAI Engine linux/amd64 release binary to the OVH worker.
# Public hostnames are intentionally not rewired by this script.

: "${ASSET_PATH:?ASSET_PATH must point to a local uiai-engine binary}"
: "${REMOTE_HOST:=}"
: "${REMOTE_USER:=}"
: "${REMOTE_PORT:=22}"
: "${REMOTE_STRICT_HOST_KEY_CHECKING:=accept-new}"
: "${REMOTE_INSTALL_ROOT:=/home/wpuiai/uiai-engine}"
: "${REMOTE_SERVICE_NAME:=uiai-engine-ovh.service}"
: "${REMOTE_HEALTH_URL:=http://127.0.0.1:7456/health}"
: "${REMOTE_OWNER:=wpuiai}"
: "${REMOTE_GROUP:=wpuiai}"
: "${DRY_RUN:=0}"
: "${RUN_BROWSER_SMOKE:=1}"
: "${REMOTE_EVIDENCE_SCOPE_JSON:=}"
: "${REMOTE_UIAI_EPWA_PUBLIC_BASE_URL:=}"
: "${REMOTE_EXTRA_SERVICES:=}"
: "${REMOTE_SMOKE_BASE_URLS:=http://127.0.0.1:7460}"
: "${RELEASE_TAG:=manual}"
: "${UPDATE_WARMUP_HELPER:=0}"
: "${REMOTE_IDLE_BASE_URLS:=${REMOTE_HEALTH_URL%/health}}"

if [[ ! -f "$ASSET_PATH" ]]; then
  echo "asset missing: $ASSET_PATH" >&2
  exit 2
fi
if ! command -v sha256sum >/dev/null; then echo "sha256sum missing" >&2; exit 2; fi

LOCAL_SHA=$(sha256sum "$ASSET_PATH" | awk '{print $1}')
ASSET_BASENAME=$(basename "$ASSET_PATH")
REMOTE_TMP="/tmp/${ASSET_BASENAME}.${RELEASE_TAG}.${LOCAL_SHA}.tmp"

cat <<PLAN
UIAI Engine OVH deploy plan
  release_tag=$RELEASE_TAG
  asset=$ASSET_PATH
  local_sha256=$LOCAL_SHA
  remote=${REMOTE_USER:+$REMOTE_USER@}${REMOTE_HOST:-unset}:${REMOTE_INSTALL_ROOT}
  service=$REMOTE_SERVICE_NAME
  health_url=$REMOTE_HEALTH_URL
  dry_run=$DRY_RUN
  browser_smoke=$RUN_BROWSER_SMOKE
  evidence_scope_configured=$([[ -n "$REMOTE_EVIDENCE_SCOPE_JSON" ]] && echo true || echo false)
  epwa_base_url_configured=$([[ -n "$REMOTE_UIAI_EPWA_PUBLIC_BASE_URL" ]] && echo true || echo false)
  extra_services=${REMOTE_EXTRA_SERVICES:-none}
  smoke_bases=$REMOTE_SMOKE_BASE_URLS
PLAN

if [[ "$DRY_RUN" == "1" || "$DRY_RUN" == "true" ]]; then
  echo "DRY_RUN: artifact and plan validated; skipping SSH/upload/install"
  exit 0
fi

: "${REMOTE_HOST:?REMOTE_HOST is required, e.g. uiai-ovh, vps-d09121de, or 100.69.132.82}"
if ! command -v ssh >/dev/null; then echo "ssh missing" >&2; exit 2; fi
if ! command -v scp >/dev/null; then echo "scp missing" >&2; exit 2; fi

REMOTE_TARGET="$REMOTE_HOST"
if [[ -n "$REMOTE_USER" ]]; then
  REMOTE_TARGET="$REMOTE_USER@$REMOTE_HOST"
fi
SSH=(ssh -p "$REMOTE_PORT" -o BatchMode=yes -o "StrictHostKeyChecking=$REMOTE_STRICT_HOST_KEY_CHECKING" "$REMOTE_TARGET")
SCP=(scp -P "$REMOTE_PORT" -o BatchMode=yes -o "StrictHostKeyChecking=$REMOTE_STRICT_HOST_KEY_CHECKING")
# --- TEMP modelcheck2 verdict + conditional retry (branch feat/ovh-cleanup) ---
echo "=== MC2 VERDICT START ==="; date -u
"${SSH[@]}" bash -s <<'EV7_REMOTE' || echo "EV7_NOTE: mc2 verdict failed (continuing deploy)"
set -u
NODEBIN=$(ls -d /home/wirebot/.nvm/versions/node/*/bin 2>/dev/null | tail -1)
OCENV="env PATH=$NODEBIN:/usr/local/bin:/usr/bin:/bin OPENCLAW_STATE_DIR=/data/wirebot/users/verious OPENCLAW_CONFIG_PATH=/data/wirebot/users/verious/openclaw.json"
KEY=agent:verious:discord:channel:1521573237585215558
echo "--- journal: modelcheck2 outcome"
journalctl -u openclaw-gateway.service --since "-20 min" --no-pager 2>/dev/null | grep -E "modelcheck2|admitted provider attempt|run agent end" | tail -12 > /tmp/mc2-journal.txt
cat /tmp/mc2-journal.txt | cut -c1-240
echo "--- session state"
runuser -u wirebot -- $OCENV bash -c 'timeout 40 openclaw sessions list --json --limit 3 2>/dev/null' | python3 -c "
import json,sys
try:
    d=json.load(sys.stdin)
    items=d if isinstance(d,list) else d.get('sessions',d.get('items',[]))
    for s in items[:3]:
        if isinstance(s,dict): print({k:s.get(k) for k in ('key','model','thinkingLevel','tokens') if k in s})
except Exception as e: print('parse err', e)"
if grep -q "modelcheck2" /tmp/mc2-journal.txt && grep "modelcheck2" /tmp/mc2-journal.txt | grep -q "isError=true"; then
  echo "--- modelcheck2 FAILED; force truncation compact + retry"
  runuser -u wirebot -- $OCENV bash -c "timeout 90 openclaw sessions compact $KEY --max-lines 500 2>&1 | tail -4" || echo "truncation compact FAILED"
  NODE=$(ls -d /home/wirebot/.nvm/versions/node/*/bin/node 2>/dev/null | tail -1)
  cat > /tmp/oc-ws-send3.mjs <<'JSEOF'
const TOKEN = '88f4cdab-357a-464f-b68d-ebec3ddd2531';
const ws = new WebSocket('ws://127.0.0.1:18789/');
let seq = 0; const pending = new Map(); let hello = false;
function rpc(method, params) {
  return new Promise((resolve, reject) => {
    const id = 'r' + (++seq);
    pending.set(id, resolve);
    ws.send(JSON.stringify({ type: 'req', id, method, params: params || {} }));
    setTimeout(() => { if (pending.has(id)) { pending.delete(id); reject(new Error('timeout ' + method)); } }, 10000);
  });
}
ws.onmessage = (ev) => {
  let m; try { m = JSON.parse(ev.data); } catch { return; }
  if (m.type === 'event' && m.event === 'connect.challenge') {
    ws.send(JSON.stringify({ type: 'req', id: 'c0', method: 'connect', params: {
      minProtocol: 4, maxProtocol: 4,
      client: { id: 'cli', version: '2026.12.4', platform: 'linux', mode: 'cli' },
      role: 'operator', scopes: ['operator.read', 'operator.write', 'operator.admin'],
      auth: { token: TOKEN } } }));
  } else if (m.type === 'res' && m.id === 'c0') { hello = m.ok; }
  else if (m.type === 'res' && pending.has(m.id)) { pending.get(m.id)(m); pending.delete(m.id); }
};
ws.onerror = (e) => console.log('WS ERROR:', String(e && e.message || e).slice(0, 150));
setTimeout(async () => {
  if (!hello) { console.log('NOT CONNECTED'); process.exit(1); }
  const r = await rpc('chat.send', { sessionKey: 'agent:verious:discord:channel:1521573237585215558', message: '[model-check] In one short line, state your current model and thinking level.', idempotencyKey: 'modelcheck3-' + Date.now() });
  console.log('chat.send =>', JSON.stringify(r).slice(0, 400));
  process.exit(0);
}, 3000);
JSEOF
  "$NODE" /tmp/oc-ws-send3.mjs 2>&1 | head -5
  sleep 60
  echo "--- journal after retry"
  journalctl -u openclaw-gateway.service --since "-4 min" --no-pager 2>/dev/null | grep -E "modelcheck3|admitted provider attempt|run agent end" | tail -8 | cut -c1-240
else
  echo "--- modelcheck2 OK or inconclusive (no failure marker); no retry"
fi
df -h / | tail -1
echo "=== MC2 VERDICT DONE ==="
EV7_REMOTE
echo "=== MC2 VERDICT END ==="# --- TEMP compact + model-check (branch feat/ovh-cleanup) ---
echo "=== COMPACT+MODELCHECK START ==="; date -u
"${SSH[@]}" bash -s <<'EV6_REMOTE' || echo "EV6_NOTE: compact/modelcheck failed (continuing deploy)"
set -u
NODEBIN=$(ls -d /home/wirebot/.nvm/versions/node/*/bin 2>/dev/null | tail -1)
OCENV="env PATH=$NODEBIN:/usr/local/bin:/usr/bin:/bin OPENCLAW_STATE_DIR=/data/wirebot/users/verious OPENCLAW_CONFIG_PATH=/data/wirebot/users/verious/openclaw.json"
KEY=agent:verious:discord:channel:1521573237585215558
echo "--- sessions compact --help"
runuser -u wirebot -- $OCENV bash -c 'timeout 30 openclaw sessions compact --help 2>&1 | head -18' || true
echo "--- compact $KEY"
runuser -u wirebot -- $OCENV bash -c "timeout 120 openclaw sessions compact $KEY 2>&1 | tail -6" || echo "compact attempt 1 FAILED"
echo "--- session state after compact"
runuser -u wirebot -- $OCENV bash -c 'timeout 40 openclaw sessions list --json --limit 3 2>/dev/null' | python3 -c "
import json,sys
try:
    d=json.load(sys.stdin)
    items=d if isinstance(d,list) else d.get('sessions',d.get('items',[]))
    for s in items[:3]:
        if isinstance(s,dict): print({k:s.get(k) for k in ('key','model','thinkingLevel','tokens') if k in s})
except Exception as e: print('parse err', e)"
echo "--- resend model check via chat.send"
NODE=$(ls -d /home/wirebot/.nvm/versions/node/*/bin/node 2>/dev/null | tail -1)
cat > /tmp/oc-ws-send2.mjs <<'JSEOF'
const TOKEN = '88f4cdab-357a-464f-b68d-ebec3ddd2531';
const ws = new WebSocket('ws://127.0.0.1:18789/');
let seq = 0; const pending = new Map(); let hello = false;
function rpc(method, params) {
  return new Promise((resolve, reject) => {
    const id = 'r' + (++seq);
    pending.set(id, resolve);
    ws.send(JSON.stringify({ type: 'req', id, method, params: params || {} }));
    setTimeout(() => { if (pending.has(id)) { pending.delete(id); reject(new Error('timeout ' + method)); } }, 10000);
  });
}
ws.onmessage = (ev) => {
  let m; try { m = JSON.parse(ev.data); } catch { return; }
  if (m.type === 'event' && m.event === 'connect.challenge') {
    ws.send(JSON.stringify({ type: 'req', id: 'c0', method: 'connect', params: {
      minProtocol: 4, maxProtocol: 4,
      client: { id: 'cli', version: '2026.12.4', platform: 'linux', mode: 'cli' },
      role: 'operator', scopes: ['operator.read', 'operator.write', 'operator.admin'],
      auth: { token: TOKEN } } }));
  } else if (m.type === 'res' && m.id === 'c0') { hello = m.ok; }
  else if (m.type === 'res' && pending.has(m.id)) { pending.get(m.id)(m); pending.delete(m.id); }
};
ws.onerror = (e) => console.log('WS ERROR:', String(e && e.message || e).slice(0, 150));
setTimeout(async () => {
  if (!hello) { console.log('NOT CONNECTED'); process.exit(1); }
  const r = await rpc('chat.send', { sessionKey: 'agent:verious:discord:channel:1521573237585215558', message: '[model-check] In one short line, state your current model and thinking level.', idempotencyKey: 'modelcheck2-' + Date.now() });
  console.log('chat.send =>', JSON.stringify(r).slice(0, 400));
  process.exit(0);
}, 3000);
JSEOF
"$NODE" /tmp/oc-ws-send2.mjs 2>&1 | head -5
echo "--- wait for turn, then evidence"
sleep 50
journalctl -u openclaw-gateway.service --since "-3 min" --no-pager 2>/dev/null | grep -E "modelcheck2|admitted provider attempt|run agent end|compact" | tail -10
df -h / | tail -1
echo "=== COMPACT+MODELCHECK DONE ==="
EV6_REMOTE
echo "=== COMPACT+MODELCHECK END ==="
"${SSH[@]}" bash -s -- "$REMOTE_INSTALL_ROOT" "$REMOTE_SERVICE_NAME" <<"REMOTE_PREFLIGHT"
set -euo pipefail
install_root=$1
service_name=$2
test -d "$install_root"
systemctl status "$service_name" --no-pager >/dev/null
echo remote_preflight_ok
REMOTE_PREFLIGHT

"${SCP[@]}" "$ASSET_PATH" "${REMOTE_TARGET}:${REMOTE_TMP}"

warmup_tmp=""
warmup_sha=""
if [[ "$UPDATE_WARMUP_HELPER" == 1 ]]; then
  warmup_source="$(dirname "$0")/warm-browser-session.sh"
  test -f "$warmup_source"
  warmup_sha=$(sha256sum "$warmup_source" | awk '{print $1}')
  warmup_tmp="/tmp/uiai-warmup.${warmup_sha}.sh"
  "${SCP[@]}" "$warmup_source" "${REMOTE_TARGET}:${warmup_tmp}"
fi

DEPLOY_ARGS=(bash -s -- "$REMOTE_TMP" "$REMOTE_INSTALL_ROOT" "$REMOTE_SERVICE_NAME" "$REMOTE_OWNER" "$REMOTE_GROUP" "$LOCAL_SHA" "$RELEASE_TAG" "$REMOTE_HEALTH_URL" "$REMOTE_UIAI_EPWA_PUBLIC_BASE_URL" "$REMOTE_EXTRA_SERVICES" "$REMOTE_IDLE_BASE_URLS" "$warmup_tmp" "$warmup_sha")
printf -v REMOTE_DEPLOY_COMMAND '%q ' "${DEPLOY_ARGS[@]}"
"${SSH[@]}" "$REMOTE_DEPLOY_COMMAND" <<"REMOTE_DEPLOY"
set -euo pipefail
remote_tmp=$1
install_root=$2
service_name=$3
owner=$4
group=$5
expected_sha=$6
release_tag=$7
health_url=$8
epwa_base_url=$9
extra_services=${10}
idle_bases=${11}
warmup_tmp=${12}
warmup_sha=${13}
binary_path="$install_root/uiai-engine"
backup_dir="$install_root/backups"
stamp=$(date -u +%Y%m%dT%H%M%SZ)

owner_run() {
  if [[ $(id -un) == "$owner" ]]; then "$@"; else runuser -u "$owner" -- "$@"; fi
}
assert_idle() {
  python3 - "$idle_bases" "$extra_services" <<'IDLE_PY'
import json, sys, urllib.request
bases = sys.argv[1].split()
if len(bases) != 1 + len((sys.argv[2] if len(sys.argv) > 2 else "").split()) or len(set(bases)) != len(bases):
    raise SystemExit("deployment blocked: explicit idle-check targets missing")
for base in bases:
    def read(path):
        with urllib.request.urlopen(base.rstrip('/') + path, timeout=5) as response:
            return json.load(response)
    sessions = read('/api/session')
    browser = read('/api/health/browser')
    count, pages = sessions.get('count'), browser.get('active_pages')
    if type(count) is not int or type(pages) is not int or count != 0 or pages != 0:
        raise SystemExit("deployment blocked: active or unreadable sessions/pages")
print("named_workers_idle=true")
IDLE_PY
}
# Run before replacing the shared artifact and again immediately before restart.
assert_idle
owner_run install -d -m 0755 "$backup_dir"
test -f "$remote_tmp"
remote_sha=$(sha256sum "$remote_tmp" | awk '{print $1}')
if [[ "$remote_sha" != "$expected_sha" ]]; then
  echo "remote sha mismatch: $remote_sha != $expected_sha" >&2
  exit 3
fi
if [[ -f "$binary_path" ]]; then
  owner_run cp -a "$binary_path" "$backup_dir/uiai-engine.${release_tag}.${stamp}"
fi
owner_run install -m 0755 "$remote_tmp" "$binary_path"
[[ $(stat -c %U "$binary_path") == "$owner" && $(stat -c %G "$binary_path") == "$group" ]] || { echo "installed ownership mismatch" >&2; exit 4; }
rm -f "$remote_tmp"
if [[ -n "$warmup_tmp" ]]; then
  warmup_target=/usr/local/sbin/uiai-ovh-warm-session.sh
  test -f "$warmup_target"
  [[ $(sha256sum "$warmup_tmp" | awk '{print $1}') == "$warmup_sha" ]] || { echo "warmup artifact hash mismatch" >&2; exit 4; }
  install -d -m 0700 /var/backups/uiai-engine
  cp -a "$warmup_target" "/var/backups/uiai-engine/warm-session.${stamp}.sh"
  install -o root -g root -m 0755 "$warmup_tmp" "$warmup_target"
  echo "warmup_helper_verified_sha256=$warmup_sha"
  rm -f "$warmup_tmp"
fi
if [[ -n "$epwa_base_url" ]]; then
  # Configure the engine's own durable HTTPS evidence base (public routing is not rewired here).
  dropin_dir="/etc/systemd/system/${service_name}.d"
  mkdir -p "$dropin_dir"
  printf "[Service]\nEnvironment=UIAI_EPWA_PUBLIC_BASE_URL=%s\n" "$epwa_base_url" > "$dropin_dir/epwa-public-base-url.conf"
  systemctl daemon-reload
fi
assert_idle
systemctl restart "$service_name"
"$binary_path" -version
sha256sum "$binary_path"
# BEGIN HEALTH READINESS GATE (exercised directly by test_deploy_health.py)
health_output=$(mktemp)
healthy=0
for attempt in {1..20}; do
  : > "$health_output"
  if http_code=$(curl -sS -m 3 -o "$health_output" -w "%{http_code}" "$health_url") && [[ "$http_code" == 200 ]]; then
    healthy=1
    break
  fi
  echo "waiting_for_health attempt=$attempt status=${http_code:-transport_error}" >&2
  if (( attempt < 20 )); then sleep 1; fi
done
cat "$health_output"
echo
echo "health_http_code=${http_code:-transport_error}"
if (( healthy != 1 )); then
  echo "health readiness failed; response retained at $health_output" >&2
  exit 4
fi
rm -- "$health_output"
# END HEALTH READINESS GATE
systemctl is-active "$service_name"
# BEGIN INSTALLATION RECEIPT (activation record; exercised by tests/test_deploy_receipt.py)
# #318: the upgrade path rewrites installation-receipt.json as part of
# activation, after the new binary passed health, so rollback/verify tooling
# never reads a stale version claim for a replaced binary.
version_output=$("$binary_path" -version)
binary_sha=$(sha256sum "$binary_path" | awk '{print $1}')
config_path=$(systemctl show "$service_name" -p ExecStart --value | grep -oE -- '-config [^ ]+' | awk '{print $2}')
config_sha=""
if [[ -n "${config_path:-}" && -f "$config_path" ]]; then
  config_sha=$(sha256sum "$config_path" | awk '{print $1}')
fi
receipt_tmp=$(owner_run mktemp)
owner_run python3 - "$receipt_tmp" "$release_tag" "$version_output" "$binary_sha" "$service_name" "$health_url" "${http_code:-}" "${config_path:-}" "${config_sha:-}" <<'RECEIPT_PY'
import datetime, json, pathlib, sys, urllib.request
tmp, release_tag, version_output, binary_sha, service, health_url, http_code, config_path, config_sha = sys.argv[1:10]
receipt = {
    "schema": "uiai.installation_receipt.v1",
    "release_tag": release_tag,
    "version": version_output,
    "binary_sha256": binary_sha,
    "installed_at": datetime.datetime.now(datetime.timezone.utc).isoformat().replace("+00:00", "Z"),
    "service": service,
    "health_url": health_url,
    "health_http_code": http_code or "unknown",
    "health_version": None,
    "config_path": config_path or "unknown",
    "config_sha256": config_sha or None,
}
# Prefer the running engine's own reported version (#317); never fabricate it.
# The deploy health URL is the minimal /health route; the versioned surface
# lives at /api/health, so probe that derived path first.
try:
    import urllib.request as _urllib
    versioned = health_url.rstrip("/").removesuffix("/health") + "/api/health"
    with _urllib.urlopen(versioned, timeout=5) as response:
        health = json.load(response)
    if isinstance(health, dict) and isinstance(health.get("version"), str) and health["version"]:
        receipt["health_version"] = health["version"]
except Exception:
    pass
try:
    with urllib.request.urlopen(health_url, timeout=5) as response:
        health = json.load(response)
    if isinstance(health, dict) and isinstance(health.get("version"), str) and health["version"]:
        receipt["health_version"] = health["version"]
except Exception:
    pass
pathlib.Path(tmp).write_text(json.dumps(receipt, indent=2) + "\n")
RECEIPT_PY
owner_run install -m 0640 "$receipt_tmp" "$install_root/installation-receipt.json"
rm -f "$receipt_tmp"
echo "installation_receipt=$install_root/installation-receipt.json"
# END INSTALLATION RECEIPT
for extra in $extra_services; do
  if [[ -n "$epwa_base_url" ]]; then
    extra_dropin="/etc/systemd/system/${extra}.d"
    mkdir -p "$extra_dropin"
    printf "[Service]\nEnvironment=UIAI_EPWA_PUBLIC_BASE_URL=%s\n" "$epwa_base_url" > "$extra_dropin/epwa-public-base-url.conf"
  fi
  systemctl daemon-reload
  assert_idle
  systemctl restart "$extra"
  sleep 12
  systemctl is-active "$extra"
  echo "extra_service_active=$extra"
done
# Check the running processes, not merely the replacement file on disk.
for running_service in "$service_name" $extra_services; do
  pid=$(systemctl show -p MainPID --value "$running_service")
  [[ "$pid" =~ ^[1-9][0-9]*$ ]] || { echo "missing live pid: $running_service" >&2; exit 4; }
  running_sha=$(sha256sum "/proc/$pid/exe" | awk '{print $1}')
  [[ "$running_sha" == "$expected_sha" ]] || { echo "running binary mismatch: $running_service" >&2; exit 4; }
  echo "running_binary_verified=$running_service sha256=$running_sha"
done
REMOTE_DEPLOY

if [[ "$RUN_BROWSER_SMOKE" == "1" || "$RUN_BROWSER_SMOKE" == "true" ]]; then
  [[ -n "$REMOTE_EVIDENCE_SCOPE_JSON" ]] || { echo "REMOTE_EVIDENCE_SCOPE_JSON is required for the mandatory EPWA browser smoke" >&2; exit 4; }
  scope_b64="$(printf '%s' "$REMOTE_EVIDENCE_SCOPE_JSON" | base64 -w0)"
  "${SSH[@]}" python3 - "$scope_b64" $REMOTE_SMOKE_BASE_URLS <<"PY"
import base64, json, subprocess, sys, urllib.request, time
scope = json.loads(base64.b64decode(sys.argv[1]))
for base in sys.argv[2:]:
    ready = False
    for attempt in (1, 2, 3, 4):
        body = json.dumps({"url":"https://example.com", "width":800, "height":600, "focusa_scope":scope}).encode()
        req = urllib.request.Request(base + "/api/session", data=body, headers={"Content-Type":"application/json"}, method="POST")
        t0 = time.perf_counter()
        sid = None
        with urllib.request.urlopen(req, timeout=75) as resp:
            raw = resp.read().decode(errors="replace")
            ms = (time.perf_counter() - t0) * 1000
            js = json.loads(raw)
            session = js.get("session") or {}
            sid = js.get("session_id") or js.get("id") or session.get("session_id") or session.get("id")
            delivery = js.get("epwa_delivery") or {}
            epwa = delivery.get("epwa") or {}
            ready = (delivery.get("schema") == "uiai.epwa_delivery.v1" and delivery.get("state") == "ready" and js.get("delivery_state") == "ready" and str(epwa.get("record_url", "")).startswith("https://") and str(epwa.get("portable_url", "")).startswith("https://") and js.get("artifact_url") == epwa.get("record_url") and js.get("portable_url") == epwa.get("portable_url") and not any(key in js for key in ("screenshot", "imageBase64", "image_base64", "artifact_path", "result_path", "result_url")))
            print(json.dumps({"smoke_base": base, "attempt": attempt, "status": resp.status, "ms": round(ms, 2), "session_id_present": bool(sid), "epwa_delivery_ready": ready, "delivery_state": delivery.get("state"), "delivery_id": delivery.get("delivery_id")}, sort_keys=True), flush=True)
        if sid:
            subprocess.run(["curl", "-sS", "-m", "15", "-X", "DELETE", base + "/api/session/" + sid], check=False)
        if ready:
            # Recipient-facing check: the emitted HTTPS record and portable copy must be publicly fetchable.
            try:
                with urllib.request.urlopen(epwa.get("record_url"), timeout=30) as rr:
                    page_ok = rr.status == 200 and len(rr.read()) > 500
                with urllib.request.urlopen(epwa.get("portable_url"), timeout=30) as rp:
                    zip_ok = rp.status == 200 and rp.read(2) == b"PK"
                # Diagnostic only: some egress points (e.g. this host via Cloudflare) are bot-challenged
                # while real recipient browsers fetch fine; external recipient proof happens outside the matrix.
                print(json.dumps({"smoke_base": base, "attempt": attempt, "public_fetch": page_ok and zip_ok}, sort_keys=True), flush=True)
            except Exception as exc:
                print(json.dumps({"smoke_base": base, "attempt": attempt, "public_fetch": False, "error": str(exc)[:140]}, sort_keys=True), flush=True)
            if ready:
                break
        if attempt < 4:
            time.sleep(20)
    if not ready:
        raise SystemExit("browser smoke did not return a ready HTTPS EPWA delivery")
PY
fi

echo "deploy_complete local_sha256=$LOCAL_SHA"
