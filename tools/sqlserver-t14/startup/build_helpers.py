"""Macの既存Goから独立した試験ヘルパーだけを2回生成し、バイト一致後に渡す。"""
import argparse
import hashlib
import os
from pathlib import Path
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parent


def build(go, output):
    targets = (("windows", "t14-startup-windows.exe"), ("linux", "t14-startup-linux"))
    with tempfile.TemporaryDirectory() as tmp:
        work = Path(tmp)
        for attempt in range(2):
            for target, name in targets:
                env = dict(PATH="/usr/bin:/bin", HOME=str(work), GOOS=target, GOARCH="amd64", GOAMD64="v1",
                           GOWORK="off", GOENV="off", GOTOOLCHAIN="local", GOPROXY="off", GOSUMDB="off",
                           GOCACHE=str(work / f"cache{attempt}"), CGO_ENABLED="0")
                version = subprocess.check_output([go, "env", "GOVERSION"], cwd=ROOT, env=env, text=True).strip()
                if version != "go1.22.5":
                    raise ValueError("helper Go version")
                subprocess.run([go, "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-pgo=off",
                                "-ldflags=-buildid=", "-o", work / f"{attempt}-{name}", "."],
                               cwd=ROOT, env=env, check=True)
        files = {}
        for _, name in targets:
            data = (work / ("0-" + name)).read_bytes()
            if data != (work / ("1-" + name)).read_bytes():
                raise ValueError("helper reproducibility")
            files[name] = data
        output.mkdir(mode=0o700)
        for name, data in files.items():
            with (output / name).open("xb") as f:
                f.write(data)
            if (output / name).read_bytes() != data:
                raise ValueError("helper readback")
            print(name, len(data), hashlib.sha256(data).hexdigest())


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--go", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    build(args.go.resolve(strict=True), args.output)
