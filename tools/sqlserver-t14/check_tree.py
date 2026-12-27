"""承認済みmanifestと内側ZIPのハッシュ照合後、空領域に展開した結果を検査する。"""

import hashlib
import json
import os
import stat
import sys
from pathlib import Path


def check(manifest, root):
    files = {}
    dirs = []
    for path in root.rglob("*"):
        name = path.relative_to(root).as_posix()
        mode = path.lstat().st_mode
        if stat.S_ISDIR(mode):
            dirs.append(name + "/")
        elif stat.S_ISREG(mode):
            files[name] = hashlib.sha256(path.read_bytes()).hexdigest()
        else:
            raise ValueError("unexpected file type: " + name)
    if len(files) != 36 or files != manifest["files"]:
        raise ValueError("extracted files")
    if len(dirs) != 11 or sorted(dirs) != sorted(manifest["directories"]):
        raise ValueError("extracted directories")
    if manifest["target"] == "linux" and not os.access(root / "release_package/NyanQL", os.X_OK):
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
