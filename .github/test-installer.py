"""Exercise the published shell pipeline over loopback HTTPS, without GitHub."""

import hashlib
import json
import platform
import shutil
import ssl
import subprocess
import sys
import tarfile
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

TAG = "v0.2.0-rc.1"
GENERATOR = Path(__file__).resolve().with_name("render-installer.sh")


class Assets(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        asset = self.server.assets.get(self.path)
        if not asset or not asset.exists():
            self.send_error(404)
            return
        data = asset.read_bytes()
        self.send_response(200)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data[:32] if self.server.interrupt else data)


def release_assets(dist, tag, server, native, base):
    """Check the exact assets supplied to gh release create before publication."""
    script = (dist / "install.sh").read_text()
    manifest = (dist / "SHA256SUMS.txt").read_text().splitlines()
    assert len(manifest) == 2, manifest
    for arch in ("amd64", "arm64"):
        name = f"swarm_{tag}_linux_{arch}"
        archive = dist / f"{name}.tar.gz"
        digest = hashlib.sha256(archive.read_bytes()).hexdigest()
        assert f"{digest}  {archive.name}" in manifest and digest in script, name
        server.assets[f"/vitarb/swarm/releases/download/{tag}/{archive.name}"] = archive
        with tarfile.open(archive, "r:gz") as tar:
            for file in ("LICENSE", "THIRD_PARTY_LICENSES.txt", "swarm"):
                member = tar.getmember(f"{name}/{file}")
                assert member.isfile() and member.size > 0, member.name
            executable = base / f"{name}.bin"
            executable.write_bytes(tar.extractfile(f"{name}/swarm").read())
        info = subprocess.check_output(["go", "version", "-m", executable], text=True)
        for setting in ("CGO_ENABLED=0", "GOOS=linux", f"GOARCH={arch}"):
            assert f"build\t{setting}\n" in info, info
    return script, (base / f"swarm_{tag}_linux_{native}.bin").read_bytes()


