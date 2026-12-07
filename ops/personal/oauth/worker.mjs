import { timingSafeEqual } from "node:crypto";
import { DurableObject } from "cloudflare:workers";
import OAuthProvider, { AuthorizationError, OAuthError } from "@cloudflare/workers-oauth-provider";

import { audit, auditedResponse, clientTag, inspectRpc, rpcOutcome } from "./audit.mjs";
import { callbackPath, exchangeGoogleCode, googleConfigured, googleRedirect } from "./google.mjs";

const scope = "messages:read";
const owner = "personal-owner";
const fixtureGrantLifetime = 86400;
const personalGrantLifetime = 60 * 60 * 24 * 90;
const personalServices = new Map([
  ["WhatsApp", "18782"],
  ["Telegram", "18765"],
]);
const registry = (env) => env.CONNECTIONS.getByName(owner);

export class ConnectionRegistry extends DurableObject {
  async sampleAnonymousDenial(now) {
    return this.ctx.storage.transaction(async (transaction) => {
      const bucket = Math.floor(now / 60_000);
      if (await transaction.get("anonymous-denial-bucket") === bucket) return false;
      await transaction.put("anonymous-denial-bucket", bucket);
      return true;
    });
  }

  async pinOwner(subject) {
    return this.ctx.storage.transaction(async (transaction) => {
      const recorded = await transaction.get("subject");
      if (recorded !== undefined) return recorded === subject;
      await transaction.put("subject", subject);
      return true;
    });
  }

  async allow(id, clientId, lifetime) {
    await this.ctx.storage.put(id, { clientId, expiresAt: Date.now() + lifetime * 1000 });
  }

  async permits(id, clientId) {
    if (typeof id !== "string") return false;
    const entry = await this.ctx.storage.get(id);
    return entry?.clientId === clientId && entry.expiresAt > Date.now();
  }

  async list() {
    const entries = await this.ctx.storage.list();
    return [...entries]
      .filter(([, entry]) => entry.expiresAt > Date.now())
      .map(([id, entry]) => ({ id, ...entry }));
  }

  async revoke(id) {
    await this.ctx.storage.delete(id);
  }
}
const escape = (value) => String(value).replace(/[&<>"']/g, (char) => ({
  "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;",
})[char]);

function sameSecret(input, secret) {
  if (typeof input !== "string" || typeof secret !== "string" ||
      !/^[a-f0-9]{64}$/.test(secret) || !/^[a-f0-9]{64}$/.test(input)) {
    return false;
  }
  return timingSafeEqual(Buffer.from(input), Buffer.from(secret));
}

function ownerAuthorized(request, env) {
  const header = request.headers.get("Authorization");
  return header?.startsWith("Bearer ") && sameSecret(header.slice(7), env.OWNER_KEY);
}

async function completeConnection(request, headers, env, privateOrigin) {
  const connectionId = crypto.randomUUID();
  if (privateOrigin && !await audit(env, {
    operation: "authorize", clientId: request.clientId, grant: connectionId, outcome: "allowed", reason: "ok",
  })) {
    return new Response("Audit service unavailable", { status: 503, headers });
  }
  const { redirectTo } = await env.OAUTH_PROVIDER.completeAuthorization({
    request,
    userId: owner,
    metadata: privateOrigin ? { service: env.PERSONAL_SERVICE } : { fixture: true },
    scope: [scope],
    props: { connectionId },
    revokeExistingGrants: false,
  });
  const lifetime = privateOrigin ? personalGrantLifetime : fixtureGrantLifetime;
  await registry(env).allow(connectionId, request.clientId, lifetime);
  headers.set("Location", redirectTo);
  headers.set("Cache-Control", "no-store");
  return new Response(null, { status: 303, headers });
}

