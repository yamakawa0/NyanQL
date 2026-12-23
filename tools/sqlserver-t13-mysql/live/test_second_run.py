"""第2回の起動条件。専用の模擬履歴を使い、実MySQLの処理は呼ばない。"""
import contextlib
import fcntl
import hashlib
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from types import SimpleNamespace
from unittest import mock

import compare_real as live


class SecondRun(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.store = self.root / "store"
        self.store.mkdir(mode=0o700)
        self.first = self.store / live.FIRST_DIRECTORY
        self.first.mkdir(mode=0o700)
        self.original = self.first / "result.json"
        self.content = b'{"status":"failed","cleanup":"confirmed"}\n'
        self.original.write_bytes(self.content)
        self.opts = SimpleNamespace(reviewed_commit="a"*40)
        self.patches = contextlib.ExitStack()
        self.addCleanup(self.patches.close)
        self.patches.enter_context(mock.patch.object(live, "FIRST_SHA256", hashlib.sha256(self.content).hexdigest()))
        platform = self.patches.enter_context(mock.patch.object(live.accepted, "platform"))
        platform.system.return_value, platform.machine.return_value = "Darwin", "arm64"
        self.patches.enter_context(mock.patch.object(live.accepted, "os", wraps=os)).getuid.return_value = 501
        git_state = {("symbolic-ref","--short","HEAD"): b"feature/sqlserver",
                     ("rev-parse","HEAD"): b"a"*40, ("rev-parse","@{upstream}"): b"a"*40,
                     ("status","--porcelain"): b""}
        self.patches.enter_context(mock.patch.object(live.accepted.pg, "git", side_effect=lambda *args: git_state[args]))
        self.git = self.patches.enter_context(mock.patch.object(live.c1, "git", return_value=b"origin/feature/sqlserver"))
        self.assets = self.patches.enter_context(mock.patch.object(live, "materials", return_value={"entries":11}))
        self.execute = self.patches.enter_context(mock.patch.object(live, "perform"))

    def stopped(self):
        with self.assertRaises((live.Stop, OSError)):
            live.second_run(self.opts, self.store)
        self.execute.assert_not_called()

    def test_one_new_record_only(self):
        old = self.original.stat()
        with contextlib.redirect_stdout(io.StringIO()), mock.patch.object(live, "cleanup_ok", return_value=True):
            self.assertEqual(live.second_run(self.opts, self.store), 0)
            self.execute.assert_called_once()
            self.execute.reset_mock()
            self.stopped()
        records = sorted(self.store.glob("t13-c-live-*/result.json"))
        self.assertEqual(len(records), 2)
        new, = (p for p in records if p != self.original)
        self.assertEqual(json.loads(new.read_bytes())["status"], "completed")
        self.assertEqual(self.original.read_bytes(), self.content)
        self.assertEqual(old.st_mtime_ns, self.original.stat().st_mtime_ns)
        self.assertTrue(os.path.samestat(old, self.original.stat()))

    def test_missing_changed_or_extra_history(self):
        self.original.unlink()
        self.first.rmdir()
        self.stopped()
        self.first.mkdir()
        self.stopped()
        self.original.write_bytes(self.content+b" ")
        self.stopped()
        self.original.write_bytes(self.content)
        extra = self.store / "t13-c-live-extra"
        extra.mkdir()
        self.stopped()
        for status in ("interrupted", "failed", "completed"):
            (extra/"result.json").write_text(json.dumps({"status":status}))
            self.stopped()

    def test_replaced_paths_and_lock(self):
        moved = self.root/"moved"
        self.store.rename(moved)
        self.store.symlink_to(moved, target_is_directory=True)
        self.stopped()
        self.store.unlink()
        moved.rename(self.store)
        self.first.rename(moved)
        self.first.symlink_to(moved, target_is_directory=True)
        self.stopped()
        self.first.unlink()
        moved.rename(self.first)
        self.original.rename(moved)
        self.original.symlink_to(moved)
        self.stopped()
        self.original.unlink()
        os.link(moved, self.original)
        self.stopped()
        moved.unlink()
        lock = os.open(self.store, os.O_RDONLY)
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            self.stopped()
        finally:
            os.close(lock)
        self.assertEqual(list(self.store.iterdir()), [self.first])

    def test_history_changes_during_preflight(self):
        def change(_):
            self.original.write_bytes(self.content+b" ")
            return {}
        self.assets.side_effect = change
        self.stopped()
        self.assertEqual(list(self.store.iterdir()), [self.first])

    def test_git_and_hash_failures_do_not_reserve_run(self):
        self.opts.reviewed_commit = "b"*40
        self.stopped()
        self.assets.assert_not_called()
        self.opts.reviewed_commit = "a"*40
        self.git.return_value = b"origin/other"
        self.stopped()
        self.git.return_value = b"origin/feature/sqlserver"
        for reason in ("受理時の固定資材", "現行C-2の受理一覧"):
            self.assets.side_effect = live.Stop(reason)
            self.stopped()
        self.assertEqual(list(self.store.iterdir()), [self.first])


class MaterialIntegrity(unittest.TestCase):
    def test_corrupt_git_manifest_or_entry(self):
        good = b"original"
        manifest = (hashlib.sha256(good).hexdigest()+"  asset\n").encode()
        for parts in ((manifest+b" ",), (manifest, b"changed")):
            with mock.patch.object(live.c1, "git", side_effect=parts), self.assertRaises(live.Stop):
                live.historical_manifest("reviewed", "manifest", hashlib.sha256(manifest).hexdigest(), 1)

    def test_replaced_current_manifest(self):
        with mock.patch.object(live, "historical_manifest"), mock.patch.object(live.c1, "verify_materials", return_value=(17,267,8)), \
                mock.patch.object(live.c1, "git", return_value=b"other manifest"), self.assertRaisesRegex(live.Stop, "現行C-2"):
            live.materials("reviewed")
