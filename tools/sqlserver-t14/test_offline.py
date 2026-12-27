"""開発Mac上のオフライン対照。ネイティブビルド、製品実行、DB接続は含まない。"""

import contextlib
import copy
import io
import json
import os
import shutil
import stat
import struct
import sys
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


def write_zip(archive, entries):
    with zipfile.ZipFile(archive, "w") as z:
        for member, content in entries:
            z.writestr(member, content)


def archive_fixture(base, assets, target):
    data = sample_image(target)
    entries = b.package_entries(assets, data, target)
    archive = base / f"NyanQL_{target}-amd64.zip"
    write_zip(archive, entries)
    manifest = {"target": target, "product": b.PRODUCT, "version": b.VERSION,
                "zip": archive.name, "zip_sha256": b.sha(archive.read_bytes()),
                "binary_sha256": b.sha(data), "files": b.verify_zip(archive, entries),
                "directories": [item.filename for item, _ in entries if item.is_dir()]}
    return manifest


def extracted_fixture(base, assets, target):
    manifest = archive_fixture(base, assets, target)
    root = base / "extracted"
    subprocess.run(["unzip", "-qq", str(base / manifest["zip"]), "-d", str(root)], check=True)
    return root, manifest


def invalid_hash_records(manifest, name):
    correct = manifest["binary_sha256"]
    invalid = [None, 123, True, False, [], [correct], [correct, correct], {"hash": correct},
               "", "a" * 63, "b" * 65, "x" * 64, correct + "\n", "0" * 64]
    for field in ("binary_sha256", name):
        for value in invalid:
            m = copy.deepcopy(manifest)
            holder = m if field == "binary_sha256" else m["files"]
            holder[field] = value
            yield field, repr(value), m
        m = copy.deepcopy(manifest)
        holder = m if field == "binary_sha256" else m["files"]
        del holder[field]
        yield field, "missing", m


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
            for key, wrong in (("GOVERSION", "go1.27.3"), ("CGO_ENABLED", "0"), ("GOARCH", "arm64"), ("GOOS", "darwin")):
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

                write_zip(archive, entries)
                hashes = b.verify_zip(archive, entries)
                self.assertEqual(len(hashes), 36)
                destination = base / "extracted"
                subprocess.run(["unzip", "-qq", str(archive), "-d", str(destination)], check=True)
                manifest = {"target": target, "files": hashes, "binary_sha256": b.sha(data),
                            "directories": [i.filename for i, _ in entries if i.is_dir()]}
                check_tree.check(manifest, destination)
                if target == "linux":
                    exe = destination / "release_package/NyanQL"
                    exe.chmod(0o644)
                    with self.assertRaisesRegex(ValueError, "extracted mode"):
                        check_tree.check(manifest, destination)
                    exe.chmod(0o700)
                (destination / ".unexpected").touch(mode=0o600)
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
                        write_zip(archive, changed)
                    with self.assertRaisesRegex(ValueError, error):
                        b.verify_zip(archive, entries)

    def test_extracted_modes(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, manifest = extracted_fixture(Path(tmp), self.assets, "linux")
            pkg = root / "release_package"
            original_lstat = Path.lstat
            for path, changes in [
                (pkg, [0o750]), (pkg / "sql", [0o500, 0o755, 0o777, 0o1700]),
                (pkg / "NyanQL", [0o600, 0o710, 0o755, 0o777, 0o4700, 0o2700]),
                (pkg / "config.json", [0o400, 0o644, 0o700, 0o666, 0o1600]),
            ]:
                original = stat.S_IMODE(path.lstat().st_mode)
                for mode in changes:
                    with self.subTest(name=path.name, mode=oct(mode)):
                        path.chmod(mode)
                        observed = stat.S_IMODE(path.lstat().st_mode)
                        if observed == mode:
                            with self.assertRaisesRegex(ValueError, "extracted mode"):
                                check_tree.check(manifest, root)
                            self.assertEqual(stat.S_IMODE(path.lstat().st_mode), mode)
                        else:
                            # 一部の一時FSはchmod時に特殊ビットを落とす。同じlstat検査に模擬値を渡す。
                            self.assertEqual(mode & ~0o7000, observed)
                            def lstat_with_bits(candidate):
                                result = original_lstat(candidate)
                                if candidate != path:
                                    return result
                                return os.stat_result((stat.S_IFMT(result.st_mode) | mode, *result[1:]))
                            with patch.object(Path, "lstat", lstat_with_bits), self.assertRaisesRegex(
                                    ValueError, "extracted mode"):
                                check_tree.check(manifest, root)
                        path.chmod(original)
            with patch.object(os, "access", return_value=False), self.assertRaisesRegex(
                    ValueError, "executable permission"):
                check_tree.check(manifest, root)
            for target in [pkg / "config.json", pkg / "sql"]:
                saved = Path(tmp) / target.name
                target.rename(saved)
                target.symlink_to(saved, target_is_directory=saved.is_dir())
                with self.assertRaisesRegex(ValueError, "unexpected file type"):
                    check_tree.check(manifest, root)
                target.unlink()
                saved.rename(target)
            check_tree.check(manifest, root)

        with tempfile.TemporaryDirectory() as tmp:
            root, manifest = extracted_fixture(Path(tmp), self.assets, "windows")
            pkg = root / "release_package"
            (pkg / "NyanQL.exe").chmod(0o600)
            (pkg / "sql").chmod(0o755)
            (pkg / "config.json").chmod(0o644)
            check_tree.check(manifest, root)

    def test_binary_digest(self):
        for target in ("windows", "linux"):
            with tempfile.TemporaryDirectory() as tmp:
                root, manifest = extracted_fixture(Path(tmp), self.assets, target)
                linux, windows = "release_package/NyanQL", "release_package/NyanQL.exe"
                name, other = (windows, linux) if target == "windows" else (linux, windows)
                correct = manifest["binary_sha256"]
                for field, value, m in invalid_hash_records(manifest, name):
                    with self.subTest(target=target, field=field, value=value), self.assertRaisesRegex(
                            ValueError, "SHA-256|binary path"):
                        check_tree.check(m, root)
                # 大文字の十六進は同じ値。別OS名への一貫したリネームも受理しない。
                check_tree.check({**manifest, "binary_sha256": correct.upper()}, root)
                renamed = copy.deepcopy(manifest)
                renamed["files"][other] = renamed["files"].pop(name)
                (root / name).rename(root / other)
                with self.assertRaisesRegex(ValueError, "manifest binary path"):
                    check_tree.check(renamed, root)
                (root / other).rename(root / name)

                (root / name).write_bytes(b"changed fixture")
                with self.assertRaisesRegex(ValueError, "extracted binary SHA-256"):
                    check_tree.check(manifest, root)
                manifest["files"][name] = b.sha(b"changed fixture")
                with self.assertRaisesRegex(ValueError, "manifest binary SHA-256"):
                    check_tree.check(manifest, root)

    @unittest.skipUnless(shutil.which("powershell.exe"), "Windows PowerShell 5.1未検証")
    def test_powershell51_receiver(self):
        ps = ["powershell.exe", "-NoProfile", "-NonInteractive"]
        version = subprocess.check_output(ps + ["-Command", "$PSVersionTable.PSVersion.ToString(2)"], text=True)
        if version.strip() != "5.1":
            self.skipTest("Windows PowerShell 5.1未検証")
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            manifest = archive_fixture(base, self.assets, "windows")
            path = base / "manifest.json"
            def receive(m, error=None, approved=None):
                b.write_json(path, m)
                with tempfile.TemporaryDirectory(dir=base) as work:
                    args = ps + ["-File", str(HERE / "receive.ps1"), "-ManifestSHA256",
                                 approved or b.sha(path.read_bytes()), "-Destination", str(Path(work) / "received")]
                    result = subprocess.run(args, cwd=base, capture_output=True, text=True, errors="replace")
                    if error is None:
                        self.assertEqual(result.returncode, 0, result.stderr)
                        self.assertIn("36 files / 11 directories OK", result.stdout)
                    else:
                        self.assertNotEqual(result.returncode, 0)
                        self.assertIn(error, result.stderr)
            name = "release_package/NyanQL.exe"
            receive(manifest)
            receive(manifest, "Manifest SHA-256", approved="0" * 64)
            receive({**manifest, "zip_sha256": "0" * 64}, "ZIP SHA-256")
            for field, value, m in invalid_hash_records(manifest, name):
                error = "Manifest binary path" if field == name and value == "missing" else "SHA-256"
                with self.subTest(field=field, value=value):
                    receive(m, error)
            renamed = copy.deepcopy(manifest)
            renamed["files"]["release_package/NyanQL"] = renamed["files"].pop(name)
            receive(renamed, "Manifest binary path")
            archive = base / manifest["zip"]
            write_zip(archive, b.package_entries(self.assets, b"changed fixture", "windows"))
            manifest["zip_sha256"] = b.sha(archive.read_bytes())
            receive(manifest, "Extracted binary SHA-256")
            manifest["files"][name] = b.sha(b"changed fixture")
            receive(manifest, "Manifest binary SHA-256")

    def test_approval_and_internal_checks(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            root, manifest = extracted_fixture(base, self.assets, "linux")
            path = base / "manifest.json"
            b.write_json(path, manifest)
            b.write_json(base / "build.json", {"fixture": True})
            names = ["manifest.json", "build.json", manifest["zip"]]
            approved = "".join(f"{b.sha((base / n).read_bytes())}  {n}\n" for n in names)
            def check_approved(lines):
                return subprocess.run(["shasum", "-a", "256", "-c", "-"], cwd=base, input=lines,
                                      text=True, capture_output=True)
            def receive(lines):
                args = ["sh", "-c", 'shasum -a 256 -c - && exec "$@"', "receive",
                        sys.executable, "-B", str(HERE / "check_tree.py"), str(path), str(root)]
                return subprocess.run(args, cwd=base, input=lines, text=True, capture_output=True)
            normal = receive(approved)
            self.assertEqual(normal.returncode, 0, normal.stderr)
            self.assertIn("36 files / 11 directories OK", normal.stdout)
            for n in names:
                file = base / n
                original = file.read_bytes()
                file.write_bytes(original + b" ")
                result = receive(approved)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(n + ": FAILED", result.stdout)
                self.assertNotIn("36 files", result.stdout)
                self.assertNotIn("Traceback", result.stderr)
                file.write_bytes(original)
            self.assertNotEqual(check_approved("0" * 64 + "  " + manifest["zip"] + "\n").returncode, 0)
            manifest["binary_sha256"] = "0" * 64
            b.write_json(path, manifest)
            self.assertNotEqual(check_approved(approved).returncode, 0)
            # 別途ハッシュを固定した合成manifestを使い、外側を通した状態で内部判定を確認。
            fixture_approval = f"{b.sha(path.read_bytes())}  manifest.json\n" + approved.split("\n", 1)[1]
            self.assertEqual(check_approved(fixture_approval).returncode, 0)
            result = receive(fixture_approval)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("manifest binary SHA-256", result.stderr)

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
                    # 梱包段階だけで本体が変わると、ZIP内の36件は自己整合しても受渡し不可。
                    package = b.package_entries
                    with patch.object(b, "package_entries", side_effect=lambda assets, data, target:
                                      package(assets, data + b"changed", target)):
                        with self.assertRaisesRegex(ValueError, "built binary / ZIP SHA-256"):
                            b.main()
                    self.assertFalse((root / "delivery").exists())
                    calls.clear()
                    b.main()
                out = root / "delivery"
                manifest = json.loads((out / "manifest.json").read_bytes())
                binary_zip = out / manifest["zip"]
                self.assertEqual(sorted(x.name for x in out.iterdir()), sorted([binary_zip.name, "manifest.json", "build.json"]))
                expected_zip = {
                    "windows": (77999, "6f7bdcda5e847761a5a6dfa3cb5a4f2eeddf0e81ace4cbd052185fb7708e693e"),
                    "linux": (77985, "10c9fb9b008dcdc1eb5e70205989a1418c658a563f052aef9ff852569019504f")}
                self.assertEqual((binary_zip.stat().st_size, manifest["zip_sha256"]), expected_zip[target])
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