def test(base, server):
    home = base / "home with spaces"
    home.mkdir()
    tools = base / "bin"
    tools.mkdir()
    for tool in ["curl", "tar", "gzip", "sha256sum", "chmod", "rm", "mktemp"]:
        (tools / tool).symlink_to(shutil.which(tool))
    uname = tools / "uname"
    uname.write_text(
        '#!/bin/sh\ncase "$1" in -m) echo "$CPU";; -s) echo "$OS";; esac\n'
    )
    uname.chmod(0o755)
    # Supply only the installer's declared utilities and a clean user profile.
    env = {"PATH": str(tools), "HOME": str(home), "CURL_CA_BUNDLE": str(base / "cert")}
    server.assets = {}
    server.interrupt = False

    def package(arch, executable):
        name = f"swarm_{TAG}_linux_{arch}"
        pkg = base / name
        pkg.mkdir(exist_ok=True)
        (pkg / "swarm").write_bytes(executable)
        archive = base / f"{name}.tar.gz"
        subprocess.run(["tar", "-czf", archive, name], cwd=base, check=True)
        server.assets[f"/vitarb/swarm/releases/download/{TAG}/{archive.name}"] = archive

    def local(script):
        origin = "https://github.com/"
        assert script.count(origin) == 1
        return script.replace(origin, f"https://127.0.0.1:{server.server_port}/")

    def render():
        subprocess.run(["bash", GENERATOR, TAG, base], check=True)
        subprocess.run(["sha256sum", "-c", "SHA256SUMS.txt"], cwd=base, check=True)
        return local((base / "install.sh").read_text())

    for arch in ("amd64", "arm64"):
        package(arch, f'#!/bin/sh\necho {arch}\nprintf "%s\\n" "$@"\nexit 7\n'.encode())
    script = render()

    def run(cpu="amd64", system="Linux", error=None):
        args = ["--yes", "--json", "--harness", "codex", "two words"]
        proc = subprocess.run(
            ["/bin/sh", "-s", "--", *args],
            input=script,
            check=False,
            env=dict(env, CPU=cpu, OS=system),
            capture_output=True,
            text=True,
            timeout=10,
        )
        assert not list(home.iterdir()), "bootstrap left staged files"
        if error:
            assert proc.returncode == 1 and not proc.stdout and error in proc.stderr, (
                proc
            )
        else:
            arch = "amd64" if cpu in ("amd64", "x86_64") else "arm64"
            assert proc.returncode == 7, proc
            assert proc.stdout.splitlines() == [
                arch,
                "setup",
                "--install-binary",
                *args,
            ]

    for cpu in ("amd64", "x86_64", "arm64", "aarch64"):
        run(cpu)
    run(system="Darwin", error="Linux required")
    run(cpu="riscv64", error="unsupported CPU")
    server.interrupt = True
    run(error="download failed")
    server.interrupt = False
    archive = next(iter(server.assets.values()))
    archive.write_bytes(b"corrupt")
    run(error="SHA-256 mismatch")
    archive.unlink()
    run(error="download failed")
    package("amd64", b"")
    script = render()
    run(error="empty executable")

    (tools / "sha256sum").unlink()
    run(error="missing sha256sum")
    (tools / "sha256sum").symlink_to(shutil.which("sha256sum"))

    # Exercise the real Go handoff with no user's config, login or server.
    cpu = platform.machine()
    native = "arm64" if cpu in ("arm64", "aarch64") else "amd64"
    tag = None
    if len(sys.argv) == 2:
        cli = Path(sys.argv[1]).read_bytes()
        package(native, cli)
        script = render()
    elif len(sys.argv) == 4 and sys.argv[1] == "--release":
        tag = sys.argv[2]
        server.assets.clear()
        script, cli = release_assets(Path(sys.argv[3]), tag, server, native, base)
        script = local(script)
    else:
        raise SystemExit("usage: test-installer.py BINARY | --release TAG DIST_DIR")
    binary = home / ".local/bin/swarm"
    for flags in (["--dry-run"], [], []):  # Preview, install, repeat.
        proc = subprocess.run(
            ["/bin/sh", "-s", "--", "--binary-only", "--json", *flags],
            input=script,
            text=True,
            cwd=home,
            env=dict(env, CPU=cpu, OS="Linux"),
            stdout=subprocess.PIPE,
            timeout=10,
            check=True,
        )
        report = json.loads(proc.stdout)
        assert report["binary"] == str(binary) and report["dry_run"] == bool(flags)
        assert not list(home.glob(".swarm-install.*"))
        if flags:
            assert not list(home.iterdir()), "preview changed HOME"
        else:
            assert binary.read_bytes() == cli
    if tag:
        assert report["version"] == tag, report

    # Client-only config keeps teardown away from the developer's server.
    config = home / ".config/swarm/swarm.toml"
    config.parent.mkdir(parents=True)
    config.write_text('[client]\nserver = "https://hub.invalid"\n')
    receipt = home / ".local/state/swarm/install.json"
    skill = home / ".codex/skills/swarm/SKILL.md"

    def swarm(*args):
        subprocess.run([binary, *args], cwd=home, env=env, timeout=10, check=True)

    swarm("install", "--harness", "codex", "--no-hooks")
    swarm("uninstall", "--all", "--dry-run")
    assert binary.is_file() and receipt.is_file() and skill.is_file()
    swarm("uninstall", "--all")
    assert config.is_file() and not any(p.exists() for p in (binary, receipt, skill))


with (
    tempfile.TemporaryDirectory() as tmp,
    HTTPServer(("127.0.0.1", 0), Assets) as server,
):
    base = Path(tmp)
    subprocess.run(
        [
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-nodes",
            "-keyout",
            "key",
            "-out",
            "cert",
            "-days",
            "1",
            "-subj",
            "/CN=127.0.0.1",
            "-addext",
            "subjectAltName=IP:127.0.0.1",
        ],
        cwd=base,
        check=True,
        stderr=subprocess.DEVNULL,
    )
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(base / "cert", base / "key")
    server.socket = context.wrap_socket(server.socket, server_side=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        test(base, server)
    finally:
        server.shutdown()
