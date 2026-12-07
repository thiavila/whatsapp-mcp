#!/usr/bin/env bash
set -euo pipefail

output=${1:?Release output path required}
mkdir -p "$output"
output=$(realpath "$output")
work=$(mktemp -d)
trap 'python3 -c "import shutil,sys; shutil.rmtree(sys.argv[1])" "$work"' EXIT
payload="$work/release"
mkdir -p "$payload"/{bin,whatsapp,telegram,origin,audit,units,sysusers.d,tmpfiles.d}
root=$(git rev-parse --show-toplevel)
sha=$(git rev-parse HEAD)
telegram_sha=87b38d3c453fbf6bb516259732296d5b6fcda376
cd "$root"
install -m 0755 "$(command -v uv)" "$payload/bin/uv"
git archive "$sha" whatsapp-mcp-server | tar -x -C "$payload/whatsapp"
(cd whatsapp-bridge && go build -trimpath -mod=readonly -o "$payload/whatsapp/whatsapp-bridge" .)

git init -q "$work/telegram"
git -C "$work/telegram" fetch --depth 1 https://github.com/chigwell/telegram-mcp.git "$telegram_sha"
test "$(git -C "$work/telegram" rev-parse FETCH_HEAD)" = "$telegram_sha"
git -C "$work/telegram" archive "$telegram_sha" | tar -x -C "$payload/telegram"
cp ops/personal/telegram/{telegram_entrypoint.py,build-constraints.txt} "$payload/telegram/"
cp ops/personal/telegram/{telegram_entrypoint.py,test_entrypoint.py} "$work/"
(
    cd "$payload/telegram"
    uv sync --frozen --no-dev --no-install-project
    uv pip install --python .venv/bin/python --no-deps --build-constraints build-constraints.txt .
)
"$payload/telegram/.venv/bin/python" -B "$work/test_entrypoint.py"
rm -rf "$payload/telegram/.venv" "$payload/telegram/build" "$payload/telegram/telegram_mcp.egg-info"
cp ops/personal/origin/app.py "$payload/origin/"
cp ops/personal/audit/{app.py,store.py} "$payload/audit/"
cp ops/personal/audit/personal-mcp-audit*.service ops/personal/audit/personal-mcp-audit-expire.timer "$payload/units/"
cp ops/personal/personal-mcp-whatsapp.service ops/personal/personal-mcp-whatsapp-bridge.service "$payload/units/"
cp ops/personal/telegram/personal-mcp-telegram.service ops/personal/origin/personal-mcp-ingress@.service "$payload/units/"
cp ops/personal/{sysusers.d,telegram/sysusers.d}/*.conf "$payload/sysusers.d/"
cp ops/personal/tmpfiles.d/*.conf "$payload/tmpfiles.d/"

printf '%s\n' "$sha" > "$payload/commit"
cp ops/personal/pipeline/state-format "$payload/state-format"
cp ops/personal/pipeline/install.py "$output/install.py"
tar -czf "$output/release.tar.gz" -C "$payload" .
(cd "$output" && sha256sum release.tar.gz install.py > SHA256SUMS)
