"""Install a personal MCP release downloaded from the official workflow.

Verify the installer and bundle attestations against the release workflow. Pass
the verified source commit and the SHA256 of the verified bundle. Installation
stages verified files. Use --activate for a compatible update and --rollback
to select the previous verified release. Session and data paths remain separate.
"""

import argparse
import fcntl
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile
import time
from urllib.request import Request, urlopen


BASE = Path("/opt/personal-mcp")
SYSTEM_UNITS = Path("/etc/systemd/system")
LEGACY_STATE_FORMATS = {"058d52963aaf5ed32a6d65b069613cc2d6a268da": "1"}
CHAINS = (
    ("personal-mcp-whatsapp-bridge.service", "personal-mcp-whatsapp.service", "personal-mcp-ingress@whatsapp.service"),
    ("personal-mcp-telegram.service", "personal-mcp-ingress@telegram.service"),
    ("personal-mcp-audit.service", "personal-mcp-audit-expire.timer"),
)
UNITS = (
    "personal-mcp-whatsapp.service",
    "personal-mcp-whatsapp-bridge.service",
    "personal-mcp-telegram.service",
    "personal-mcp-audit.service",
    "personal-mcp-audit-expire.service",
    "personal-mcp-audit-expire.timer",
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
    with tempfile.NamedTemporaryFile(prefix="." + target.name, dir=target.parent, delete=False) as stream:
        temp = Path(stream.name)
        try:
            stream.write(source.read_bytes())
            stream.flush()
            os.fchmod(stream.fileno(), 0o644)
            os.fsync(stream.fileno())
            os.replace(temp, target)
        finally:
            temp.unlink(missing_ok=True)


def prepare_release(args):
    if not re.fullmatch(r"[0-9a-f]{40}", args.commit) or not re.fullmatch(r"[0-9a-f]{64}", args.sha256):
        raise ValueError("Invalid release identity")
    blob = args.bundle.read_bytes()
    if hashlib.sha256(blob).hexdigest() != args.sha256:
        raise ValueError("Artifact checksum mismatch")

    releases = BASE / "releases"
    releases.mkdir(mode=0o755, parents=True, exist_ok=True)
    destination = releases / args.commit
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
            (staged / ".bundle-sha256").write_text(args.sha256 + "\n")
            # Virtual environments have absolute paths. Resolve dependencies
            # after placing the candidate at its final immutable directory.
            staged.rename(destination)

    if (destination / "commit").read_text().strip() != args.commit:
        raise ValueError("Installed commit marker mismatch")
    identity = destination / ".bundle-sha256"
    if identity.is_file() and identity.read_text().strip() != args.sha256:
        raise ValueError("Release commit is already staged with a different artifact digest")
    marker = destination / ".prepared"
    if not marker.exists() and destination.name not in LEGACY_STATE_FORMATS:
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
        marker.touch()
    return destination


def stage_units(destination):
    for directory, name in CONFIGS:
        (Path("/etc") / directory).mkdir(mode=0o755, exist_ok=True)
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
            if (sources / name).is_file():
                (instances / name).symlink_to(sources / name)
        run("systemd-analyze", "verify", "--man=no", "--generators=no",
            *map(str, sorted(instances.iterdir())))
    for name in UNITS:
        if (sources / name).is_file():
            publish_file(sources / name, SYSTEM_UNITS / name)
    run("systemctl", "daemon-reload")


def get_link(name):
    link = BASE / name
    if not os.path.lexists(link):
        return None
    if not link.is_symlink() or link.resolve().parent != (BASE / "releases").resolve():
        raise ValueError(f"Invalid release pointer {name}")
    release = link.resolve()
    if (release / "commit").read_text().strip() != release.name:
        raise ValueError("Invalid release pointer commit")
    return release


def set_link(name, release):
    link = BASE / name
    if release is None:
        link.unlink(missing_ok=True)
    else:
        with tempfile.TemporaryDirectory(prefix=".pointer-", dir=BASE) as directory:
            temporary = Path(directory) / name
            temporary.symlink_to(release)
            os.replace(temporary, link)
    directory = os.open(BASE, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(directory)
    finally:
        os.close(directory)


def state_format(release):
    marker = release / "state-format"
    return marker.read_text().strip() if marker.is_file() else LEGACY_STATE_FORMATS.get(release.name)


def is_active(unit):
    return subprocess.run(("systemctl", "is-active", "--quiet", unit), check=False).returncode == 0


def has_unit(release, unit):
    template = unit.split("@", 1)[0] + "@.service" if "@" in unit else unit
    return (release / "units" / template).is_file()


def http_check(port, token_file=None):
    path = "/api/health" if port == 18080 else "/mcp"
    body = None if port == 18080 else b'{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
    headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
    if token_file:
        token = (Path("/etc/personal-mcp") / token_file).read_text().strip()
        headers["Authorization"] = f"Bearer {token}"
    request = Request(f"http://127.0.0.1:{port}{path}", data=body, headers=headers)
    with urlopen(request, timeout=5) as response:
        if port == 18080:
            health = json.load(response)
            return health.get("connected") is True and health.get("logged_in") is True
        if "text/event-stream" in response.headers.get("Content-Type", ""):
            for line in response:
                if line.startswith(b"data:"):
                    return bool(json.loads(line[5:]).get("result", {}).get("tools"))
            return False
        return bool(json.load(response).get("result", {}).get("tools"))


def health_check(chain):
    limit = time.monotonic() + 40
    while time.monotonic() < limit:
        try:
            index = CHAINS.index(chain)
            if index == 0 and http_check(18080, "whatsapp-bridge.token") and http_check(18782, "origin-whatsapp.token"):
                return
            if index == 1 and http_check(18765, "origin-telegram.token"):
                return
            if index == 2:
                for service in ("whatsapp", "telegram"):
                    token = (Path("/etc/personal-mcp") / f"audit-{service}.token").read_text().strip()
                    request = Request(f"http://127.0.0.1:18788/audit/{service}/health",
                                      headers={"Authorization": f"Bearer {token}"})
                    with urlopen(request, timeout=5) as response:
                        if response.status != 204:
                            break
                else:
                    return
        except (OSError, ValueError):
            pass
        time.sleep(2)
    raise RuntimeError(f"Release did not become healthy for {chain[0]}")


def restart(previous, target, active, *, enable_audit=False, check_health=True):
    # Activate one chain at a time. Stop the writer last, after its readers.
    for chain in CHAINS:
        stopped = [unit for unit in reversed(chain) if is_active(unit)]
        if stopped:
            run("systemctl", "stop", *stopped)
        retired = [unit for unit in chain if has_unit(previous, unit) and not has_unit(target, unit)]
        if retired:
            run("systemctl", "disable", *retired)
            for unit in retired:
                (SYSTEM_UNITS / unit).unlink(missing_ok=True)
            run("systemctl", "daemon-reload")
        desired = [unit for unit in chain if unit in active and has_unit(target, unit)]
        if chain == CHAINS[2] and enable_audit:
            run("systemctl", "enable", *chain)
            desired = list(chain)
        if desired:
            run("systemctl", "start", *desired)
            if check_health and len(desired) == len(chain):
                health_check(chain)


def persist_transition(current, target, active):
    with tempfile.NamedTemporaryFile(mode="w", prefix=".transition-", dir=BASE, delete=False) as stream:
        temporary = Path(stream.name)
        try:
            previous = get_link("previous")
            json.dump({"current": current.name, "target": target.name, "active": sorted(active),
                       "previous": previous.name if previous else None}, stream)
            stream.flush()
            os.fsync(stream.fileno())
            os.replace(temporary, BASE / ".transition.json")
        finally:
            temporary.unlink(missing_ok=True)


def recover_transition():
    journal = BASE / ".transition.json"
    if not journal.exists():
        return
    state = json.loads(journal.read_text())
    def resolve(commit):
        if not isinstance(commit, str) or not re.fullmatch(r"[a-f0-9]{40}", commit):
            raise ValueError("Invalid interrupted release transition")
        release = BASE / "releases" / commit
        if not release.is_dir() or (release / "commit").read_text().strip() != commit:
            raise ValueError("Invalid release in interrupted transition")
        return release

    old, new = (resolve(state[key]) for key in ("current", "target"))
    previous = resolve(state["previous"]) if state["previous"] else None
    if get_link("current") == new and get_link("previous") == old:
        journal.unlink()
        return False

    set_link("current", old)
    stage_units(old)
    set_link("previous", previous)
    active = set(state["active"])
    try:
        restart(new, old, active, check_health=False)
    except (OSError, subprocess.CalledProcessError) as error:
        print(f"Prior release restored, but a service failed to start: {error}", file=sys.stderr)
    journal.unlink()
    print("Restored the release selected before an interrupted transition")
    for chain in CHAINS:
        if all(unit in active and has_unit(old, unit) for unit in chain):
            try:
                health_check(chain)
            except RuntimeError as error:
                print(str(error), file=sys.stderr)
    return True


def switch_release(target, *, enable_audit=False):
    current = get_link("current")
    if current is None:
        set_link("current", target)
        try:
            stage_units(target)
            if enable_audit:
                run("systemctl", "enable", "--now", *CHAINS[2])
                health_check(CHAINS[2])
        except BaseException:
            set_link("current", None)
            raise
        return
    if current == target:
        if enable_audit:
            run("systemctl", "enable", "--now", *CHAINS[2])
            health_check(CHAINS[2])
        return
    if not state_format(target) or state_format(current) != state_format(target):
        raise ValueError("Release state formats differ; review a separate migration")
    active = {unit for chain in CHAINS for unit in chain if is_active(unit)}
    for chain in CHAINS[:2]:
        if any(unit in active for unit in chain) and not all(unit in active for unit in chain):
            raise ValueError(f"Check existing service health before switching {chain[0]}")
    persist_transition(current, target, active)
    set_link("current", target)
    try:
        stage_units(target)
        restart(current, target, active, enable_audit=enable_audit)
    except BaseException:
        recover_transition()
        raise
    set_link("previous", current)
    (BASE / ".transition.json").unlink()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--bundle", type=Path)
    parser.add_argument("--commit")
    parser.add_argument("--sha256")
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--stage-only", action="store_true")
    modes.add_argument("--activate", action="store_true")
    modes.add_argument("--rollback", action="store_true")
    parser.add_argument("--enable-audit", action="store_true")
    args = parser.parse_args()
    if os.getuid() != 0:
        parser.error("Run the installer as root")
    if args.enable_audit and not args.activate:
        parser.error("--enable-audit needs --activate")
    if args.rollback and any((args.bundle, args.commit, args.sha256)):
        parser.error("--rollback uses the previous locally verified release")
    if not args.rollback and not all((args.bundle, args.commit, args.sha256)):
        parser.error("--bundle, --commit and --sha256 are required")
    os.umask(0o022)
    BASE.mkdir(mode=0o755, parents=True, exist_ok=True)
    with (BASE / ".release.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        restored = recover_transition()
        if restored and args.rollback:
            return
        if args.rollback:
            target = get_link("previous")
            if target is None:
                parser.error("No previous release is available")
        else:
            target = prepare_release(args)
        current = get_link("current")
        if not args.stage_only and (args.activate or args.rollback or current is None):
            switch_release(target, enable_audit=args.enable_audit)
            print(f"Personal MCP release {target.name} selected")
        else:
            print(f"Personal MCP release {target.name} staged")


if __name__ == "__main__":
    main()
