"""レビュー後のMac用。positiveは正常接続のみ、approved-failureは指定水準の1回のみ。"""

import argparse
import fcntl
import getpass
import json
import os
from pathlib import Path
import platform
import secrets
import selectors
import signal
import ssl
import subprocess
import sys
import tempfile
import time
import warnings

import run as a
from b_output import PASSWORD, TOOLS, check_logs, inspect_failed_capture, require, response

ROOT = Path.home() / "NyanQL-stage04-efb9386"
DB = "nyanql_sqlserver_test"
FAILURE_LOGIN = "nyanql_t02_login"
LOGINS = ("nyanql_probe_login", FAILURE_LOGIN)
LEVELS = ("info", "debug")


def verify(root):
    manifest = {name: expected for expected, name in
                (line.split("  ", 1) for line in (a.T01 / "bundle.sha256").read_text().splitlines())}
    for name in ("NyanQL_macos-arm64.zip", a.BINARY):
        require(a.digest(root / name) == manifest[name], "candidate digest")
    for name in ("api.json", "select-one.js", "select-one.sql", "connection-info.js", "connection-info.sql",
                 "encryption.sql"):
        require(a.digest(a.T01 / name) == manifest["fixtures/" + name], "T01 fixture digest")
    return {name: manifest[name] for name in ("NyanQL_macos-arm64.zip", a.BINARY)}


def request(method, number=None, **params):
    obj = {"jsonrpc": "2.0", "method": method, "params": params}
    if number is not None:
        obj["id"] = number
    return obj


def exchange(args, env, work, negative, passwords, db, login, level, row, timeout=55):
    """各要求の応答を待つ間も両パイプを読み、EOF後の余分な出力まで検査する。"""
    markers = [*passwords, db, login, PASSWORD]
    output, errors = bytearray(), bytearray()
    consumed = 0
    deadline = time.monotonic() + timeout
    row.update(forced=False, reaped=False, privacy="unconfirmed")
    with selectors.DefaultSelector() as io, subprocess.Popen(
            args, cwd=work, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as child:
        def collect(stream):
            buffer = errors if stream is child.stderr else output
            chunk = os.read(stream.fileno(), min(16384, a.MAX_STREAM_BYTES + 1 - len(buffer)))
            if not chunk:
                io.unregister(stream)
                return
            buffer.extend(chunk)
            require(len(buffer) <= a.MAX_STREAM_BYTES, "stream size limit")

        def pump():
            ready = io.select(max(0, deadline - time.monotonic()))
            require(ready and time.monotonic() < deadline, "watchdog")
            for key, _ in ready:
                collect(key.fileobj)

        def send(message):
            child.stdin.write(json.dumps(message).encode() + b"\n")
            child.stdin.flush()

        try:
            row["pid"] = child.pid
            for stream in (child.stdout, child.stderr):
                io.register(stream, selectors.EVENT_READ)
            send(a.INIT)
            if not negative:
                for number in (1, 2, 3, 4):
                    if number == 2:
                        send(request("notifications/initialized"))
                        send(request("tools/list", number))
                    if number in (3, 4):
                        send(request("tools/call", number, name=TOOLS[number-3], arguments={}))
                    while output.find(b"\n", consumed) < 0:
                        require(child.stdout in io.get_map(), "missing response")
                        require(len(output) - consumed < a.MAX_EMBEDDED_BYTES, "MCP frame")
                        pump()
                    end = output.index(b"\n", consumed) + 1
                    response(bytes(output[consumed:end]), number, [*passwords, PASSWORD], db, login, row)
                    require(end == len(output), "extra response")
                    consumed = end
                require(child.poll() is None, "exit before EOF")
                child.stdin.close()
            while io.get_map():
                pump()
            code = child.wait(timeout=max(0, deadline - time.monotonic()))
            a.inspect_private(bytes(output[consumed:]), markers)
            require(len(output) == consumed, "unexpected stdout")
            check_logs(bytes(errors), level, negative, markers)
            row["privacy"] = "PASS"
            require(code == (1 if negative else 0), "product exit code")
            if negative:
                row.update(classification="authentication", stdout_empty=True, stopped_before_api=True)
            else:
                row["eof_stop"] = True
        finally:
            if child.poll() is None:
                child.kill()
                row["forced"] = True
            row.update(exit_code=child.wait(), reaped=True)
            if row["privacy"] != "PASS":
                try:
                    for stream in (child.stderr, child.stdout):
                        os.set_blocking(stream.fileno(), False)
                        while stream in io.get_map():
                            collect(stream)
                    require(max(len(output), len(errors)) <= a.MAX_STREAM_BYTES, "stream size limit")
                    inspect_failed_capture(bytes(output), bytes(errors), negative, [*passwords, PASSWORD], db, login)
                except (ValueError, TypeError, OSError, a.Failure):
                    row["privacy"] = "inspection failed"


def product(root, work, port, db, login, ca, correct, wrong, case, level, row):
    verify(root)
    cfg = {"DBType": "sqlserver", "DBHost": "127.0.0.1", "DBPort": str(port), "DBName": db, "DBUser": login,
           "DBPasswordEnv": PASSWORD, "DBCAFile": str(ca), "DBTrustServerCertificate": False,
           "MaxOpenConnections": 2, "MaxIdleConnections": 2, "log": {"EnableLogging": False, "Level": level}}
    config = work / "config.json"
    config.write_text(json.dumps(cfg))
    negative = case == "B03"
    args = [str(root / a.BINARY), "--config", str(config), "--api", str(a.T01 / "api.json"), "--mcp-server", "t01"]
    env = {"HOME": str(work), "GIN_MODE": "release", PASSWORD: wrong if negative else correct}
    exchange(args, env, work, negative, [correct, wrong], db, login, level, row)


def sequence(mode, level, special, launch, authorize, rows):
    def trial(case, log_level):
        row = {"case": case, "level": log_level, "started": a.now(), "status": "FAIL"}
        if case == "B03":
            row["approved_attempt"] = 1
        rows.append(row)
        try:
            launch(case, log_level, row)
            row["status"] = "PASS"
            if case == "B01":
                row["B02"] = "PASS" if special else "unconfirmed"
        finally:
            row["ended"] = a.now()

    if mode == "positive":
        require(level is None, "positive levels")
        for log_level in LEVELS:
            trial("B01", log_level)
        return
    require(mode == "approved-failure" and level in LEVELS, "explicit failure mode")
    trial("B01", level)
    require(authorize(), "approval absent")
    trial("B03", level)
    trial("B04", level)


def special_condition(value):
    return any(not (ch.isascii() and ch.isalnum()) for ch in value)


def read_password():
    with warnings.catch_warnings():
        warnings.simplefilter("error", getpass.GetPassWarning)
        value = getpass.getpass("専用ログインの有効なパスワード（非表示） ")
    require(bool(value) and "\x00" not in value, "invalid input")
    return value


def arguments(argv):
    class Parser(argparse.ArgumentParser):
        def error(self, message):
            self.exit(2, "モード・専用ログイン・ログ水準の指定を確認してください。\n")

    class StoreOnce(argparse.Action):
        def __call__(self, parser, namespace, values, option_string=None):
            if getattr(namespace, self.dest) is not None:
                parser.error("duplicate option")
            setattr(namespace, self.dest, values)

    parser = Parser(allow_abbrev=False)
    parser.add_argument("mode", choices=("positive", "approved-failure"))
    parser.add_argument("--login", choices=LOGINS, required=True, action=StoreOnce)
    parser.add_argument("--level", choices=LEVELS, action=StoreOnce)
    opts = parser.parse_args(argv)
    if (opts.mode == "approved-failure") != (opts.level is not None):
        parser.error("level")
    if opts.mode == "approved-failure" and opts.login != FAILURE_LOGIN:
        parser.error("failure login")
    return opts


def save(target, report, passwords):
    # 子の出力・入力値・例外本文は転記しない。短い入力と定型記録が偶然重なる場合も閉じる。
    encoded = json.dumps(report, ensure_ascii=False, indent=2) + "\n"
    complete = True
    try:
        a.inspect_private(encoded, passwords)
    except a.Failure:
        complete = False
        for safe in ('{"status":"FAIL","reason":"report suppressed"}\n', 'null\n', '{}\n'):
            try:
                a.inspect_private(safe, passwords)
            except a.Failure:
                continue
            encoded = safe
            break
        else:
            return False
    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=target.parent, delete=False) as tmp:
        staged = Path(tmp.name)
        try:
            tmp.write(encoded)
            tmp.flush()
            os.replace(staged, target)
        finally:
            staged.unlink(missing_ok=True)
    return complete


