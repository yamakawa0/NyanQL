"""T14の固定製品をネイティブランナーでビルドし、受渡し用の3ファイルを出力する。"""

import hashlib
import json
import os
import platform
import re
import shutil
import stat
import struct
import subprocess
import tempfile
import zipfile
from datetime import datetime, timezone
from pathlib import Path, PurePosixPath

PRODUCT = "efb9386a678aeb4180381e5455aa9d9f6e10e0a8"
VERSION = "sqlserver-test-efb9386"
GO = "go1.27.4"
LDFLAGS = "-X main.buildVersion=" + VERSION
ASSETS = ["README.md", "LICENSE.md", "SQLSERVER-LICENSES.txt", "config.json",
          "api.json", "stamps.db", "javascript", "logs", "sql", "ssl"]
SOURCES = ["go.mod", "go.sum", "main.go", "internal"]
DEPS = {"github.com/microsoft/go-mssqldb": "v1.12.0",
        "github.com/mattn/go-sqlite3": "v1.14.29",
        "github.com/duckdb/duckdb-go/v2": "v2.5.2",
        "github.com/go-sql-driver/mysql": "v1.8.1", "github.com/lib/pq": "v1.10.9"}


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def output(args, cwd, env=None):
    return subprocess.check_output(args, cwd=cwd, env=env, text=True,
                                   encoding="utf-8", errors="replace").strip()


def sha(data):
    return hashlib.sha256(data).hexdigest()


def fixed_sha(actual):
    require(actual == PRODUCT, "product SHA")


def blobs(repo, paths):
    # Gitオブジェクトを直接読む。Windowsのチェックアウト時の改行変換を持ち込まない。
    tree = subprocess.check_output(["git", "ls-tree", "-rz", PRODUCT, "--", *paths], cwd=repo)
    files = {}
    for entry in tree.rstrip(b"\0").split(b"\0"):
        header, name = entry.decode("utf-8").split("\t")
        mode, kind, oid = header.split()
        require((mode, kind) == ("100644", "blob"), "unexpected Git mode: " + name)
        files[name] = subprocess.check_output(["git", "cat-file", "blob", oid], cwd=repo)
    return files


def check_env(values, target):
    require(target in ("windows", "linux"), "unsupported GOOS")
    expected = {"GOHOSTOS": target, "GOOS": target, "GOHOSTARCH": "amd64", "GOARCH": "amd64",
                "CGO_ENABLED": "1", "GOVERSION": GO, "GOTOOLCHAIN": "local",
                "GOWORK": "off", "GOFLAGS": "-mod=readonly"}
    for key, value in expected.items():
        require(values[key] == value, key)


def check_target(triple, target):
    pattern = r"x86_64-w64-mingw32" if target == "windows" else r"x86_64-(?:pc-)?linux-gnu"
    require(re.fullmatch(pattern, triple), "compiler target")


def check_dependencies(versions, target):
    required = {**DEPS, "github.com/duckdb/duckdb-go-bindings/" + target + "-amd64": "v0.1.23"}
    for path, version in required.items():
        require(versions.get(path) == version, "dependency: " + path)


def check_info(info, target, sums):
    require(info["GoVersion"] == GO and info["Path"] == "command-line-arguments", "Go build info")
    settings = {x["Key"]: x.get("Value", "") for x in info["Settings"]}
    for key, value in {"-buildmode": "exe", "-ldflags": LDFLAGS, "GOARCH": "amd64",
                       "GOOS": target, "CGO_ENABLED": "1"}.items():
        require(settings.get(key) == value, "binary " + key)
    versions = {}
    for dep in info["Deps"]:
        if dep["Path"] == "NyanQL" and dep["Version"] == "(devel)" and "Replace" not in dep:
            continue
        path, version = dep["Path"], dep["Version"]
        require("Replace" not in dep and (path, version, dep.get("Sum")) in sums,
                "binary dependency: " + path)
        versions[path] = version
    check_dependencies(versions, target)


def check_image(data, target):
    if target == "windows":
        require(data[:2] == b"MZ" and len(data) >= 64, "DOS header")
        pe = struct.unpack_from("<I", data, 60)[0]
        require(64 <= pe <= len(data) - 26 and data[pe:pe + 4] == b"PE\0\0", "PE signature")
        require(struct.unpack_from("<H", data, pe + 4)[0] == 0x8664, "PE Machine")
        require(struct.unpack_from("<H", data, pe + 24)[0] == 0x20B, "PE32+")
    else:
        require(len(data) >= 64 and data[:6] == b"\x7fELF\x02\x01", "ELF64 little endian")
        require(struct.unpack_from("<H", data, 18)[0] == 62, "ELF Machine")


