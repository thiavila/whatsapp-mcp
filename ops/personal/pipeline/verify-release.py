"""Download the release from its official GitHub run and verify its provenance."""

import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess


REPO = "thiavila/whatsapp-mcp"
WORKFLOW = ".github/workflows/personal-mcp-vm-release.yml"


def gh(*args, **kwargs):
    return subprocess.run(("gh", *args), check=True, **kwargs)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("run_id")
    parser.add_argument("commit")
    parser.add_argument("download", type=Path)
    args = parser.parse_args()
    if not re.fullmatch("[0-9]+", args.run_id) or not re.fullmatch("[0-9a-f]{40}", args.commit):
        parser.error("Supply a numeric action run and a full commit hash")
    run = json.loads(gh("api", f"repos/{REPO}/actions/runs/{args.run_id}", capture_output=True).stdout)
    expected = ("main", args.commit, REPO, WORKFLOW, "workflow_dispatch", "success")
    actual = (run["head_branch"], run["head_sha"], run["head_repository"]["full_name"],
              run["path"], run["event"], run["conclusion"])
    if actual != expected:
        parser.error("Run is not a successful official release for the expected main commit")

    args.download.mkdir(mode=0o700)
    gh("run", "download", args.run_id, "-R", REPO, "-n", "personal-mcp-vm-release", "-D", str(args.download))
    for name in ("install.py", "release.tar.gz"):
        path = args.download / name
        gh("attestation", "verify", str(path), "-R", REPO, "--signer-workflow", f"{REPO}/{WORKFLOW}",
           "--source-ref", "refs/heads/main", "--source-digest", args.commit)
        with path.open("rb") as file:
            print(f"{hashlib.file_digest(file, 'sha256').hexdigest()}  {name}")


if __name__ == "__main__":
    main()
