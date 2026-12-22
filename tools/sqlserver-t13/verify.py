"""受理時点のGitオブジェクトと作業中のT13資材を読み取り専用で照合する。"""
import hashlib
import subprocess
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
START = "cb1f7222f4fefa092e9eb672e3ca9410a1c04f25"


def git(*args):
    return subprocess.check_output(["git", *args], cwd=ROOT)


def digest(data):
    return hashlib.sha256(data).hexdigest()


def check(condition, label):
    if not condition:
        raise ValueError(label)


def verify():
    prior = git("ls-tree", "-r", "--name-only", START, "tools").decode().splitlines()
    manifests = [name for name in prior if name.endswith("/assets.sha256")]
    count = 0
    for name in manifests:
        data = git("show", START + ":" + name)
        check((ROOT / name).read_bytes() == data, "既存資材一覧 " + name)
        rev = git("log", "-1", "--format=%H", START, "--", name).decode().strip()
        for line in data.decode().splitlines():
            target, path = line.split("  ", 1)
            if name == "tools/sqlserver-t03/assets.sha256":
                path = "tools/" + path
            check(digest(git("show", rev + ":" + path)) == target, "受理時のGitオブジェクト " + path)
            if path != "main_test.go":
                check(digest((ROOT / path).read_bytes()) == target, "既存ファイル " + path)
            count += 1
    check((len(manifests), count) == (14, 239), "既存資材数")
    own = HERE / "assets.sha256"
    files = [ROOT / "main_test.go", *(p for p in HERE.iterdir() if p.is_file() and p != own)]
    actual = sorted(digest(p.read_bytes()) + "  " + str(p.relative_to(ROOT)) for p in files)
    check(actual == sorted(own.read_text().splitlines()), "T13資材")
    return dict(prior_manifests=14, prior_entries=count, t13_entries=len(files), t13_sha256=digest(own.read_bytes()))


if __name__ == "__main__":
    print(verify())
