// Runs only in UIAI's isolated main-frame world. Tools and their contents are
// page data, never code for this broker. No page-supplied polyfill is consulted.
async function webMCP(operation, origin, ref, input, query) {
  const api = Object.getOwnPropertyDescriptor(Document.prototype, "modelContext")?.get?.call(document);
  const methods = {
    register: typeof api?.registerTool === "function",
    discover: typeof api?.getTools === "function",
    invoke: typeof api?.executeTool === "function",
    toolchange: !!api && "ontoolchange" in api,
    deferred_readiness: typeof api?.waitForToolsUntil === "function",
  };
  const supported = isSecureContext && methods.register && methods.discover && methods.invoke && methods.toolchange;
  const status = {origin, supported, methods, secure: isSecureContext};
  // Report new native members as observations, not automatically authorized actions.
  if (operation === "status") {
    status.native_members = api ? Object.getOwnPropertyNames(Object.getPrototypeOf(api))
      .filter(name => name !== "constructor").sort().slice(0, 64) : [];
  }
  const reject = reason => ({rejection: reason});
  if (window !== top || location.origin !== origin) return reject("origin_changed");
  if (!supported) {
    if (operation === "invoke") return reject("unsupported");
    return {...status, reason: !isSecureContext ? "insecure_context" : api ? "incomplete_native_api" : "native_api_unavailable"};
  }
  if (operation === "status") return status;

  // verify (#342): an INDEPENDENT read-back of the live registry. It needs no
  // tool_ref, so it still works after an invoke consumed the ref: re-read
  // getTools, confirm the named tool (query = tool name) is still registered,
  // and surface its current schema so schema drift is observable. Page content
  // remains untrusted; this confirms registration, not the invoke's effect —
  // the caller cross-checks the effect against the returned snapshot.
  if (operation === "verify") {
    const filter = query.trim().toLowerCase();
    const schema = s => typeof s === "string" ? JSON.parse(s) : s;
    const tools = await api.getTools();
    const matches = [];
    for (const tool of tools) {
      if ((tool.source ?? tool.window) !== window || tool.origin !== origin) continue;
      if (filter && tool.name.toLowerCase() !== filter) continue;
      matches.push({
        name: tool.name, description: tool.description,
        input_schema: schema(tool.inputSchema) ?? {type: "object", properties: {}},
        output_schema: schema(tool.outputSchema), annotations: tool.annotations,
      });
      if (matches.length >= 16) break;
    }
    return {...status, verified: matches.length > 0, tool_name: query.trim() || null, tools: matches, count: matches.length};
  }

  // An isolated world survives repeated calls on this document, not reloads.
  // Invalidate even same-name, same-schema re-registrations and SPA navigation.
  const key = Symbol.for("uiai.webmcp");
  let state = globalThis[key];
  if (!state) {
    state = globalThis[key] = {refs: new Map(), revision: 0};
    const invalidate = () => { state.refs.clear(); state.revision++; };
    api.addEventListener("toolchange", invalidate);
    window.addEventListener("pagehide", invalidate);
    window.addEventListener("hashchange", invalidate);
    window.navigation?.addEventListener("currententrychange", invalidate);
  }
  const revision = state.revision;
  const here = location.href;
  const saved = state.refs.get(ref);
  if (operation === "invoke" && (!saved || here !== saved.href)) return reject("stale_ref");
  if (operation === "discover") state.refs.clear();
  else { state.refs.delete(ref); state.pending = ref; }
  const tools = await api.getTools();
  if (revision !== state.revision || here !== location.href) return reject("registry_changed");
  if (operation === "invoke" && state.pending !== ref) return reject("cancelled");

  const candidates = [];
  const filter = query.trim().toLowerCase();
  let chars = 0, truncated = false;
  for (const tool of tools) {
    if ((tool.source ?? tool.window) !== window || tool.origin !== origin) continue;
    // Filter before budgeting. A valid ref can identify a tool beyond
    // the first result set; invocation must never rely on registry order.
    if (operation === "discover" ? !tool.name.toLowerCase().includes(filter) : tool.name !== saved.tool.name) continue;
    // Read fields explicitly: Chrome 160+ returns a Tool, not a dictionary.
    const schema = s => typeof s === "string" ? JSON.parse(s) : s;
    const metadata = {
      name: tool.name, description: tool.description,
      input_schema: schema(tool.inputSchema) ?? {type: "object", properties: {}},
      output_schema: schema(tool.outputSchema), annotations: tool.annotations,
    };
    const manifest = JSON.stringify(metadata);
    if (operation === "discover") {
      if (manifest.length > 8192) { truncated = true; continue; }
      if ((chars += manifest.length) > 32768 || candidates.length >= 16) {
        truncated = true;
        break;
      }
      const tool_ref = crypto.randomUUID();
      state.refs.set(tool_ref, {tool, href: here, manifest});
      candidates.push({...metadata, tool_ref});
    } else if (manifest === saved.manifest) {
      // Never retry in a different argument format: a rejection can follow a
      // completed action. Use the original registered handle where supported.
      // Legacy WebIDL converts input to DOMString. Newer builds accept
      // the object directly. Supply both representations in a single call;
      // the non-enumerable symbol is not part of the serialized tool input.
      Object.defineProperty(input, Symbol.toPrimitive, {value: () => JSON.stringify(input)});
      const controller = new AbortController();
      state.pending = undefined;
      state.running = {ref, controller};
      const timeout = setTimeout(() => controller.abort(), 11000);
      try {
        const result = await api.executeTool(saved.tool, input,
          {signal: controller.signal});
        let output = result;
        if (typeof result === "string") {
          try { output = JSON.parse(result); } catch { /* unstructured result */ }
        }
        // A normal business catalog can exceed the 16 KiB input limit.
        // Bound UTF-8 bytes, not characters, before crossing the browser boundary.
        const encoded = JSON.stringify(output);
        if (encoded && (encoded.length > 65536 || new TextEncoder().encode(encoded).byteLength > 65536))
          return {...status, output_omitted: true, omission_reason: "output_size_limit"};
        return {...status, output};
      } finally {
        clearTimeout(timeout);
        if (state.running?.ref === ref) state.running = undefined;
      }
    }
  }
  if (operation !== "discover") return reject("stale_ref");
  return {...status, tools: candidates, truncated};
}
