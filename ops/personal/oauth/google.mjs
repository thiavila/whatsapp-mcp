import { createRemoteJWKSet, jwtVerify } from "jose";

const authorizationEndpoint = "https://accounts.google.com/o/oauth2/v2/auth";
const tokenEndpoint = "https://oauth2.googleapis.com/token";
const googleKeys = createRemoteJWKSet(new URL("https://www.googleapis.com/oauth2/v3/certs"));
export const callbackPath = "/google/callback";

export function googleConfigured(env) {
  return typeof env.GOOGLE_CLIENT_ID === "string" &&
    env.GOOGLE_CLIENT_ID.endsWith(".apps.googleusercontent.com") &&
    typeof env.GOOGLE_CLIENT_SECRET === "string" && env.GOOGLE_CLIENT_SECRET.length > 0 &&
    typeof env.GOOGLE_ALLOWED_EMAIL === "string" &&
    /^[a-z0-9.!#$%&'*+/=?^_`{|}~-]+@gmail\.com$/.test(env.GOOGLE_ALLOWED_EMAIL);
}

function callbackUrl(env) {
  return new URL(callbackPath, env.PUBLIC_ORIGIN).href;
}

export async function googleRedirect(oauth, approved, env) {
  const verifier = crypto.randomUUID() + crypto.randomUUID();
  const nonce = crypto.randomUUID();
  const hash = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier));
  const { state, headers } = await oauth.beginUpstream(approved.request, {
    data: { verifier, nonce },
    headers: approved.headers,
  });
  const target = new URL(authorizationEndpoint);
  target.search = new URLSearchParams({
    client_id: env.GOOGLE_CLIENT_ID,
    redirect_uri: callbackUrl(env),
    response_type: "code",
    scope: "openid email",
    state,
    nonce,
    code_challenge_method: "S256",
    code_challenge: Buffer.from(hash).toString("base64url"),
    prompt: "select_account",
  }).toString();
  headers.set("Location", target.href);
  headers.set("Cache-Control", "no-store");
  return new Response(null, { status: 303, headers });
}

export async function verifyGoogleOwner(idToken, nonce, env, keys = googleKeys) {
  const { payload } = await jwtVerify(idToken, keys, {
    algorithms: ["RS256"],
    issuer: ["https://accounts.google.com", "accounts.google.com"],
    audience: env.GOOGLE_CLIENT_ID,
    requiredClaims: ["exp", "iat", "sub", "nonce", "email", "email_verified"],
    maxTokenAge: "10 minutes",
    clockTolerance: 15,
  });
  if (payload.nonce !== nonce || payload.email_verified !== true ||
      payload.email !== env.GOOGLE_ALLOWED_EMAIL ||
      typeof payload.sub !== "string" || !/^[0-9]{1,255}$/.test(payload.sub) ||
      ((Array.isArray(payload.aud) || payload.azp !== undefined) && payload.azp !== env.GOOGLE_CLIENT_ID)) {
    return null;
  }
  return payload.sub;
}

export async function exchangeGoogleCode(code, data, env) {
  const response = await fetch(tokenEndpoint, {
    method: "POST",
    headers: { "Content-Type": "application/x-www-form-urlencoded" },
    body: new URLSearchParams({
      code,
      code_verifier: data.verifier,
      client_id: env.GOOGLE_CLIENT_ID,
      client_secret: env.GOOGLE_CLIENT_SECRET,
      redirect_uri: callbackUrl(env),
      grant_type: "authorization_code",
    }),
    redirect: "manual",
    signal: AbortSignal.timeout(8000),
  });
  if (!response.ok) return null;
  const { id_token: idToken } = await response.json();
  if (typeof idToken !== "string" || idToken.length > 16384) return null;
  return verifyGoogleOwner(idToken, data.nonce, env);
}
