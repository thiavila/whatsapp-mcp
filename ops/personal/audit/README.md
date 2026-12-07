# Private activity audit

The audit service runs on the Hetzner host with its own systemd identity and a
0700 state directory. Cloudflare Workers submit events through a shared private audit VPC service and an independent secret for each MCP. An accepted
request requires the audit service to acknowledge its event. The collector
accepts a fixed schema and never receives request arguments, response content,
OAuth credentials, IP addresses or Google account details.

An event records server time, service, operation, tool from the recognized
catalog, client fingerprint, grant identifier when available, outcome and
correlation ID. Anonymous denials have no client or grant and are sampled at most once a minute per service. Authorized or revoked client calls retain their individual event. A request forwarded
successfully can still return an empty result under the chat policy. Explicit
RPC errors are recorded as denials. The audit outcome does not disclose which
conversations exist.

The client fingerprint is displayed as `auditClient` in the owner's OAuth
grant listing. It is the SHA-256 of the MCP client ID. To correlate a request,
use its `X-MCP-Correlation-ID` header. Ordinary Hermes service identities must
never gain access to the audit directory.

On the server, an administrator can query events without sharing a service
credential:

```sh
sudo /usr/bin/python3 -B /opt/personal-mcp/current/audit/store.py query \
  --from 2026-12-01T00:00:00Z --until 2026-12-08T00:00:00Z \
  --client "$audit_client" --outcome denied
```

The database is capped at 256 MiB. The timer deletes events older than 90 days every hour, with secure deletion
and a WAL checkpoint. If this database is included in host backups, configure
their retention to match the audit policy. The audit endpoint must stay on
private loopback port 18788.
