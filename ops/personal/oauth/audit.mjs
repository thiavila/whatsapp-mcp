const knownTools = new Set(["get_chat", "get_message_context", "list_chats", "list_messages", "get_messages"]);
const operations = new Set(["initialize", "tools/list", "tools/call"]);
const maxRequestBytes = 64 * 1024;

export async function inspectRpc(request) {
  if (!request.body) return { operation: "other", tool: null, body: null };
  const reader = request.body.getReader();
  const chunks = [];
  let length = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    length += value.byteLength;
    if (length > maxRequestBytes) {
      await reader.cancel();
      return { operation: "other", tool: null, tooLarge: true };
    }
    chunks.push(value);
  }
  const body = new Uint8Array(length);
  let offset = 0;
  for (const chunk of chunks) {
    body.set(chunk, offset);
    offset += chunk.byteLength;
  }
  let rpc;
  try {
    rpc = JSON.parse(new TextDecoder().decode(body));
  } catch {
    return { operation: "other", tool: null, body };
  }
  const operation = operations.has(rpc?.method) ? rpc.method : "other";
  const tool = operation === "tools/call" ?
    (knownTools.has(rpc.params?.name) ? rpc.params.name : "other") : null;
  return { operation, tool, body };
}

export async function clientTag(clientId) {
  if (!clientId) return null;
  return Buffer.from(await crypto.subtle.digest(
    "SHA-256", new TextEncoder().encode(clientId),
  )).toString("hex");
}

export async function audit(env, {
  operation = "other", tool = null, clientId, grant = null, outcome, reason,
}) {
  const service = env.PERSONAL_SERVICE?.toLowerCase();
  const correlation = crypto.randomUUID();
  if (!env.AUDIT || !["whatsapp", "telegram"].includes(service) ||
      !/^[a-f0-9]{64}$/.test(env.AUDIT_TOKEN ?? "")) {
    return null;
  }
  const client = await clientTag(clientId);
  try {
    const response = await env.AUDIT.fetch(`http://127.0.0.1:18788/audit/${service}`, {
      method: "POST",
      headers: { Authorization: `Bearer ${env.AUDIT_TOKEN}`, "Content-Type": "application/json" },
      body: JSON.stringify({ service, operation, tool, client, grant, outcome, reason, correlation }),
      redirect: "manual",
      signal: AbortSignal.timeout(4000),
    });
    if (response.status === 204) return correlation;
  } catch {
    // Fail closed for successful requests when their audit event cannot be delivered.
  }
  return null;
}

export function auditedResponse(response, correlation) {
  if (!correlation) {
    return response.ok ? new Response("Audit service unavailable", { status: 503 }) : response;
  }
  const headers = new Headers(response.headers);
  headers.set("X-MCP-Correlation-ID", correlation);
  return new Response(response.body, { status: response.status, headers });
}

// Inspect only the RPC status in the first frame, with a bounded memory cost.
// The original response remains intact and no reply bytes are sent to audit.
export async function rpcOutcome(response) {
  if (!response.ok) return response.status < 500 ?
    { outcome: "denied", reason: "malformed" } : { outcome: "failed", reason: "origin" };
  const success = { outcome: "allowed", reason: "ok" };
  const type = response.headers.get("Content-Type") ?? "";
  const sse = type.startsWith("text/event-stream");
  if (!response.body || (!sse && !type.startsWith("application/json"))) return success;
  const reader = response.clone().body.getReader();
  const decoder = new TextDecoder();
  let text = "";
  let bytes = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) {
        text += decoder.decode();
        break;
      }
      bytes += value.byteLength;
      if (bytes > 64 * 1024) return success;
      text += decoder.decode(value, { stream: true });
      if (sse && /^data:.*$/m.test(text) && /\r?\n\r?\n/.test(text)) break;
    }
    const data = sse ? text.match(/^data: ?(.*)$/m)?.[1] : text;
    const rpc = data ? JSON.parse(data) : null;
    return rpc?.error || rpc?.result?.isError === true ? { outcome: "denied", reason: "policy" } : success;
  } catch {
    return { outcome: "failed", reason: "origin" };
  } finally {
    void reader.cancel().catch(() => {});
  }
}
