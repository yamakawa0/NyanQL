"""既設8.3.0専用。新規の所有領域と直系子以外は管理しない。"""
import configparser
import os
from pathlib import Path
import re
import secrets
import shutil
import socket
import stat
import subprocess
import tempfile
import time
import uuid

from common import GIB, PORT, SQL_MODE, Stop, accepted, directory, env, footprint, need, private_file, spawn

BIN = Path("/opt/homebrew/opt/mysql/bin")
LSOF = "/usr/sbin/lsof"


def toolset():
    tools = {name: (BIN / name).resolve(strict=True) for name in ("mysql", "mysqld")}
    for name, path in tools.items():
        need(path.parent == BIN.resolve() and "8.3.0" in str(path.parent.parent.name), "専用8.3.0資材")
        opts = ["--no-defaults"] + (["--no-login-paths"] if name == "mysql" else [])
        out = subprocess.check_output([path, *opts, "--version"], env=env("/var/empty"),
                                      timeout=5, stderr=subprocess.DEVNULL)
        need(re.search(rb'\bVer 8\.3\.0\b', out) and b"arm64" in out, "既設版・CPU")
    return tools


def port_free():
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        try:
            s.bind(("127.0.0.1", PORT))
        except OSError:
            raise Stop("専用ポート競合・利用不能") from None


def memory_available():
    stats = subprocess.check_output(["/usr/bin/vm_stat"], env=env("/var/empty"), timeout=5).decode()
    page = re.search(r"page size of (\d+) bytes", stats)
    need(page, "メモリ統計")
    values = []
    for name in ("free", "inactive", "speculative"):
        field = re.search(r"^Pages " + name + r":\s*(\d+)\.", stats, re.M)
        need(field, "メモリ統計")
        values.append(int(field[1]))
    return sum(values) * int(page[1])


def resources(free, available):
    need(free >= 2 * GIB and available >= GIB, "開始容量・メモリ不足")


def clean_env(home):
    need(not any(os.path.lexists(home / n) for n in (".mylogin.cnf", ".my.cnf", "unused-login")),
         "専用HOMEへの設定混入")
    return dict(env(home), MYSQL_TEST_LOGIN_FILE=str(home / "unused-login"))


def tcp_names(pid, state):
    proc = subprocess.run([LSOF, "-nP", "-a", "-p", str(pid), "-iTCP", "-sTCP:"+state, "-Fn"],
                          capture_output=True, env=env("/var/empty"), timeout=6)
    need(proc.returncode == 0 and not proc.stderr.strip(), "所有PIDのTCP照合")
    return [s[1:] for s in proc.stdout.decode().splitlines() if s.startswith("n")]


