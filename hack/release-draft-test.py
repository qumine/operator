"""Exercise the draft handoff without GitHub credentials or registry access."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

script = Path(__file__).resolve().with_name("release-draft.py")
tag = "v1.2.3"
files = {"qumine-crds.yaml": b"crds", "qumine-install.yaml": b"install",
         "qumine-operator-1.2.3.tgz": b"chart"}
files["checksums.txt"] = "".join(
    f"{hashlib.sha256(data).hexdigest()}  {name}\n" for name, data in files.items()
).encode()
assets = [{"name": name, "id": i, "state": "uploaded",
           "digest": "sha256:" + hashlib.sha256(data).hexdigest()}
          for i, (name, data) in enumerate(files.items())]
draft = dict(tag_name=tag, draft=True, prerelease=False, id=42, assets=assets)


def run(mode, releases, error=None):
    Path("pages").write_text(json.dumps([[], releases]))
    result = subprocess.run([sys.executable, script, mode, "false"], capture_output=True, text=True)
    if error:
        assert result.returncode and error in result.stderr, result
    else:
        result.check_returncode()


with tempfile.TemporaryDirectory() as root:
    os.chdir(root)
    os.environ.update(PATH=root + os.pathsep + os.environ["PATH"], GITHUB_OUTPUT="output",
                      RUNNER_TEMP=root, GITHUB_REF_NAME=tag, APPROVED_COMMIT="approved")
    for i, data in enumerate(files.values()):
        Path(str(i)).write_bytes(data)
    Path("git").write_text("#!/bin/sh\necho signed\n")
    Path("gh").write_text("""#!/usr/bin/env bash
set -eu
case "$*" in
  "api --paginate "*) cat pages ;;
  "api -H "*) cat "${4##*/}" ;;
  "attestation verify dist/"*" -R qumine/operator --signer-workflow qumine/operator/.github/workflows/release.yml --source-ref refs/tags/v1.2.3 --source-digest approved")
    echo "$3" >> verified
    test ! -f untrusted ;;
  "api repos/qumine/operator/git/ref/tags/v1.2.3") cat remote ;;
  "api -X PATCH repos/qumine/operator/releases/42 -F draft=false -f make_latest=false")
    touch published
    echo '{"id":42,"tag_name":"v1.2.3","draft":false}' ;;
  *) exit 1 ;;
esac
""")
    for tool in ["gh", "git"]:
        Path(tool).chmod(0o755)
    run("prepare", [])
    assert Path("output").read_text() == "resume=false\n"
    run("prepare", [dict(draft, draft=False)], "outside a stable draft")
    run("prepare", [dict(draft, assets=assets[:-1])], "Unexpected draft assets")
    run("prepare", [draft, draft], "Multiple releases")
    run("prepare", [draft])
    assert sorted(Path("verified").read_text().splitlines()) == sorted("dist/" + n for n in files)
    run("record", [draft])
    run("publish", [dict(draft, id=43)], "Missing or changed")
    Path("remote").write_text('{"object":{"sha":"changed"}}')
    run("publish", [draft], "Signed tag changed")
    assert not Path("published").exists()
    Path("remote").write_text('{"object":{"sha":"signed"}}')
    run("publish", [draft])
    assert Path("published").exists()
    Path("untrusted").touch()
    run("prepare", [draft], "CalledProcessError")
    Path("0").write_text("changed")
    run("prepare", [draft], "Draft digest mismatch")
