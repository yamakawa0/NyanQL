"""受理済みMCP検査、資材照合、秘密情報検査を読み取り専用で利用する。"""
from pathlib import Path
import sys

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "live"))
import suite as ab

a, b, t05 = ab.a, ab.b, ab.t05
Failure, now, require, same = a.Failure, a.now, a.require, ab.same


def verify():
    require(a.digest(HERE.parent / "live/assets.sha256") ==
            "16255a5cf9cb7457126646728c4038402300aaf0931c2987dddfddc2a528585b", "受理済みT08-A補完・B一覧")
    hashes = ab.verify()
    manifest = HERE / "assets.sha256"
    names = ("common.py", "relay.py", "cases.py", "t08c_live.py", "ddl_trace.py", "observer/main.go", "observer/diagnostics.go", "observer/main_test.go",
             "run_mac.sh", "test_disconnect.py", "test_cut_review.py", "test_ddl_trace.py", "test_observation.py", "offline_peer.py", "first.sql", "second.sql", "health.js", "multi.js",
             "health.sql", "shared.js")
    root = HERE.parents[2]
    paths = [HERE / n for n in names] + [root / "stage04_t08_disconnect_test.go", HERE.parent / "live/assets.sha256"]
    actual = sorted((a.digest(p), str(p.relative_to(root))) for p in paths)
    listed = sorted(tuple(v.split("  ", 1)) for v in manifest.read_text().splitlines())
    require(actual == listed, "T08-C資材SHA-256")
    return dict(hashes, t08_c_manifest=a.digest(manifest))
