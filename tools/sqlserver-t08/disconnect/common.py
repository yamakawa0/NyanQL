"""受理済みMCP検査、資材照合、秘密情報検査を読み取り専用で利用する。"""
from pathlib import Path
import sys

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "live"))
import suite as ab

a, b, t05 = ab.a, ab.b, ab.t05
Failure, now, require, same = a.Failure, a.now, a.require, ab.same


LIVE_HISTORY = {
    "t08-c-live-v1f3739y": "4df18a6b779ce3a80cc75e57e4712fd77b6f55bc79b2c785bd399ecf97cdb0c2",
    "t08-c-live-x_2_mtoq": "724a304e9e92d717e46390cc5f5cc9d1ea82f30daa2642a790d60458b96a0e33",
    "t08-c-live-7jeev1y_": "b82beb1a2bbd51bb2f01461bbac547cc9e970707f549e5fe35122eb1508ecae6",
}


def verify_history(root):
    entries = {p.name: p for p in root.iterdir() if p.name.startswith("t08-c-live-")}
    require(entries.keys() == LIVE_HISTORY.keys(), "実DB試験の既存記録件数・保存先")
    for name, expected in LIVE_HISTORY.items():
        directory = entries[name]
        path = directory / "result.json"
        require(not directory.is_symlink() and directory.is_dir() and not path.is_symlink()
                and path.is_file() and path.stat().st_nlink == 1 and a.digest(path) == expected, "実DB試験の既存原本")


def verify():
    require(a.digest(HERE.parent / "live/assets.sha256") ==
            "16255a5cf9cb7457126646728c4038402300aaf0931c2987dddfddc2a528585b", "受理済みT08-A補完・B一覧")
    hashes = ab.verify()
    manifest = HERE / "assets.sha256"
    names = ("common.py", "early.py", "tx_guard.js", "test_write_guard.py", "relay.py", "cases.py", "t08c_live.py", "ddl_trace.py", "observer/main.go", "observer/diagnostics.go", "observer/main_test.go",
             "run_mac.sh", "test_disconnect.py", "test_cut_review.py", "test_ddl_trace.py", "test_observation.py", "offline_peer.py", "first.sql", "second.sql", "health.js", "multi.js",
             "health.sql", "shared.js")
    root = HERE.parents[2]
    paths = [HERE / n for n in names] + [root / "stage04_t08_disconnect_test.go", HERE.parent / "live/assets.sha256"]
    actual = sorted((a.digest(p), str(p.relative_to(root))) for p in paths)
    listed = sorted(tuple(v.split("  ", 1)) for v in manifest.read_text().splitlines())
    require(actual == listed, "T08-C資材SHA-256")
    return dict(hashes, t08_c_manifest=a.digest(manifest))
