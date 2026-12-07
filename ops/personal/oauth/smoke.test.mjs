import assert from "node:assert/strict";
import { createHash, randomBytes } from "node:crypto";
import { test } from "node:test";
import { build } from "esbuild";
import { Miniflare } from "miniflare";

const origin = "https://personal.example.test";
const resource = origin + "/mcp";
const ownerKey = randomBytes(32).toString("hex");
const approvalKey = randomBytes(32).toString("hex");
const formType = "application/x-www-form-urlencoded";

for (const privateOrigin of [false, true]) {
test(`MCP OAuth grants are restricted and individually revocable (${privateOrigin ? "private origin" : "fixture"})`, async () => {
  const originToken = randomBytes(32).toString("hex");
  let originRequests = 0;
  const mockOrigin = async (request) => {
    originRequests++;
    assert.equal(request.url, "http://127.0.0.1:18782/mcp");
    assert.equal(request.headers.get("Authorization"), "Bearer " + originToken);
    assert.equal(request.headers.get("Origin"), null);
    const rpc = await request.json();
    if (rpc.params?.name !== "read_fixture") {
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
      ...(privateOrigin && { ORIGIN_MODE: "private", PERSONAL_SERVICE: "WhatsApp", ORIGIN_TOKEN: originToken, ORIGIN_PORT: "18782" }),
    },
    ...(privateOrigin && { serviceBindings: { ORIGIN: mockOrigin } }),
    kvNamespaces: ["OAUTH_KV"],
    durableObjects: { CONNECTIONS: "ConnectionRegistry" },
  });
  const request = (path, options) => worker.dispatchFetch(origin + path, { redirect: "manual", ...options });
  const rpc = (token, name = "read_fixture") => request("/mcp", {
    method: "POST",
    headers: { "Content-Type": "application/json", ...(token && { Authorization: "Bearer " + token }) },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "tools/call", params: { name } }),
  });
  const postForm = (path, body, headers = {}) => request(path, {
    method: "POST",
    headers: { "Content-Type": formType, ...headers },
    body: new URLSearchParams(body).toString(),
  });

  async function connect(callback, testDenials = false) {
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
    const consentPage = await consent.text();
    assert.match(consentPage, privateOrigin ? /Authorize read-only access to WhatsApp/ : /Authorize synthetic data/);
    const handle = consentPage.match(/name="handle" value="([^"]+)"/)[1];
    const consentHeaders = { Origin: origin, Cookie: cookie };
    if (testDenials) {
      assert.equal((await postForm("/authorize", { handle, key: "0".repeat(64) }, consentHeaders)).status, 403);
      assert.equal((await postForm("/authorize", { handle, key: approvalKey }, { Origin: origin })).status, 400);
    }
    const approved = await postForm("/authorize", { handle, key: approvalKey }, consentHeaders);
    assert.equal(approved.status, 303, await approved.clone().text());
    if (testDenials) {
      assert.equal((await postForm("/authorize", { handle, key: approvalKey }, consentHeaders)).status, 400);
    }
    const callbackURL = new URL(approved.headers.get("Location"));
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
    assert.match(unauthorized.headers.get("WWW-Authenticate"), /resource_metadata=/);
    const metadata = await request("/.well-known/oauth-protected-resource/mcp");
    assert.equal((await metadata.json()).resource, resource);

    const first = await connect("https://client-one.example.test/callback", true);
    const second = await connect("https://client-two.example.test/callback");
    assert.equal((await (await rpc(first.access_token)).json()).result.content[0].text, "Synthetic message");
    assert.equal((await (await rpc(first.access_token, "send_message")).json()).error.code, -32601);
    const headers = { Authorization: "Bearer " + ownerKey };
    const listing = await request("/owner/grants", { headers });
    const grants = (await listing.json()).items;
    const grant = grants.find((item) => item.clientId === first.client_id);
    assert.ok(grant);
    assert.equal((await request("/owner/grants/" + grant.id, { method: "DELETE", headers })).status, 204);
    const beforeRevoked = originRequests;
    assert.equal((await rpc(first.access_token)).status, 401);
    assert.equal(originRequests, beforeRevoked);
    assert.equal((await rpc(second.access_token)).status, 200);
    if (privateOrigin) assert.equal(originRequests, beforeRevoked + 1);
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
