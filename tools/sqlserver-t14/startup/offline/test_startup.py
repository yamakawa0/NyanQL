"""Macの既存Goだけで作ったofflineドライバに対する単体・子プロセス対照。"""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
DRIVER = os.environ["T14_OFFLINE_DRIVER"]
EVIDENCE = Path(os.environ["T14_BUILD_RECORDS"])


class Startup(unittest.TestCase):
    def test_protocol(self):
        expected = {
            "early_exit": ("ready", "unsent"), "ahead": ("ready", "unsent"),
            "backpressure": ("initialize", "unknown"), "late": ("initialize", "sent"),
            "no_exit": ("EOF", "sent"),
        }
        modes = ["normal", "fragmented", "stderr_load", *expected, "notification_reply", "privacy",
                 "row_order", "count", "null", "json_type", "dual", "version", "schema", "wrong_id",
                 "missing_id", "duplicate_key", "duplicate_reply", "truncated", "bad_utf8", "bad_json",
                 "extra_eof", "bad_exit", "stderr_over", "private_field", "early_stop"]
        for mode in modes:
            with self.subTest(mode=mode):
                cmd = "blocked" if mode == "backpressure" else "session"
                result = subprocess.check_output([DRIVER, cmd, sys.executable, HERE / "peer.py", mode], timeout=10)
                self.assertNotIn(b"T14_SYNTHETIC_PRIVATE_MARKER", result)
                r = json.loads(result)
                self.assertTrue(r["Reaped"])
                with self.assertRaises(ProcessLookupError):
                    os.kill(r["PID"], 0)
                if mode in {"normal", "fragmented", "stderr_load"}:
                    self.assertEqual((r["Responses"], r["EOF"], r["Exit"], r["Forced"], r["Failure"]),
                                     (4, True, 0, False, ""))
                else:
                    self.assertTrue(r["Failure"])
                if mode in expected:
                    self.assertEqual((r["Step"], r["Send"]), expected[mode])
                if mode == "no_exit":
                    self.assertTrue(r["Forced"])

    def test_fixture_cleanup_and_failed_start(self):
        with tempfile.TemporaryDirectory() as td:
            subprocess.run([DRIVER, "unit", td], check=True)
            r = json.loads(subprocess.check_output([DRIVER, "session", Path(td)/"absent"]))
            self.assertEqual((r["Failure"],r["PID"],r["Send"]),("start failed",0,"unsent"))

    def test_native_records(self):
        w, l = EVIDENCE / "windows", EVIDENCE / "linux"
        for target, binary, directory in (("windows", w/"NyanQL.exe.inspect", w),("linux", l/"NyanQL.inspect", l)):
            args = [DRIVER, "inspect", target, binary, directory]
            subprocess.run(args,check=True)
            with tempfile.TemporaryDirectory() as td:
                p=Path(td)
                for name in ("manifest.json","build.json"):
                    shutil.copyfile(directory/name,p/name)
                for name in ("manifest.json","build.json"):
                    with (p/name).open("ab") as f:
                        f.write(b" ")
                    self.assertNotEqual(subprocess.run([*args[:-1],p],capture_output=True).returncode,0)
                    shutil.copyfile(directory/name,p/name)
                path=p/"changed"
                with binary.open("rb") as f, path.open("wb") as changed:
                    changed.write(bytes([f.read(1)[0]^1]))
                    shutil.copyfileobj(f,changed)
                for other in (path,l/"NyanQL.inspect" if target=="windows" else w/"NyanQL.exe.inspect"):
                    self.assertNotEqual(subprocess.run([*args[:3],other,directory],capture_output=True).returncode,0)

    def test_loader_pairs(self):
        directory=EVIDENCE/"linux"
        binary=directory/"NyanQL.inspect"
        imp=json.loads((directory/"build.json").read_text())["imports"]
        lines=[f"{lib} => /lib/{lib} (0x1)" for lib in imp["needed"]]
        lines.extend(["Version information:",str(binary)+":"])
        for line in imp["version_info"].splitlines():
            match=re.search(r"File: (\S+)",line)
            if match: lib=match[1]
            match=re.search(r"Name: (\S+)",line)
            if match: lines.append(f"  {lib} ({match[1]}) => /lib/{lib}")
        text="\n".join(lines)
        variants=[text,text.replace("/lib/libgcc_s.so.1","not found",1),
                  text.replace("GLIBC_2.38","GLIBC_2.39"),text.replace(str(binary)+":","/different:"),
                  text.replace("(GCC_3.0) => /lib/libgcc_s.so.1","(GCC_3.0) => /lib/other"),
                  text.replace(lines[-1],"")]
        with tempfile.TemporaryDirectory() as td:
            path=Path(td)/"loader.txt"
            for i,v in enumerate(variants):
                path.write_text(v)
                proc=subprocess.run([DRIVER,"loader","linux",binary,directory,path],capture_output=True)
                self.assertEqual(proc.returncode==0,i==0)


if __name__=="__main__":
    unittest.main(verbosity=2)
