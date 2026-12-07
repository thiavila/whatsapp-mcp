# Personal MCP releases on the Hetzner server

Build from the reviewed commit merged to `main`. Dispatch **Personal MCP VM
release** and wait for the successful run. The workflow packages the exact
WhatsApp source and the pinned Telegram source. It attests both the installer
and the release archive. Use a GitHub CLI that supports artifact attestations:

```sh
python3 ops/personal/pipeline/verify-release.py "$run_id" "$release_commit" "$release_directory"
```

If the verification host and the Hetzner server differ, download the
artifact from the same run on the server. Compare both byte hashes with the
verified output before running its installer. Never build or copy an ad hoc
binary into the active release. Run from the verified directory on Ubuntu
24.04 x86-64 with Python 3.12.

```sh
sudo python3 install.py --bundle release.tar.gz --commit "$release_commit" --sha256 "$bundle_hash" --stage-only
sudo python3 install.py --bundle release.tar.gz --commit "$release_commit" --sha256 "$bundle_hash" --activate
sudo python3 install.py --rollback
```

Add `--enable-audit` when activating the audit service for the first time.
The two root-only audit credentials are loaded from
`/etc/personal-mcp/audit-whatsapp.token` and `/etc/personal-mcp/audit-telegram.token`.
An initial selection only installs units and prepares the release. Pair
accounts and preserve the WhatsApp history before starting their units. On
subsequent updates the installer serializes changes, restarts one service
chain at a time and checks health. A failed transition restores the original release. If the installer is
interrupted before cleanup, rerun it to reconcile the recorded transition. A rollback switches to the previous verified
release and preserves the state directories. It refuses incompatible state
formats. Changes that migrate the data or credentials require their own
reviewed migration and recovery procedure.

The WhatsApp history and device session have separate persistent directories.
Telegram's session and private audit data each live under their own service
identity. The ingress for each MCP has an independent dynamic identity and
origin token. Configure `UVICORN_PORT=18782` for WhatsApp and
`UVICORN_PORT=18765` for Telegram in `/etc/personal-mcp/origin-<service>.env`.
These listeners and the audit port 18788 stay on loopback.

Activate and verify audit on the server before publishing the edge. Roll
the edge back first if the server rollback removes audit; the Worker denies
successful responses when audit is unavailable.

**Personal MCP edge** deploys each HTTPS Worker separately from `main`.
The GitHub environment provides the restricted Cloudflare deploy token,
Google web client credentials, the personal Google account reference and
its service-specific owner, origin and audit credentials. The Google web
client needs the exact `/google/callback` HTTPS URL for each service. The
first verified Google login pins the immutable Google subject in the
service's Durable Object. Each MCP authorization can be revoked individually.

A tool change follows the same package and activation path. Changes
originating in Telegram's upstream repository ship when the reviewed pin is
updated. Once the server is healthy, call `tools/list` against the running
endpoint and then against each compatible client's connection. Record any
rediscovery or reconnection requirement only when observed in that client.