def member(name, mode):
    item = zipfile.ZipInfo("release_package/" + name)
    item.create_system = 3
    item.external_attr = mode << 16
    if stat.S_ISDIR(mode):
        item.external_attr |= 0x10
    item.compress_type = zipfile.ZIP_DEFLATED
    return item


def directories(files):
    return sorted({"" if p == PurePosixPath(".") else p.as_posix() + "/"
                   for name in files for p in PurePosixPath(name).parents})


def package_entries(assets, binary, target):
    require(len(assets) == 35, "asset count")
    files = dict(assets)
    executable = "NyanQL.exe" if target == "windows" else "NyanQL"
    files[executable] = binary
    dirs = directories(files)
    require(len(dirs) == 11, "directory count")
    entries = [(member(name, stat.S_IFDIR | 0o700), b"") for name in dirs]
    for name, data in sorted(files.items()):
        mode = 0o700 if name == executable else 0o600
        entries.append((member(name, stat.S_IFREG | mode), data))
    return entries


def verify_zip(path, entries):
    expected = {item.filename: (item.external_attr, sha(data)) for item, data in entries}
    readback = {}
    with zipfile.ZipFile(path) as archive:
        require(sorted(archive.namelist()) == sorted(expected), "ZIP inventory")
        for item in archive.infolist():
            mode, digest = expected[item.filename]
            require(item.create_system == 3 and item.external_attr == mode, "ZIP mode: " + item.filename)
            actual = sha(archive.read(item))
            require(actual == digest, "ZIP content: " + item.filename)
            if not item.is_dir():
                readback[item.filename] = actual
    return readback


def native_imports(binary, target, env):
    cwd = binary.parent
    if target == "windows":
        # 同じコンパイラ系列のobjdumpを使用する。
        inspector = output([env["CC"], "-print-prog-name=objdump"], cwd, env)
        pe = output([inspector, "-p", binary.name], cwd, env)
        dlls = sorted(set(re.findall(r"DLL Name:\s*(\S+)", pe)))
        require(dlls, "PE imports")
        return {"format": "PE32+ AMD64", "dll": dlls}
    segments = output(["readelf", "-lW", binary.name], cwd, env)
    dynamic = output(["readelf", "-dW", binary.name], cwd, env)
    versions = output(["readelf", "-VW", binary.name], cwd, env)
    interp = re.findall(r"Requesting program interpreter: ([^\]]+)\]", segments)
    libs = re.findall(r"\(NEEDED\).*?\[([^\]]+)\]", dynamic)
    require(len(interp) == 1 and libs, "ELF dynamic dependencies")
    # readelfのシンボル全件ではなく、依存先の要求版を保存する。
    _, marker, needs = versions.partition("Version needs section")
    require(marker or "No version information found" in versions, "ELF version needs")
    required = sorted(set(re.findall(r"Name:\s+((?:GLIBCXX|GLIBC|CXXABI)_\S+)", needs)))
    return {"format": "ELF64 x86-64", "interpreter": interp[0], "needed": libs,
            "required_versions": required, "version_info": marker + needs if marker else versions}


