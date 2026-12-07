import assert from "node:assert/strict";
import { createHash, randomBytes } from "node:crypto";
import { test } from "node:test";
import { build } from "esbuild";
import { Miniflare } from "miniflare";
import { exportJWK, generateKeyPair, SignJWT } from "jose";

const origin = "https://personal.example.test";
const resource = origin + "/mcp";
const ownerKey = randomBytes(32).toString("hex");
const approvalKey = randomBytes(32).toString("hex");
const formType = "application/x-www-form-urlencoded";

for (const privateOrigin of [false, true]) {
test(`MCP OAuth grants are restricted and individually revocable (${privateOrigin ? "private origin" : "fixture"})`, async () => {
  const originToken = randomBytes(32).toString("hex");
  const googleClient = "synthetic-client.apps.googleusercontent.com";
  const googleEmail = "synthetic-owner@gmail.com";
  const { privateKey, publicKey } = await generateKeyPair("RS256", { extractable: true });
  const jwk = { ...await exportJWK(publicKey), kid: "synthetic-key", alg: "RS256" };
  const googleCodes = new Map();
  async function mockGoogle(request) {
    if (request.url === "https://www.googleapis.com/oauth2/v3/certs") {
      return Response.json({ keys: [jwk] });
    }
    assert.equal(request.url, "https://oauth2.googleapis.com/token");
    const form = new URLSearchParams(await request.text());
    assert.equal(form.get("client_id"), googleClient);
    assert.equal(form.get("client_secret"), "synthetic-secret");
    assert.equal(form.get("redirect_uri"), origin + "/google/callback");
    const session = googleCodes.get(form.get("code"));
    assert.ok(session);
    googleCodes.delete(form.get("code"));
    assert.equal(createHash("sha256").update(form.get("code_verifier")).digest("base64url"), session.challenge);
    const id_token = await new SignJWT(session.claims)
      .setProtectedHeader({ alg: "RS256", kid: jwk.kid })
      .setIssuer("https://accounts.google.com").setAudience(googleClient)
      .setIssuedAt().setExpirationTime("5m").sign(privateKey);
    return Response.json({ id_token });
  }
  const auditToken = randomBytes(32).toString("hex");
  const events = [];
  let auditAvailable = true;
  async function mockAudit(request) {
    assert.equal(request.url, "http://127.0.0.1:18788/audit/whatsapp");
    assert.equal(request.headers.get("Authorization"), "Bearer " + auditToken);
    const event = await request.json();
    assert.deepEqual(Object.keys(event).sort(), [
      "client", "correlation", "grant", "operation", "outcome", "reason", "service", "tool",
    ]);
    if (!auditAvailable) return new Response(null, { status: 503 });
    events.push(event);
    return new Response(null, { status: 204 });
  }
  let originRequests = 0;
  let visibleTools = ["list_messages"];
  const mockOrigin = async (request) => {
    originRequests++;
    assert.equal(request.url, "http://127.0.0.1:18782/mcp");
    assert.equal(request.headers.get("Authorization"), "Bearer " + originToken);
    assert.equal(request.headers.get("Origin"), null);
    const rpc = await request.json();
    if (rpc.method === "tools/list") {
      return Response.json({ jsonrpc: "2.0", id: rpc.id, result: { tools: visibleTools.map(name => ({ name })) } });
    }
    if (rpc.params?.name !== "list_messages") {
      return Response.json({ error: { code: -32601 } });
    }
    return Response.json({ result: { content: [{ text: "Synthetic message" }] } });
  };
  const bundle = await build({
    entryPoints: ["worker.mjs"],
    bundle: true,
    platform: "node",
    format: "esm",
    external: ["cloudflare:workers"],
    write: false,
  });
  const worker = new Miniflare({
    modules: true,
    script: bundle.outputFiles[0].text,
    compatibilityDate: "2026-07-30",
    compatibilityFlags: ["nodejs_compat"],
    bindings: {
      PUBLIC_ORIGIN: origin, OWNER_KEY: ownerKey, APPROVAL_KEY: approvalKey,
      ...(privateOrigin && { ORIGIN_MODE: "private", PERSONAL_SERVICE: "WhatsApp", ORIGIN_TOKEN: originToken, ORIGIN_PORT: "18782",
      GOOGLE_CLIENT_ID: googleClient, GOOGLE_CLIENT_SECRET: "synthetic-secret", GOOGLE_ALLOWED_EMAIL: googleEmail, AUDIT_TOKEN: auditToken }),
    },
    ...(privateOrigin && { serviceBindings: { ORIGIN: mockOrigin, AUDIT: mockAudit }, outboundService: mockGoogle }),
    kvNamespaces: ["OAUTH_KV"],
    durableObjects: { CONNECTIONS: "ConnectionRegistry" },
  });
  const request = (path, options) => worker.dispatchFetch(origin + path, { redirect: "manual", ...options });
  const rpc = (token, name = privateOrigin ? "list_messages" : "read_fixture") => request("/mcp", {
    method: "POST",
    headers: { "Content-Type": "application/json", ...(token && { Authorization: "Bearer " + token }) },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "tools/call", params: { name } }),
  });
  const postForm = (path, body, headers = {}) => request(path, {
    method: "POST",
    headers: { "Content-Type": formType, ...headers },
    body: new URLSearchParams(body).toString(),
  });

  async function connect(callback, testDenials = false, deniedClaims = null) {
    const registration = await request("/register", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        client_name: "Fixture connector",
        redirect_uris: [callback],
        token_endpoint_auth_method: "none",
        grant_types: ["authorization_code", "refresh_token"],
        response_types: ["code"],
      }),
    });
    assert.equal(registration.status, 201, await registration.clone().text());
    const { client_id } = await registration.json();
    const verifier = randomBytes(32).toString("base64url");
    const authorizeQuery = new URLSearchParams({
      response_type: "code",
      client_id,
      redirect_uri: callback,
      resource,
      scope: "messages:read",
      state: randomBytes(32).toString("hex"),
      code_challenge_method: "S256",
      code_challenge: createHash("sha256").update(verifier).digest("base64url"),
    });

    if (testDenials) {
      const wrongResource = new URLSearchParams(authorizeQuery);
      wrongResource.set("resource", "https://foreign.example.test/mcp");
      const rejected = await request("/authorize?" + wrongResource);
      assert.ok([302, 303, 400].includes(rejected.status));
      assert.doesNotMatch(await rejected.text(), /Owner approval key/);
      assert.equal((await request("/owner/grants")).status, 403);
    }
    const consent = await request("/authorize?" + authorizeQuery);
    assert.equal(consent.status, 200, await consent.clone().text());
    const cookie = consent.headers.get("Set-Cookie").split(";")[0];
    if (privateOrigin) assert.match(consent.headers.get("Content-Security-Policy"), /form-action 'self' https:\/\/accounts\.google\.com/);
    const consentPage = await consent.text();
    assert.match(consentPage, privateOrigin ? /Authorize read-only access to WhatsApp/ : /Authorize synthetic data/);
    const handle = consentPage.match(/name="handle" value="([^"]+)"/)[1];
    const consentHeaders = { Origin: origin, Cookie: cookie };
    if (testDenials) {
      if (!privateOrigin) assert.equal((await postForm("/authorize", { handle, key: "0".repeat(64) }, consentHeaders)).status, 403);
      assert.equal((await postForm("/authorize", { handle, key: approvalKey }, { Origin: origin })).status, 400);
    }
    const approved = await postForm("/authorize", { handle, key: approvalKey }, consentHeaders);
    assert.equal(approved.status, 303, await approved.clone().text());
    if (testDenials) {
      assert.equal((await postForm("/authorize", { handle, key: approvalKey }, consentHeaders)).status, 400);
    }
    let redirect = approved.headers.get("Location");
    if (privateOrigin) {
      assert.doesNotMatch(consentPage, /Owner approval key/);
      const google = new URL(redirect);
      assert.equal(google.origin, "https://accounts.google.com");
      assert.equal(google.searchParams.get("code_challenge_method"), "S256");
      const code = randomBytes(20).toString("hex");
      googleCodes.set(code, {
        challenge: google.searchParams.get("code_challenge"),
        claims: { email: googleEmail, sub: "137000001", email_verified: true, nonce: google.searchParams.get("nonce"), ...deniedClaims },
      });
      const path = "/google/callback?" + new URLSearchParams({ state: google.searchParams.get("state"), code });
      if (testDenials) assert.equal((await request(path)).status, 400);
      const googleCookies = approved.headers.getSetCookie().map(value => value.split(";")[0]).join("; ");
      const callbackReply = await request(path, { headers: { Cookie: googleCookies } });
      if (deniedClaims) {
        assert.equal(callbackReply.status, 403, await callbackReply.clone().text());
        return;
      }
      assert.equal(callbackReply.status, 303, await callbackReply.clone().text());
      redirect = callbackReply.headers.get("Location");
      if (testDenials) assert.equal((await request(path, { headers: { Cookie: googleCookies } })).status, 400);
    }
    const callbackURL = new URL(redirect);
    assert.equal(callbackURL.origin, new URL(callback).origin);
    assert.equal(callbackURL.searchParams.get("state"), authorizeQuery.get("state"));
    const params = {
      grant_type: "authorization_code", client_id, redirect_uri: callback, resource,
      code: callbackURL.searchParams.get("code"), code_verifier: verifier,
    };
    if (testDenials) {
      const wrongProof = await postForm("/token", { ...params, code_verifier: randomBytes(32).toString("base64url") });
      assert.equal(wrongProof.status, 400);
    }
    const exchanged = await postForm("/token", params);
    assert.equal(exchanged.status, 200, await exchanged.clone().text());
    return { client_id, ...await exchanged.json() };
  }

  try {
    const unauthorized = await rpc(null);
    assert.equal(unauthorized.status, 401);
    assert.equal(originRequests, 0);
    if (privateOrigin) {
      await rpc(null);
      assert.equal(events.filter(event => event.reason === "unauthorized").length, 1);
    }
    assert.match(unauthorized.headers.get("WWW-Authenticate"), /resource_metadata=/);
    const metadata = await request("/.well-known/oauth-protected-resource/mcp");
    assert.equal((await metadata.json()).resource, resource);

    if (privateOrigin) {
      await connect("https://denied.example.test/callback", false, { email: "different@gmail.com" });
      await connect("https://denied.example.test/callback", false, { email_verified: false });
      await connect("https://denied.example.test/callback", false, { nonce: "incorrect-nonce" });
    }
    const first = await connect("https://client-one.example.test/callback", true);
    if (privateOrigin) await connect("https://denied.example.test/callback", false, { sub: "137000002" });
    const second = await connect("https://client-two.example.test/callback");
    const read = await rpc(first.access_token);
    assert.equal((await read.json()).result.content[0].text, "Synthetic message");
    const firstTag = createHash("sha256").update(first.client_id).digest("hex");
    if (privateOrigin) {
      const entry = events.find(event => event.correlation === read.headers.get("X-MCP-Correlation-ID"));
      assert.equal(entry.client, firstTag);
      assert.equal(entry.operation, "tools/call");
      assert.equal(entry.tool, "list_messages");
      assert.equal(entry.outcome, "allowed");
      assert.equal(events.find(event => event.reason === "unauthorized").client, null);
      assert.equal(events.filter(event => event.reason === "identity").length, 4);
    }
    const refusedTool = await rpc(first.access_token, "send_message");
    assert.equal((await refusedTool.json()).error.code, -32601);
    if (privateOrigin) {
      const entry = events.find(event => event.correlation === refusedTool.headers.get("X-MCP-Correlation-ID"));
      assert.equal(entry.client, firstTag);
      assert.equal(entry.tool, "other");
      assert.equal(entry.outcome, "denied");
    }
    const headers = { Authorization: "Bearer " + ownerKey };
    const listing = await request("/owner/grants", { headers });
    const grants = (await listing.json()).items;
    const grant = grants.find((item) => item.clientId === first.client_id);
    assert.ok(grant);
    assert.equal((await request("/owner/grants/" + grant.id, { method: "DELETE", headers })).status, 204);
    const beforeRevoked = originRequests;
    const revoked = await rpc(first.access_token);
    assert.equal(revoked.status, 401);
    if (privateOrigin) {
      const entry = events.find(event => event.correlation === revoked.headers.get("X-MCP-Correlation-ID"));
      assert.equal(entry.client, firstTag);
      assert.equal(entry.grant, grant.id);
      assert.equal(entry.outcome, "denied");
    }
    assert.equal(originRequests, beforeRevoked);
    assert.equal((await rpc(second.access_token)).status, 200);
    if (privateOrigin) {
      assert.equal(originRequests, beforeRevoked + 1);
      const secondTag = createHash("sha256").update(second.client_id).digest("hex");
      assert.ok(events.some(event => event.client === secondTag && event.operation === "tools/call"));
      auditAvailable = false;
      assert.equal((await rpc(second.access_token)).status, 503);
      auditAvailable = true;
      const catalog = async () => {
        const reply = await request("/mcp", {
          method: "POST",
          headers: { "Content-Type": "application/json", Authorization: "Bearer " + second.access_token },
          body: JSON.stringify({ jsonrpc: "2.0", id: 2, method: "tools/list" }),
        });
        return (await reply.json()).result.tools.map(tool => tool.name);
      };
      assert.deepEqual(await catalog(), ["list_messages"]);
      visibleTools = ["list_messages", "get_chat"];
      assert.deepEqual(await catalog(), ["list_messages", "get_chat"]);
      visibleTools = ["list_messages"];
      assert.deepEqual(await catalog(), ["list_messages"]);
    }
    const refresh = await postForm("/token", {
      grant_type: "refresh_token", client_id: first.client_id, refresh_token: first.refresh_token, resource,
    });
    assert.equal(refresh.status, 400);
    assert.equal((await refresh.json()).error, "invalid_grant");
  } finally {
    await worker.dispose();
  }
});
}
