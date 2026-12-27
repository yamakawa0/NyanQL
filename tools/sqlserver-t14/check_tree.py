"""承認済みmanifestと内側ZIPのハッシュ照合後、空領域に展開した結果を検査する。"""

import hashlib
import json
import os
import re
import stat
import sys
from pathlib import Path


def digest(value, field):
    if not isinstance(value, str) or not re.fullmatch(r"[0-9a-fA-F]{64}", value):
        raise ValueError("invalid SHA-256: " + field)
    return value.lower()


def check(manifest, root):
    binaries = {"linux": "release_package/NyanQL", "windows": "release_package/NyanQL.exe"}
    target = manifest["target"]
    binary = binaries[target]
    listed = manifest["files"]
    if not isinstance(listed, dict) or set(listed).intersection(binaries.values()) != {binary}:
        raise ValueError("manifest binary path")
    binary_hash = digest(manifest.get("binary_sha256"), "binary_sha256")
    if digest(listed[binary], binary) != binary_hash:
        raise ValueError("manifest binary SHA-256")

    files = {}
    dirs = []
    if not stat.S_ISDIR(root.lstat().st_mode):
        raise ValueError("unexpected extraction root")
    for path in root.rglob("*"):
        name = path.relative_to(root).as_posix()
        mode = path.lstat().st_mode
        directory = stat.S_ISDIR(mode)
        if not directory and not stat.S_ISREG(mode):
            raise ValueError("unexpected file type: " + name)
        if target == "linux":
            expected = 0o700 if directory or name == binary else 0o600
            actual = stat.S_IMODE(mode)
            if actual != expected:
                raise ValueError(f"extracted mode: {name} expected {expected:04o}, got {actual:04o}")
        if directory:
            dirs.append(name + "/")
        else:
            files[name] = hashlib.sha256(path.read_bytes()).hexdigest()

    if files.get(binary) != binary_hash:
        raise ValueError("extracted binary SHA-256")
    if len(files) != 36 or files != {name: digest(value, name) for name, value in listed.items()}:
        raise ValueError("extracted files")
    if len(dirs) != 11 or sorted(dirs) != sorted(manifest["directories"]):
        raise ValueError("extracted directories")
    if target == "linux" and not os.access(root / binary, os.X_OK):
        raise ValueError("executable permission")


if __name__ == "__main__":
    manifest_path, extract_root = map(Path, sys.argv[1:])
    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    if (manifest["product"] != "efb9386a678aeb4180381e5455aa9d9f6e10e0a8" or
            manifest["target"] != "linux" or manifest["version"] != "sqlserver-test-efb9386" or
            manifest["zip"] != "NyanQL_linux-amd64.zip"):
        raise ValueError("Linux candidate identity")
    check(manifest, extract_root)
    print("36 files / 11 directories OK")
