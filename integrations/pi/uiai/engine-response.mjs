// Shared JSON/session boundary for native, MCP and package adapters. Fetch owns
// Content-Encoding decoding; never gunzip a decoded body or spread raw text.
const sessionID = value => typeof value === "string" && /^[A-Za-z0-9_-]{1,128}$/.test(value);

// Shared Pi/MCP transport contract. Never turn a page-provided name into a
// route or promote page data to control fields such as confirmed or scope.
export function webMCPRequest(operation, args) {
  if (!["status", "discover", "invoke", "verify"].includes(operation) || !sessionID(args?.session_id)) {
    throw new Error("Expected a WebMCP operation and valid session_id");
  }
  const { session_id, focusa_scope, ...body } = args;
  const keys = operation === "invoke" ? ["origin", "tool_ref", "input", "confirmed"]
    : operation === "discover" || operation === "verify" ? ["query"] : [];
  if (Object.keys(body).some(key => !keys.includes(key))) throw new Error("Unexpected WebMCP argument");
  if ((operation === "discover" || operation === "verify") && body.query !== undefined &&
      (typeof body.query !== "string" || [...body.query].length > 128 || /\p{Cc}/u.test(body.query))) {
    throw new Error("WebMCP query must be at most 128 characters with no control characters");
  }
  if (operation === "invoke") {
    const { origin, tool_ref, input, confirmed } = body;
    if (typeof origin !== "string" || !origin.trim() || typeof tool_ref !== "string" || !tool_ref.trim() ||
        !input || typeof input !== "object" || Array.isArray(input) || confirmed !== true) {
      throw new Error("WebMCP invocation requires origin, tool_ref, object input and explicit confirmed:true");
    }
  }
  return { path: `/api/session/${session_id}/webmcp/${operation}`, body };
}

export function assertWebMCPResult(operation, data) {
  if (data?.untrusted !== true || typeof data.result?.supported !== "boolean" ||
      (operation === "invoke" && (data.requires_verification !== true || !data.result.supported)) ||
      (operation === "discover" && data.result.supported && !Array.isArray(data.result.tools)) ||
      (operation === "verify" && data.result.supported && !Array.isArray(data.result.tools))) {
    throw new Error("Incomplete WebMCP response. Verify effects independently; do not retry.");
  }
}

export async function readEngineResponse(response, { opening = false, closeSession, validate } = {}) {
  let data;
  async function cleanup() {
    if (!opening) return "not_applicable";
    const created = response.headers.get("X-UIAI-Created-Session-ID");
    const id = sessionID(created) ? created : sessionID(data?.session?.id) ? data.session.id : null;
    if (!id || !closeSession) return "unknown_session";
    try { await closeSession(id); return "closed"; }
    catch { return "failed"; } // Returned explicitly; never silently claim cleanup.
  }
  try {
    data = await response.json();
    if (!data || typeof data !== "object" || Array.isArray(data) ||
        (Object.keys(data).length && Object.keys(data).every(key => /^\d+$/.test(key)))) {
      throw new Error("invalid JSON envelope");
    }
    if (!response.ok) {
      if (opening) return { ...data, session_cleanup: await cleanup() };
      return data;
    }
    if (opening) {
      if (!sessionID(data?.session?.id)) throw new Error("missing session identity");
      const created = response.headers.get("X-UIAI-Created-Session-ID");
      if (created && created !== data.session.id) throw new Error("session identity mismatch");
    }
    validate?.(data);
    return data;
  } catch (cause) {
    const cleanupState = await cleanup();
    const evidenceFailure = cause?.code === "epwa_delivery_unavailable";
    const deliveryError = evidenceFailure && cause.delivery_error
      ? { ...cause.delivery_error, ...(opening ? { session_cleanup: cleanupState } : {}) }
      : undefined;
    const error = new Error(deliveryError ? JSON.stringify(deliveryError) :
      (evidenceFailure ? cause.message : "UIAI invalid response: expected a typed JSON/session envelope") +
      (opening ? `; session_cleanup=${cleanupState}` : ""));
    if (deliveryError) error.delivery_error = deliveryError;
    error.code = evidenceFailure ? cause.code : "invalid_engine_response";
    error.status = response.status;
    error.cleanup_state = cleanupState;
    throw error;
  }
}