const admin = {
  async fetch(request, env) {
    const path = new URL(request.url).pathname;
    const method = request.method;
    const oauth = env.OAUTH_PROVIDER;
    const privateOrigin = env.ORIGIN_MODE === "private";
    if (privateOrigin && (!personalServices.has(env.PERSONAL_SERVICE) || !googleConfigured(env))) {
      return new Response("Private MCP service unavailable", { status: 503 });
    }
    if (path === "/authorize" && method === "GET") {
      const incoming = await oauth.parseAuthRequest(request);
      if (incoming.codeChallengeMethod !== "S256" || !incoming.codeChallenge ||
          incoming.scope.some((requested) => requested !== scope)) {
        return new Response("Invalid authorization parameters", { status: 400 });
      }
      const client = await oauth.describeConsent(incoming);
      const consent = await oauth.beginConsent(incoming);
      consent.headers.set("Content-Type", "text/html; charset=utf-8");
      consent.headers.set("Cache-Control", "no-store");
      const target = privateOrigin ? " https://accounts.google.com" : "";
      consent.headers.set("Content-Security-Policy", `default-src 'none'; form-action 'self'${target}; frame-ancestors 'none'`);
      const service = privateOrigin ? env.PERSONAL_SERVICE : "Personal MCP test";
      const heading = privateOrigin ? `Authorize read-only access to ${service}` : "Authorize synthetic data";
      return new Response(`<!doctype html><meta charset="utf-8"><title>${escape(service)}</title>
        <h1>${escape(heading)}</h1>
        <p>Client: ${escape(client.clientId)}</p>
        <p>Callback: ${escape(client.redirectUri)}</p>
        <form method="post" action="/authorize">
          <input type="hidden" name="handle" value="${escape(consent.handle)}">
          ${privateOrigin ? '<button type="submit">Continue with Google</button>' :
            '<label>Owner approval key <input name="key" type="password" required></label><button type="submit">Approve read-only access</button>'}
        </form>`, { headers: consent.headers });
    }

    if (path === "/authorize" && method === "POST") {
      if (request.headers.get("Origin") !== env.PUBLIC_ORIGIN ||
          request.headers.get("Content-Type")?.split(";")[0] !== "application/x-www-form-urlencoded") {
        return new Response("Invalid consent request", { status: 400 });
      }
      const form = new URLSearchParams(await request.text());
      if (!privateOrigin && !sameSecret(form.get("key"), env.APPROVAL_KEY)) {
        return new Response("Forbidden", { status: 403 });
      }
      const approved = await oauth.approveConsent(request, form.get("handle"), { scope: [scope] });
      if (privateOrigin) return googleRedirect(oauth, approved, env);
      return completeConnection(approved.request, approved.headers, env, false);
    }

    if (privateOrigin && path === callbackPath && method === "GET") {
      const upstream = await oauth.finishUpstream(request);
      const code = new URL(request.url).searchParams.get("code");
      upstream.headers.set("Cache-Control", "no-store");
      upstream.headers.set("Referrer-Policy", "no-referrer");
      let subject;
      if (code && code.length <= 2048) {
        try {
          subject = await exchangeGoogleCode(code, upstream.data, env);
        } catch {
          // Token verification and upstream failures both deny the request.
        }
      }
      if (!subject || !await env.CONNECTIONS.getByName("google-identity").pinOwner(subject)) {
        const correlation = await audit(env, {
          operation: "authorize", clientId: upstream.request.clientId, outcome: "denied", reason: "identity",
        });
        return auditedResponse(new Response("Google sign-in refused", { status: 403, headers: upstream.headers }), correlation);
      }
      return completeConnection(upstream.request, upstream.headers, env, true);
    }

    if (path === "/owner/grants" && method === "GET") {
      if (!ownerAuthorized(request, env)) {
        return new Response("Forbidden", { status: 403 });
      }
      const grants = await registry(env).list();
      const items = await Promise.all(grants.map(async (grant) => ({ ...grant, auditClient: await clientTag(grant.clientId) })));
      return Response.json({ items }, {
        headers: { "Cache-Control": "no-store" },
      });
    }

    if (path.startsWith("/owner/grants/") && method === "DELETE") {
      if (!ownerAuthorized(request, env)) {
        return new Response("Forbidden", { status: 403 });
      }
      const id = path.slice("/owner/grants/".length);
      if (!/^[A-Za-z0-9_-]{1,128}$/.test(id)) {
        return new Response("Invalid grant", { status: 400 });
      }
      await registry(env).revoke(id);
      return new Response(null, { status: 204 });
    }
    return new Response("Not found", { status: 404 });
  },
};

async function forwardPrivate(request, env, body) {
  if (!env.ORIGIN ||
      !/^[a-f0-9]{64}$/.test(env.ORIGIN_TOKEN ?? "") ||
      personalServices.get(env.PERSONAL_SERVICE) !== env.ORIGIN_PORT) {
    return new Response("Private MCP service unavailable", { status: 503 });
  }
  const headers = new Headers();
  for (const name of ["accept", "content-type", "mcp-protocol-version"]) {
    const value = request.headers.get(name);
    if (value) headers.set(name, value);
  }
  // Avoid forwarding either the OAuth token or client-supplied origin credentials.
  headers.set("Authorization", `Bearer ${env.ORIGIN_TOKEN}`);
  const response = await env.ORIGIN.fetch(`http://127.0.0.1:${env.ORIGIN_PORT}/mcp`, {
    method: "POST",
    headers,
    body,
    redirect: "manual",
  });
  if (response.status === 401 || (response.status >= 300 && response.status < 400)) {
    return new Response("Private MCP service unavailable", { status: 502 });
  }
  const resultHeaders = new Headers();
  const type = response.headers.get("Content-Type");
  if (type) resultHeaders.set("Content-Type", type);
  resultHeaders.set("Cache-Control", "no-store");
  return new Response(response.body, { status: response.status, headers: resultHeaders });
}