class Instance:
    def __init__(self, tools, record):
        self.tools, self.r = tools, record
        self.root = Path(tempfile.mkdtemp(prefix="t13c-", dir="/private/tmp"))
        self.home, self.data, self.tmp = [self.root / k for k in ("home", "data", "tmp")]
        self.pidfile, self.sock = self.root / "pid", self.root / "mysql.sock"
        self.auth, self.init = self.root / "admin.cnf", self.root / "once.sql"
        self.dirs = {self.root: directory(self.root)}
        self.password = secrets.token_hex(24)
        self.markers = [self.password]
        self.server = self.uuid = self.socket_inode = None
        self.secret_files = {}
        self.deadline = time.monotonic() + 1800
        self.r.update(work=self.root.name, admin_children=[], server=dict(launch="未起動"))

    def check(self, budget=True):
        for path, identity in self.dirs.items():
            need(directory(path) == identity, "専用領域置換")
        if budget:
            need(time.monotonic() < self.deadline, "試験全体期限")
            free, used = shutil.disk_usage(self.root).free, footprint(self.root)
            self.r["min_free_bytes"] = min(free, self.r.get("min_free_bytes", free))
            self.r["peak_work_bytes"] = max(used, self.r.get("peak_work_bytes", 0))
            need(free >= GIB and used <= GIB, "空き容量・専用領域上限")

    def secret(self, path, body):
        parent = directory(path.parent)
        private_file(path, body)
        s = path.lstat()
        self.secret_files[path] = (parent, s.st_dev, s.st_ino)

    def child(self, name, args, data=None, timeout=30, shutdown=False):
        self.check(not shutdown)
        row = dict(tool=name, launch="未起動")
        self.r["admin_children"].append(row)
        with spawn(row, [self.tools[name], *args], cwd=self.root, env=clean_env(self.home),
                   stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as child:
            def reap():
                if child.poll() is None:
                    child.kill()
                    row["forced"] = True
                row.update(exit=child.wait(timeout=8), reaped=True)
            with accepted.closing(row, reap):
                out, _ = child.communicate(data, timeout=timeout)
                need(child.returncode == 0 and len(out) < 65536, "専用管理コマンド "+name)
                return out.decode().strip()

    def disk_uuid(self):
        path = self.data / "auto.cnf"
        self.owned_file(path)
        cfg = configparser.ConfigParser()
        cfg.read(path)
        value = cfg.get("auto", "server-uuid", fallback="")
        need(str(uuid.UUID(value)) == value, "専用UUID")
        return value

    @staticmethod
    def owned_file(path):
        s = path.lstat()
        need(stat.S_ISREG(s.st_mode) and s.st_uid == os.getuid() and s.st_nlink == 1,
             "専用ファイルの所有")

    def owner(self, shutdown=False):
        self.check(not shutdown)
        need(self.server is not None and self.server.poll() is None, "専用サーバー未確認")
        self.owned_file(self.pidfile)
        need(self.pidfile.read_text().strip() == str(self.server.pid) and self.disk_uuid() == self.uuid,
             "専用PID・UUID")
        lock = Path(str(self.sock)+".lock")
        self.owned_file(lock)
        need(lock.read_text().strip() == str(self.server.pid), "管理ソケットのロック所有")
        s = self.sock.lstat()
        need(stat.S_ISSOCK(s.st_mode) and s.st_uid == os.getuid() and
             self.socket_inode in (None, (s.st_dev, s.st_ino)), "管理ソケット所有")
        need(tcp_names(self.server.pid, "LISTEN") == [f"127.0.0.1:{PORT}"], "全待受けの照合")
        self.socket_inode = (s.st_dev, s.st_ino)

    def sql(self, statement, shutdown=False):
        self.owner(shutdown)
        # mysqlのバッチは先頭のPREPARE失敗で停止する。再接続による後続SQL実行も禁止。
        guard = f"""SET @verified=IF(@@server_uuid='{self.uuid}' AND VERSION()='8.3.0'
          AND @@datadir='{self.data}/' AND @@port={PORT} AND @@socket='{self.sock}'
          AND @@pid_file='{self.pidfile}' AND @@bind_address='127.0.0.1'
          AND CURRENT_USER()='root@localhost', 'DO 0', 'INVALID TARGET');
          PREPARE ownership FROM @verified; EXECUTE ownership; DEALLOCATE PREPARE ownership;
        """
        return self.child("mysql", [f"--defaults-file={self.auth}", "--no-login-paths", "--skip-reconnect",
                                    "--protocol=SOCKET", f"--socket={self.sock}", "--batch", "--raw",
                                    "--skip-column-names", "--default-character-set=utf8mb4", "--connect-timeout=3"],
                          (guard+statement+"\n").encode(), shutdown=shutdown)

    def start(self):
        self.check()
        free, mem = shutil.disk_usage(self.root).free, memory_available()
        resources(free, mem)
        self.r.update(start_free=free, available_memory_estimate=mem)
        port_free()
        for path in (self.home, self.data, self.tmp):
            path.mkdir(mode=0o700)
            self.dirs[path] = directory(path)
        clean_env(self.home)
        self.secret(self.auth, f"[client]\nuser=root\npassword={self.password}\n")
        self.secret(self.init, "ALTER USER 'root'@'localhost' IDENTIFIED BY '"+self.password+"';\n")
        common = ["--no-defaults", f"--basedir={BIN.parent}", f"--datadir={self.data}",
                  f"--tmpdir={self.tmp}", f"--socket={self.sock}", f"--pid-file={self.pidfile}",
                  "--persisted-globals-load=OFF", "--skip-log-bin", "--secure-file-priv=NULL",
                  "--innodb-buffer-pool-size=64M", "--innodb-redo-log-capacity=32M",
                  f"--log-error={self.root}/private.err"]
        # --initializeはランダムな期限切れ管理パスワードを生成。初期化のログは専用領域内のみ。
        self.child("mysqld", [*common, "--initialize", "--skip-networking", "--mysqlx=OFF"], timeout=180)
        initialized_uuid = self.disk_uuid() if os.path.lexists(self.data / "auto.cnf") else None
        port_free()
        server = self.r["server"]
        self.server = spawn(server, [self.tools["mysqld"], *common, f"--init-file={self.init}",
                "--bind-address=127.0.0.1", f"--port={PORT}", "--mysqlx=OFF", "--skip-name-resolve",
                "--performance-schema=ON", "--default-time-zone=+00:00", "--lc-messages=en_US",
                "--character-set-server=utf8mb4", "--collation-server=utf8mb4_general_ci",
                "--sql-mode="+SQL_MODE, "--max-connections=12", "--general-log=OFF", "--slow-query-log=OFF"],
                cwd=self.root, env=clean_env(self.home), stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        until = time.monotonic()+45
        while time.monotonic() < until and self.server.poll() is None:
            if self.pidfile.is_file() and self.sock.is_socket():
                break
            time.sleep(.1)
        self.check()
        self.uuid = self.disk_uuid()
        need(initialized_uuid in (None, self.uuid), "初期化・起動間のUUID変更")
        self.owner()
        need(self.sql("SELECT COUNT(*) FROM information_schema.plugins WHERE PLUGIN_NAME='mysqlx' AND PLUGIN_STATUS='ACTIVE'") == "0",
             "追加プロトコル未確認")
        self.r.update(uuid=self.uuid, authenticated_owner=True, loopback_only=True)

    def clean(self):
        # 起動直後に照合失敗した場合も、Popenで保持した未回収の直系子だけを終了する。
        server = self.r["server"]
        if self.server is not None:
            def stop_child():
                if self.server.poll() is None:
                    self.server.terminate()
                server.update(exit=self.server.wait(timeout=40), reaped=True)
            with accepted.closing(server, stop_child):
                self.owner(True)
                need(self.r.get("authenticated_owner") is True, "認証済み所有の記録")
                self.r["stop_owner_match"] = True
            need(server["exit"] == 0 and self.disk_uuid() == self.uuid, "停止後のUUID・終了")
            need(not any(os.path.lexists(p) for p in (self.pidfile, self.sock, Path(str(self.sock)+".lock"))),
                 "停止後のPID・ソケット")
            port_free()
            self.r["listener_released"] = True
        else:
            need(server.get("launch") in ("未起動", "起動失敗"), "起動状態未確認")
        self.check(False)
        need(all(r.get("reaped") is True or r["launch"] == "起動失敗" for r in self.r["admin_children"]),
             "管理子回収未確認")
        for path, (parent, dev, ino) in self.secret_files.items():
            self.owned_file(path)
            s = path.lstat()
            need(directory(path.parent) == parent and (s.st_dev, s.st_ino) == (dev, ino), "専用認証資材置換")
        shutil.rmtree(self.root)
        need(not os.path.lexists(self.root), "専用領域削除未確認")
        self.r.update(removed=True, credentials_removed=True)
