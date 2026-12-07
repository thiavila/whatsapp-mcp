# MCP personal OAuth fixture

This Worker returns a single fictional message. It has no credentials for
WhatsApp or Telegram, no production route and no proxy to the VM.

Run `npm ci` and `npm test`. The test uses a local Worker runtime and isolated
in-memory KV and Durable Object storage. It checks discovery from an unauthenticated request, PKCE code
exchange, single-use browser-bound consent, tenant-owner authorization,
denial of writes, and revoking one client while another continues to work.

Access and refresh both check a per-connection registry in a Durable Object,
whose storage is strongly consistent. The registry rejects a revoked connection
even when the OAuth library still recognizes its token in KV.

The production integration needs a private connection to the VM and a
deny-by-default policy for chat access. Test revocation through the deployed
infra before attaching personal data, including requests routed from more than
one location.