const protectedMcp = {
  async fetch(request, env, ctx) {
    const privateOrigin = env.ORIGIN_MODE === "private";
    if (ctx.auth?.userId !== owner || !ctx.auth.scope.includes(scope) || !await registry(env).permits(ctx.props?.connectionId, ctx.auth.clientId)) {
      const metadata = `${env.PUBLIC_ORIGIN}/.well-known/oauth-protected-resource/mcp`;
      const headers = { "WWW-Authenticate": `Bearer error="invalid_token", resource_metadata="${metadata}"` };
      if (privateOrigin) {
        const correlation = await audit(env, {
          clientId: ctx.auth?.clientId, grant: ctx.props?.connectionId,
          outcome: "denied", reason: "revoked",
        });
        if (correlation) headers["X-MCP-Correlation-ID"] = correlation;
      }
      return new Response("Unauthorized", { status: 401, headers });
    }
    if (new URL(request.url).pathname !== "/mcp" || request.method !== "POST") {
      return new Response("Not found", { status: 404 });
    }
    if (privateOrigin) {
      const { operation, tool, body, tooLarge } = await inspectRpc(request);
      const response = tooLarge ? new Response("Request too large", { status: 413 }) :
        await forwardPrivate(request, env, body).catch(() => new Response("Private MCP service unavailable", { status: 502 }));
      const correlation = await audit(env, {
        operation, tool, clientId: ctx.auth.clientId, grant: ctx.props.connectionId,
        ...await rpcOutcome(response),
      });
      return auditedResponse(response, correlation);
    }
    if (env.ORIGIN_MODE && env.ORIGIN_MODE !== "fixture") {
      return new Response("MCP service unavailable", { status: 503 });
    }
    const rpc = await request.json();
    const respond = (result) => Response.json({ jsonrpc: "2.0", id: rpc.id, result });
    if (rpc.method === "initialize") {
      return respond({
        protocolVersion: "2025-11-25",
        capabilities: { tools: {} },
        serverInfo: { name: "personal-oauth-fixture", version: "1" },
      });
    }
    if (rpc.method === "notifications/initialized") {
      return new Response(null, { status: 202 });
    }
    if (rpc.method === "tools/list") {
      return respond({ tools: [{
        name: "read_fixture",
        description: "Read one synthetic message",
        inputSchema: { type: "object", properties: {}, additionalProperties: false },
        annotations: { readOnlyHint: true },
      }] });
    }
    if (rpc.method === "tools/call" && rpc.params?.name === "read_fixture") {
      return respond({ content: [{ type: "text", text: "Synthetic message" }] });
    }
    return Response.json({
      jsonrpc: "2.0", id: rpc.id, error: { code: -32601, message: "Unknown method or tool" },
    });
  },
};

export default {
  async fetch(request, env, ctx) {
    if (new URL(request.url).origin !== env.PUBLIC_ORIGIN) {
      return new Response("Unrecognized origin", { status: 421 });
    }
    const provider = new OAuthProvider({
      apiRoute: "/mcp",
      apiHandler: protectedMcp,
      defaultHandler: admin,
      authorizeEndpoint: "/authorize",
      tokenEndpoint: "/token",
      clientRegistrationEndpoint: "/register",
      accessTokenTTL: 300,
      refreshTokenTTL: env.ORIGIN_MODE === "private" ? personalGrantLifetime : fixtureGrantLifetime,
      tokenExchangeCallback: async (exchange) => {
        if (exchange.userId !== owner ||
            !await registry(env).permits(exchange.props?.connectionId, exchange.clientId)) {
          if (env.ORIGIN_MODE === "private" && exchange.grantType === "refresh_token") {
            await audit(env, {
              operation: "refresh", clientId: exchange.clientId, grant: exchange.props?.connectionId,
              outcome: "denied", reason: "revoked",
            });
          }
          throw new OAuthError("invalid_grant", { description: "Connection revoked" });
        }
        if (env.ORIGIN_MODE === "private" && exchange.grantType === "refresh_token" && !await audit(env, {
          operation: "refresh", clientId: exchange.clientId, grant: exchange.props.connectionId,
          outcome: "allowed", reason: "ok",
        })) {
          throw new OAuthError("temporarily_unavailable", { statusCode: 503 });
        }
      },
      scopesSupported: [scope],
      requiredScopes: [scope],
      resourceMetadata: { resource: `${env.PUBLIC_ORIGIN}/mcp` },
    });
    try {
      const response = await provider.fetch(request, env, ctx);
      if (env.ORIGIN_MODE === "private" && new URL(request.url).pathname === "/mcp" &&
          response.status === 401 && !response.headers.has("X-MCP-Correlation-ID") &&
          await env.CONNECTIONS.getByName("anonymous-denials").sampleAnonymousDenial(Date.now())) {
        const correlation = await audit(env, { outcome: "denied", reason: "unauthorized" });
        return auditedResponse(response, correlation);
      }
      return response;
    } catch (error) {
      if (error instanceof AuthorizationError) {
        return new Response("Invalid authorization request", { status: 400 });
      }
      throw error;
    }
  },
};