def main(argv):
    opts = arguments(argv)
    os.umask(0o077)
    require(sys.stdin.isatty() and sys.stderr.isatty(), "interactive terminal required")
    require((platform.system(), platform.machine()) == ("Darwin", "arm64"), "platform")
    dest = Path(tempfile.mkdtemp(prefix="t02-b-live-", dir=ROOT)) / "result.json"
    print("結果保存先", dest, flush=True)
    report = {"scope": "live", "mode": opts.mode, "product": a.PRODUCT, "started": a.now(), "runs": [],
              "macos": platform.mac_ver()[0], "arch": platform.machine(),
              "runner_sha256": a.digest(Path(__file__)), "checker_sha256": a.digest(a.HERE / "b_output.py")}
    passwords = []
    try:
        with (ROOT / ".t02-b.lock").open("a") as lock, tempfile.TemporaryDirectory(prefix="nyanql-t02-b-") as tmp:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            report["candidate_sha256"] = verify(ROOT)
            ca = Path.home() / ".config/nyanql-probe/ca.pem"
            ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cafile=str(ca))
            correct = read_password()
            wrong = secrets.token_urlsafe(32)
            require(correct != wrong, "synthetic collision")
            passwords = [correct, wrong]

            def launch(case, level, row):
                product(ROOT, Path(tmp), 11433, DB, opts.login, ca, correct, wrong, case, level, row)

            def authorize():
                prompt = f"{opts.login} / {opts.level} のロック条件・残り試行枠・回復手段を管理者が確認し、"
                print(prompt + "誤認証1回を承認済みの場合だけ、次の確認語を入力してください。", flush=True)
                phrase = f"B03 {opts.login} {opts.level} 1"
                return input(phrase + " > ") == phrase

            sequence(opts.mode, opts.level, special_condition(correct), launch, authorize, report["runs"])
            report["status"] = ("incomplete" if any(row.get("B02") == "unconfirmed" for row in report["runs"])
                                else "completed")
    except a.Failure as err:
        report.update(status="FAIL", reason=str(err))
    except KeyboardInterrupt:
        report.update(status="FAIL", reason="interrupted")
    except Exception:
        report.update(status="FAIL", reason="runner or environment")
    report["ended"] = a.now()
    return 0 if save(dest, report, passwords) and report["status"] == "completed" else 1


if __name__ == "__main__":
    def stop(signum, frame):
        raise KeyboardInterrupt
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, stop)
    try:
        sys.exit(main(sys.argv[1:]))
    except (Exception, KeyboardInterrupt):
        sys.exit("実行を停止しました。")
