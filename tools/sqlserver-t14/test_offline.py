"""開発Mac上のオフライン対照。ネイティブビルド、製品実行、DB接続は含まない。"""

import contextlib
import copy
import io
import json
import os
import stat
import struct
import subprocess
import tempfile
import unittest
import warnings
import zipfile
from pathlib import Path
from unittest.mock import patch

import build as b
import check_tree

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]


def sample_image(target):
    buf = bytearray(160)
    if target == "windows":
        buf[:2] = b"MZ"
        struct.pack_into("<I", buf, 60, 80)
        buf[80:84] = b"PE\0\0"
        struct.pack_into("<H", buf, 84, 0x8664)
        struct.pack_into("<H", buf, 104, 0x20B)
    else:
        buf[:6] = b"\x7fELF\x02\x01"
        struct.pack_into("<H", buf, 18, 62)
    return bytes(buf)


class Offline(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.assets = b.blobs(REPO, b.ASSETS)
        cls.inputs = b.blobs(REPO, b.SOURCES)
        cls.sums = {tuple(row.split()) for row in cls.inputs["go.sum"].decode().splitlines()}

    def test_workflows(self):
        def read(path):
            code = 'require "yaml"; require "json"; puts JSON.generate(YAML.load_file(ARGV[0]))'
            return json.loads(b.output(["ruby", "-e", code, str(path)], REPO))
        w = read(HERE / "build.yml.template")
        self.assertEqual(set(w), {"name", "on", "permissions", "jobs"})
        branch = "test/sqlserver-t14-efb9386"
        self.assertEqual(w["on"], {"push": {"branches": [branch]}})
        self.assertEqual(w["permissions"], {"contents": "read"})
        self.assertEqual(list(w["jobs"]), ["build"])
        job = w["jobs"]["build"]
        self.assertEqual(job["if"], "github.repository == 'yamakawa0/NyanQL' && "
                         "github.event_name == 'push' && github.ref == 'refs/heads/" + branch +
                         "' && !github.event.deleted")
        self.assertEqual(job["runs-on"], "${{ matrix.runner }}")
        self.assertEqual([(row["target"], row["runner"]) for row in job["strategy"]["matrix"]["include"]],
                         [("windows", "windows-2025"), ("linux", "ubuntu-24.04")])
        release_path = REPO / ".github/workflows/release.yml"
        self.assertEqual(list(release_path.parent.iterdir()), [release_path])
        self.assertEqual(release_path.read_bytes(), b.blobs(REPO, [".github/workflows/release.yml"])
                         [".github/workflows/release.yml"])
        # YAML 1.1では既存releaseの引用符なしonがtrueに変換される。
        release = read(release_path)
        self.assertEqual(release.get("on", release.get("true")), {"push": {"tags": ["v*.*.*"]}})
        steps = job["steps"]
        self.assertEqual(len(steps), 5)
        self.assertEqual(steps[0]["with"]["ref"], "${{ github.sha }}")
        self.assertEqual(steps[1]["with"]["ref"], b.PRODUCT)
        self.assertTrue(all(step["with"]["persist-credentials"] is False for step in steps[:2]))
        self.assertEqual(steps[2]["with"], {"go-version": "1.27.4", "cache": False})
        self.assertEqual([s["uses"] for s in steps if "uses" in s], [
            "actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd",
            "actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd",
            "actions/setup-go@924ae3a1cded613372ab5595356fb5720e22ba16",
            "actions/upload-artifact@b7c566a772e6b6bfb58ed0dc250532a479d7789f"])
        self.assertEqual(steps[3]["run"], "${{ matrix.python }} -B plan/tools/sqlserver-t14/build.py")
        self.assertEqual(steps[4]["with"]["path"].splitlines(), [
            "delivery/NyanQL_${{ matrix.target }}-amd64.zip", "delivery/manifest.json", "delivery/build.json"])
        self.assertEqual(steps[4]["with"]["retention-days"], 1)
        self.assertEqual(steps[4]["with"]["if-no-files-found"], "error")
        self.assertFalse(any("if" in s or "continue-on-error" in s for s in steps))
        self.assertNotIn("secrets.", (HERE / "build.yml.template").read_text())

    def test_sha_and_environment(self):
        b.fixed_sha(b.output(["git", "rev-parse", "efb9386^{commit}"], REPO))
        with self.assertRaisesRegex(ValueError, "product SHA"):
            b.fixed_sha(b.output(["git", "rev-parse", "667e1cb^{commit}"], REPO))
        for target, triple in (("linux", "x86_64-linux-gnu"), ("windows", "x86_64-w64-mingw32")):
            env = dict(GOOS=target, GOHOSTOS=target, GOHOSTARCH="amd64", GOARCH="amd64",
                       CGO_ENABLED="1", GOVERSION="go1.27.4", GOWORK="off", GOTOOLCHAIN="local",
                       GOFLAGS="-mod=readonly")
            b.check_env(env, target)
            b.check_target(triple, target)
            with self.assertRaisesRegex(ValueError, "compiler target"):
                b.check_target("aarch64-linux-gnu", target)
            for key, wrong in (("GOVERSION", "go1.27.3"), ("CGO_ENABLED", "0"), ("GOARCH", "arm64")):
                with self.assertRaisesRegex(ValueError, key):
                    b.check_env({**env, key: wrong}, target)

    def test_image_and_build_info(self):
        for target in ("windows", "linux"):
            data = sample_image(target)
            b.check_image(data, target)
            bad = bytearray(data)
            struct.pack_into("<H", bad, 84 if target == "windows" else 18, 0xAA64)
            with self.assertRaisesRegex(ValueError, "Machine"):
                b.check_image(bad, target)
            if target == "windows":
                struct.pack_into("<H", bad, 84, 0x8664)
                struct.pack_into("<H", bad, 104, 0x10B)
                with self.assertRaisesRegex(ValueError, "PE32"):
                    b.check_image(bad, target)
            deps = {**b.DEPS, "github.com/duckdb/duckdb-go-bindings/" + target + "-amd64": "v0.1.23"}
            info = {"GoVersion": "go1.27.4", "Path": "command-line-arguments",
                    "Deps": [dict(Path=p, Version=v, Sum=s) for p, v, s in self.sums if deps.get(p) == v],
                    "Settings": [dict(Key=k, Value=v) for k, v in [
                        ("-buildmode", "exe"), ("-ldflags", "-X main.buildVersion=sqlserver-test-efb9386"),
                        ("GOARCH", "amd64"), ("GOOS", target), ("CGO_ENABLED", "1")]]}
            info["Settings"].append({"Key": "CGO_CFLAGS"})  # 空の設定値はJSONで省略される。
            b.check_info(info, target, self.sums)
            for key, wrong in (("-ldflags", "-X main.buildVersion=other"), ("CGO_ENABLED", "0")):
                invalid = copy.deepcopy(info)
                next(s for s in invalid["Settings"] if s["Key"] == key)["Value"] = wrong
                with self.assertRaisesRegex(ValueError, "binary " + key):
                    b.check_info(invalid, target, self.sums)
            with self.assertRaisesRegex(ValueError, "dependency"):
                b.check_info({**info, "Deps": info["Deps"][1:]}, target, self.sums)
            with self.assertRaisesRegex(ValueError, "dependency"):
                b.check_info(info, target, set())

    def test_package_and_transfer(self):
        for target in ("windows", "linux"):
            data = sample_image(target)
            entries = b.package_entries(self.assets, data, target)
            with tempfile.TemporaryDirectory() as tmp:
                base = Path(tmp)
                archive = base / "candidate.zip"

                def write(items):
                    with zipfile.ZipFile(archive, "w") as z:
                        for member, content in items:
                            z.writestr(member, content)
                write(entries)
                hashes = b.verify_zip(archive, entries)
                self.assertEqual(len(hashes), 36)
                destination = base / "extracted"
                subprocess.run(["unzip", "-qq", str(archive), "-d", str(destination)], check=True)
                manifest = {"target": target, "files": hashes,
                            "directories": [i.filename for i, _ in entries if i.is_dir()]}
                check_tree.check(manifest, destination)
                if target == "linux":
                    exe = destination / "release_package/NyanQL"
                    exe.chmod(0o644)
                    with self.assertRaisesRegex(ValueError, "executable permission"):
                        check_tree.check(manifest, destination)
                (destination / ".unexpected").touch()
                with self.assertRaisesRegex(ValueError, "extracted files"):
                    check_tree.check(manifest, destination)
                last = entries[-1]
                readme = next((i, d) for i, d in entries if i.filename.endswith("/README.md"))
                altered = [(i, d.replace(b"\n", b"\r\n") if i == readme[0] else d) for i, d in entries]
                executable = next(i for i, _ in entries if i.filename.endswith(("/NyanQL", "/NyanQL.exe")))
                bad_mode = copy.copy(executable)
                bad_mode.external_attr = (stat.S_IFREG | 0o644) << 16
                modes = [(bad_mode if i == executable else i, d) for i, d in entries]
                for changed, error in [
                    (entries[:-1], "ZIP inventory"), (entries[1:], "ZIP inventory"),
                    (entries + [(b.member(".hidden", stat.S_IFREG | 0o644), b"fixture")], "ZIP inventory"),
                    (entries + [(b.member("empty/", stat.S_IFDIR | 0o755), b"")], "ZIP inventory"),
                    (entries + [last], "ZIP inventory"), (altered, "ZIP content"), (modes, "ZIP mode"),
                ]:
                    with warnings.catch_warnings():
                        warnings.simplefilter("ignore", UserWarning)
                        write(changed)
                    with self.assertRaisesRegex(ValueError, error):
                        b.verify_zip(archive, entries)

    def test_runner_pipeline(self):
        # OS、コンパイラとGo照会は模擬。Git blob読取り・子プロセス終了・梱包・ハッシュは実処理。
        for target, status in (("windows", 0), ("linux", 0), ("linux", 23)):
            with self.subTest(target=target, status=status), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / "product").mkdir()
                (root / "plan").mkdir()
                dev = "667e1cb63c3d17aebd0074b691671328d276d805"
                deps = {**b.DEPS, "github.com/duckdb/duckdb-go-bindings/" + target + "-amd64": "v0.1.23"}
                data = sample_image(target)
                (root / "fixture.bin").write_bytes(data)
                stub = root / "go"
                stub.write_text('#!/bin/sh\n[ "$1" = build ] && [ "$GOPROXY" = off ] || exit 24\n'
                                + ('exit 23\n' if status else 'cp "$(dirname "$0")/fixture.bin" "$5"\n'))
                stub.chmod(0o700)
                env = dict(PATH=tmp + os.pathsep + os.environ["PATH"], RUNNER_TEMP=tmp,
                           GITHUB_SHA=dev,
                           GITHUB_RUN_ID="1", GITHUB_RUN_ATTEMPT="1", ImageOS="fixture", ImageVersion="1",
                           CGO_ENABLED="1", GOOS=target, CC="gcc", CXX="g++", GIN_MODE="release",
                           PRIVATE_TEST_CANARY="t14-offline-synthetic-canary")
                calls = []
                def probe(args, cwd, env=None):
                    calls.append((args, env.get("GOPROXY") if env else None))
                    if args[0] == "git":
                        return dev if cwd.name == "plan" else b.PRODUCT
                    if env is not None:
                        self.assertNotIn("PRIVATE_TEST_CANARY", env)
                    if args[:2] == ["go", "list"]:
                        return "\n".join(" ".join(row) for row in deps.items())
                    if args[:2] == ["go", "env"]:
                        return json.dumps(dict(GOOS=target, GOHOSTOS=target, GOARCH="amd64", GOHOSTARCH="amd64",
                                               GOVERSION=b.GO, GOTOOLCHAIN="local", CGO_ENABLED="1", GOWORK="off",
                                               GOFLAGS="-mod=readonly", CC="gcc", CXX="g++"))
                    if args[1] == "-dumpmachine":
                        return "x86_64-w64-mingw32" if target == "windows" else "x86_64-linux-gnu"
                    if args[:3] == ["go", "version", "-m"]:
                        return json.dumps({"GoVersion": b.GO, "Path": "command-line-arguments",
                                           "Settings": [dict(Key=k, Value=v) for k, v in [
                                               ("-buildmode", "exe"), ("-ldflags", b.LDFLAGS), ("GOARCH", "amd64"),
                                               ("GOOS", target), ("CGO_ENABLED", "1")]],
                                           "Deps": [dict(Path=p, Version=v, Sum=h) for p, v, h in self.sums
                                                    if deps.get(p) == v]})
                    if args[1] == "-p":
                        return "DLL Name: fixture.dll"
                    if args[1] == "-lW":
                        return "[Requesting program interpreter: /fixture/ld]"
                    if args[1] == "-dW":
                        return "(NEEDED) Shared library: [fixture.so]"
                    if args[1] == "-VW":
                        return "Version needs section '.gnu.version_r'\nName: GLIBC_2.34\nName: GLIBCXX_3.4.29"
                    return "fixture"
                real_blobs = b.blobs
                with (contextlib.chdir(root), contextlib.redirect_stdout(io.StringIO()),
                      patch.dict(os.environ, env), patch.object(b, "output", side_effect=probe),
                      patch.object(b, "blobs", side_effect=lambda repo, paths: real_blobs(REPO, paths)),
                      patch.object(b.platform, "system", return_value=target),
                      patch.object(b.platform, "machine", return_value="amd64")):
                    if status:
                        with self.assertRaises(subprocess.CalledProcessError) as cm:
                            b.main()
                        self.assertEqual(cm.exception.returncode, 23)
                        self.assertFalse((root / "delivery").exists())
                        self.assertFalse(any(args[:3] == ["go", "version", "-m"] for args, _ in calls))
                        continue
                    b.main()
                out = root / "delivery"
                manifest = json.loads((out / "manifest.json").read_bytes())
                binary_zip = out / manifest["zip"]
                self.assertEqual(sorted(x.name for x in out.iterdir()), sorted([binary_zip.name, "manifest.json", "build.json"]))
                self.assertEqual(b.sha(binary_zip.read_bytes()), manifest["zip_sha256"])
                self.assertEqual(b.sha(data), manifest["binary_sha256"])
                self.assertEqual(manifest["files"], b.verify_zip(binary_zip, b.package_entries(self.assets, data, target)))
                self.assertEqual(len(manifest["files"]), 36)
                destination = root / "received"
                subprocess.run(["unzip", "-qq", str(binary_zip), "-d", str(destination)], check=True)
                check_tree.check(manifest, destination)
                record = json.loads((out / "build.json").read_bytes())
                self.assertEqual((record["product"], record["plan"], record["build_proxy"]), (b.PRODUCT, dev, "off"))
                self.assertTrue(record["imports"].get("dll") or record["imports"].get("needed"))
                if target == "linux":
                    self.assertEqual(record["imports"]["required_versions"], ["GLIBCXX_3.4.29", "GLIBC_2.34"])
                released = [out / "manifest.json", out / "build.json", *destination.rglob("*")]
                self.assertFalse(any(env["PRIVATE_TEST_CANARY"].encode() in p.read_bytes() for p in released if p.is_file()))
                phases = [(args[:2], proxy) for args, proxy in calls if args[:2] in (
                    ["go", "list"], ["go", "mod"], ["go", "version"]) and len(args) > 2]
                self.assertEqual(phases, [(["go", "list"], "https://proxy.golang.org"),
                                          (["go", "mod"], "https://proxy.golang.org"),
                                          (["go", "version"], "off")])


if __name__ == "__main__":
    unittest.main(verbosity=2)
