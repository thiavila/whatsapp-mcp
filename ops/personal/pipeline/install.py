"""Install a personal MCP release downloaded from the official workflow.

Pass the workflow's commit and the SHA256 from the GitHub artifact. Installation
stages files and systemd units without starting services or pairing an account.
"""

import argparse
import hashlib
import io
import os
from pathlib import Path
import re
import subprocess
import tarfile
import tempfile


BASE = Path("/opt/personal-mcp")
UNITS = (
    "personal-mcp-whatsapp.service",
    "personal-mcp-whatsapp-bridge.service",
    "personal-mcp-telegram.service",
    "personal-mcp-ingress@.service",
)
CONFIGS = (
    ("sysusers.d", "personal-mcp-whatsapp.conf"),
    ("sysusers.d", "personal-mcp-telegram.conf"),
    ("tmpfiles.d", "personal-mcp-whatsapp.conf"),
)


def run(*args, cwd=None):
    subprocess.run(args, cwd=cwd, check=True)


def publish_file(source, target):
    if target.is_symlink() or (target.exists() and not target.is_file()):
        raise ValueError(f"Unexpected installation path: {target}")
    temp = target.with_name("." + target.name + ".personal-mcp")
    with temp.open("xb") as stream:
        stream.write(source.read_bytes())
        stream.flush()
        os.fsync(stream.fileno())
    os.replace(temp, target)


def install(args):
    if os.getuid() != 0:
        raise ValueError("Run the installer as root")
    if not re.fullmatch(r"[0-9a-f]{40}", args.commit) or not re.fullmatch(r"[0-9a-f]{64}", args.sha256):
        raise ValueError("Invalid release identity")
    blob = args.bundle.read_bytes()
    if hashlib.sha256(blob).hexdigest() != args.sha256:
        raise ValueError("Artifact checksum mismatch")

    releases = BASE / "releases"
    releases.mkdir(mode=0o755, parents=True, exist_ok=True)
    destination = releases / args.commit
    current = BASE / "current"
    if os.path.lexists(current) and (not current.is_symlink() or current.resolve() != destination):
        raise ValueError("A different release is active; use a separately reviewed update")
    if not destination.exists():
        with tempfile.TemporaryDirectory(prefix=".candidate-", dir=releases) as directory:
            staged = Path(directory) / "release"
            staged.mkdir(mode=0o755)
            with tarfile.open(fileobj=io.BytesIO(blob), mode="r:gz") as archive:
                for member in archive:
                    if not (member.isfile() or member.isdir()):
                        raise ValueError(f"Unsupported release entry: {member.name}")
                    archive.extract(member, staged, filter="data")
            if (staged / "commit").read_text().strip() != args.commit:
                raise ValueError("Artifact commit mismatch")
            # Virtual environments have absolute paths. Resolve dependencies
            # after placing the candidate at its final immutable directory.
            staged.rename(destination)

    if (destination / "commit").read_text().strip() != args.commit:
        raise ValueError("Installed commit marker mismatch")
    if not current.exists():
        for project, extra in [
            (destination / "whatsapp/whatsapp-mcp-server", ("--group", "bootstrap")),
            (destination / "telegram", ()),
        ]:
            run(str(destination / "bin/uv"), "sync", "--python", "/usr/bin/python3",
                "--frozen", "--no-dev", "--no-editable", *extra, cwd=project)
        origin_venv = destination / "origin/.venv"
        if not origin_venv.is_symlink():
            origin_venv.symlink_to("../whatsapp/whatsapp-mcp-server/.venv")
        current.symlink_to(destination)

    stage_units(destination)
    print(f"Personal MCP release {args.commit} installed without activation")


def stage_units(destination):
    for directory, name in CONFIGS:
        publish_file(destination / directory / name, Path("/etc") / directory / name)
    run("systemd-sysusers", *(name for directory, name in CONFIGS if directory == "sysusers.d"))
    run("systemd-tmpfiles", "--create", *(name for directory, name in CONFIGS if directory == "tmpfiles.d"))
    unit_sources = [destination / "units" / name for name in UNITS]
    run("systemd-analyze", "verify", "--man=no", "--generators=no", *map(str, unit_sources))
    for name in UNITS:
        publish_file(destination / "units" / name, Path("/etc/systemd/system") / name)
    run("systemctl", "daemon-reload")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bundle", type=Path, required=True)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--sha256", required=True)
    os.umask(0o022)
    install(parser.parse_args())