def build(work, product, target, env, record):
    source = work / "src"
    source.mkdir()
    inputs = blobs(product, SOURCES)
    for name, data in inputs.items():
        path = source / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(data)
    for key in ("GOCACHE", "GOMODCACHE"):
        env[key] = str(work / key.lower())
    env.update(GOPROXY="https://proxy.golang.org", GOSUMDB="sum.golang.org", GOENV="off", LC_ALL="C")
    keys = "GOHOSTOS GOOS GOHOSTARCH GOARCH CGO_ENABLED GOVERSION GOTOOLCHAIN GOWORK GOFLAGS CC CXX"
    values = json.loads(output(["go", "env", "-json", *keys.split()], source, env))
    check_env(values, target)
    require(env["GIN_MODE"] == "release", "GIN_MODE")
    record.update(go_env=values, gin_mode=env["GIN_MODE"], go_version=output(["go", "version"], source, env),
                  inputs={name: sha(data) for name, data in inputs.items()})
    for key in ("CC", "CXX"):
        compiler = values[key]
        triple = output([compiler, "-dumpmachine"], source, env)
        check_target(triple, target)
        record[key] = {"version": output([compiler, "--version"], source, env), "target": triple}
    linker = output([values["CC"], "-print-prog-name=ld"], source, env)
    record["ld"] = output([linker, "--version"], source, env)

    # 対象プラットフォームのimport閉包だけを取得し、go.sumとモジュールキャッシュを検査。
    module_format = "{{with .Module}}{{.Path}} {{.Version}}{{end}}"
    listed = output(["go", "list", "-deps", "-f", module_format, "main.go"], source, env)
    versions = dict(line.split() for line in listed.splitlines() if len(line.split()) == 2)
    check_dependencies(versions, target)
    record["modules"] = versions
    output(["go", "mod", "verify"], source, env)
    env.update(GOPROXY="off", GOSUMDB="off")
    for name in ("go.mod", "go.sum"):
        require((source / name).read_bytes() == inputs[name], "dependency fetch changed " + name)
    binary = work / ("NyanQL.exe" if target == "windows" else "NyanQL")
    command = ["go", "build", "-ldflags", LDFLAGS, "-o", str(binary), "main.go"]
    result = subprocess.run(command, cwd=source, env=env, stdout=subprocess.PIPE,
                            stderr=subprocess.STDOUT, encoding="utf-8", errors="replace")
    print(result.stdout, flush=True)
    result.check_returncode()
    for name, data in inputs.items():
        require((source / name).read_bytes() == data, "build changed " + name)
    record.update(build_output=result.stdout, build_proxy=env["GOPROXY"])
    info = json.loads(output(["go", "version", "-m", "-json", str(binary)], source, env))
    sums = {tuple(line.split()) for line in inputs["go.sum"].decode().splitlines()}
    check_info(info, target, sums)
    record["build_info"] = info
    data = binary.read_bytes()
    check_image(data, target)
    record["imports"] = native_imports(binary, target, env)
    return data


def write_json(path, value):
    path.write_bytes((json.dumps(value, ensure_ascii=False, indent=2) + "\n").encode("utf-8"))


def main():
    root = Path.cwd()
    product = root / "product"
    fixed_sha(output(["git", "rev-parse", "HEAD"], product))
    dev = output(["git", "rev-parse", "HEAD"], root / "plan")
    require(dev == os.environ["GITHUB_SHA"], "plan SHA")
    # Goとツールチェーンに必要な環境だけを子に渡す。Actionsのトークン等は含めない。
    keys = ("PATH HOME USERPROFILE SYSTEMROOT SYSTEMDRIVE WINDIR COMSPEC PATHEXT TMP TEMP TMPDIR "
            "APPDATA LOCALAPPDATA GOROOT GOOS GOARCH CGO_ENABLED GOTOOLCHAIN GOWORK GOFLAGS "
            "GIN_MODE CC CXX LANG LC_ALL").split()
    env = {key: os.environ[key] for key in keys if key in os.environ}
    target = env["GOOS"]
    require(platform.system().lower() == target and platform.machine().lower() in ("x86_64", "amd64"),
            "native runner")
    record = {"product": PRODUCT, "plan": dev, "version": VERSION, "os": platform.platform(),
              "started_utc": datetime.now(timezone.utc).isoformat(),
              "cpu": platform.machine(), "image": os.environ["ImageOS"], "image_version": os.environ["ImageVersion"],
              "run_id": os.environ["GITHUB_RUN_ID"], "run_attempt": os.environ["GITHUB_RUN_ATTEMPT"]}
    with tempfile.TemporaryDirectory(dir=os.environ["RUNNER_TEMP"], ignore_cleanup_errors=True) as tmp:
        work = Path(tmp)
        data = build(work, product, target, env, record)
        entries = package_entries(blobs(product, ASSETS), data, target)
        archive = work / ("NyanQL_" + target + "-amd64.zip")
        with zipfile.ZipFile(archive, "x") as z:
            for item, content in entries:
                z.writestr(item, content)
        hashes = verify_zip(archive, entries)
        executable = "release_package/NyanQL.exe" if target == "windows" else "release_package/NyanQL"
        binary_hash = sha(data)
        require(hashes.get(executable) == binary_hash, "built binary / ZIP SHA-256")
        manifest = {"product": PRODUCT, "plan": dev, "version": VERSION, "target": target,
                    "zip": archive.name, "zip_sha256": sha(archive.read_bytes()),
                    "binary_sha256": binary_hash, "files": hashes,
                    "directories": [i.filename for i, _ in entries if i.is_dir()]}
        out = root / "delivery"
        out.mkdir()  # 本体とZIP読戻しの一致を確認した後に作成する。
        archive = Path(shutil.move(str(archive), out))
        write_json(out / "manifest.json", manifest)
        write_json(out / "build.json", record)
        for file in (archive, out / "manifest.json", out / "build.json"):
            print(sha(file.read_bytes()), file.name)


if __name__ == "__main__":
    main()
