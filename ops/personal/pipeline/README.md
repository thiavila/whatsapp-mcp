# Personal MCP release on Hermes

The **Personal MCP VM release** workflow packages the two personal services
from `main` and attests both the installer and the release archive. Confirm
that the run completed successfully on the expected full commit. Download
the named artifact before installation. Verify the two attestations with a
GitHub CLI that supports artifact attestations.

```sh
for file in install.py release.tar.gz; do
  gh attestation verify "$file" -R thiavila/whatsapp-mcp \
    --signer-workflow thiavila/whatsapp-mcp/.github/workflows/personal-mcp-vm-release.yml \
    --source-ref refs/heads/main --source-digest "$release_commit"
done
sha256sum --check SHA256SUMS
```

Run the verified installer on Ubuntu 24.04 x86-64 with Python 3.12. If
verification and installation use different machines, record both verified
file hashes and check them again on the target before running the installer.
Pass `--bundle release.tar.gz --commit "$release_commit" --sha256 "$bundle_hash"`.
The installer stages the release and systemd units. Pair accounts and migrate
the WhatsApp messages database before activating the individual services.

The **Personal MCP edge** workflow deploys each HTTPS Worker separately.
The associated GitHub environment owns the account token and its service's
OAuth keys and origin credential. Configure `UVICORN_PORT=18782` for WhatsApp
and `UVICORN_PORT=18765` for Telegram in
`/etc/personal-mcp/origin-<service>.env`. Both ports stay on loopback.

Telegram's allowlist accepts exact Telethon peer IDs: positive for users,
negative for basic groups and the marked negative form for channels. WhatsApp
accepts exact chat JIDs. Real OAuth connections permit read-only access for
up to 90 days per consent and can be revoked individually at any time.
