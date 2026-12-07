"""Install a personal MCP release downloaded from the official workflow.

Verify the installer and bundle attestations against the release workflow. Pass
the verified source commit and the SHA256 of the verified bundle. Installation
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
        uv = str(destination / "bin/uv")
        python = "/usr/bin/python3"
        whatsapp = destination / "whatsapp/whatsapp-mcp-server"
        telegram = destination / "telegram"
        run(uv, "sync", "--python", python, "--frozen", "--no-dev", "--no-editable",
            "--group", "bootstrap", cwd=whatsapp)
        run(uv, "sync", "--python", python, "--frozen", "--no-dev", "--no-install-project",
            cwd=telegram)
        run(uv, "pip", "install", "--python", ".venv/bin/python", "--no-deps",
            "--build-constraints", "build-constraints.txt", ".", cwd=telegram)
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
    sources = destination / "units"
    with tempfile.TemporaryDirectory(prefix="personal-mcp-systemd-") as directory:
        instances = Path(directory)
        for service in ("whatsapp", "telegram"):
            (instances / f"personal-mcp-ingress@{service}.service").symlink_to(
                sources / "personal-mcp-ingress@.service"
            )
        for name in UNITS[:-1]:
            (instances / name).symlink_to(sources / name)
        run("systemd-analyze", "verify", "--man=no", "--generators=no",
            *map(str, sorted(instances.iterdir())))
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
