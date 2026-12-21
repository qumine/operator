"""Resume only a complete, attested draft for this approved tag."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys

repo = "qumine/operator"
api = f"repos/{repo}"
tag = os.environ["GITHUB_REF_NAME"]
commit = os.environ["APPROVED_COMMIT"]
snapshot = Path(os.environ["RUNNER_TEMP"]) / "draft.json"
files = ["qumine-crds.yaml", "qumine-install.yaml", f"qumine-operator-{tag[1:]}.tgz", "checksums.txt"]


def read(*args):
    return subprocess.check_output(args)


def find_draft():
    pages = json.loads(read("gh", "api", "--paginate", "--slurp", f"{api}/releases?per_page=100"))
    matches = [r for page in pages for r in page if r["tag_name"] == tag]
    if not matches:
        return None
    if len(matches) != 1:
        sys.exit(f"Multiple releases for {tag}")
    draft = matches[0]
    if not draft["draft"] or draft["prerelease"]:
        sys.exit(f"{tag} already exists outside a stable draft")
    assets = draft["assets"]
    if sorted(a["name"] for a in assets) != sorted(files):
        sys.exit("Unexpected draft assets")
    if any(a["state"] != "uploaded" for a in assets):
        sys.exit("Incomplete draft upload")
    return {"id": draft["id"], "assets": {a["name"]: [a["id"], a["digest"]] for a in assets}}


def verify(draft, download):
    for name, (asset_id, expected) in draft["assets"].items():
        path = Path("dist") / name
        if download:
            path.write_bytes(read("gh", "api", "-H", "Accept: application/octet-stream",
                                  f"{api}/releases/assets/{asset_id}"))
        if "sha256:" + hashlib.sha256(path.read_bytes()).hexdigest() != expected:
            sys.exit(f"Draft digest mismatch for {name}")
        if download:
            subprocess.run(["gh", "attestation", "verify", str(path), "-R", repo,
                        "--signer-workflow", f"{repo}/.github/workflows/release.yml",
                        "--source-ref", f"refs/tags/{tag}", "--source-digest", commit], check=True)
    # Compare the exact file list before trusting any downloaded paths.
    checksums = subprocess.check_output(["sha256sum", *files[:-1]], cwd="dist")
    if sorted(checksums.splitlines()) != sorted(Path("dist/checksums.txt").read_bytes().splitlines()):
        sys.exit("Draft checksums differ")


mode = sys.argv[1]
draft = find_draft()
if mode == "prepare":
    if draft:
        Path("dist").mkdir(exist_ok=True)
        verify(draft, True)
        snapshot.write_text(json.dumps(draft))
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        print(f"resume={'true' if draft else 'false'}", file=output)
elif mode == "record" and draft:
    verify(draft, False)
    snapshot.write_text(json.dumps(draft))
elif mode in ("check", "publish") and draft and draft == json.loads(snapshot.read_text()):
    verify(draft, False)
    remote = json.loads(read("gh", "api", f"{api}/git/ref/tags/{tag}"))
    if remote["object"]["sha"] != read("git", "rev-parse", f"refs/tags/{tag}^{{tag}}").decode().strip():
        sys.exit("Signed tag changed")
    if mode == "check":
        sys.exit(0)
    published = json.loads(read("gh", "api", "-X", "PATCH", f"{api}/releases/{draft['id']}",
                                "-F", "draft=false", "-f", f"make_latest={sys.argv[2]}"))
    if published["id"] != draft["id"] or published["tag_name"] != tag or published["draft"]:
        sys.exit("Unexpected release response")
else:
    sys.exit("Missing or changed release draft")
