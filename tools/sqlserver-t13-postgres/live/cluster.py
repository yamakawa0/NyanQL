"""一意な作業領域と、自分で起動したPostgreSQL 14.12の子プロセスだけを管理する。"""
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time

BIN = Path("/opt/homebrew/opt/postgresql@14/bin")
PORT = 55431
ADMIN = "t13_admin"
GIB = 1024 ** 3


class Stop(Exception):
    """結果に保存できる定型理由だけを渡す。"""


def need(condition, label):
    if not condition:
        raise Stop(label)


def spawn(record, args, **options):
    record["launch"] = "起動確認中"
    try:
        child = subprocess.Popen(args, **options)
    except OSError:
        record["launch"] = "起動失敗"
        raise
    record.update(launch="起動済み", pid=child.pid, reaped=False)
    return child


def env(home):
    return {"HOME": str(home), "PATH": "/usr/bin:/bin", "LC_ALL": "C", "TZ": "UTC"}


def private_file(path, data):
    with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as f:
        f.write(data)


def directory(path):
    s = path.lstat()
    need(stat.S_ISDIR(s.st_mode) and s.st_uid == os.getuid() and
         stat.S_IMODE(s.st_mode) == 0o700 and path == path.resolve(), "専用領域の所有・実体・権限")
    return s.st_dev, s.st_ino


def toolset():
    paths = {}
    for name in ("initdb", "postgres", "pg_controldata", "psql"):
        path = (BIN / name).resolve(strict=True)
        output = subprocess.check_output([path, "--version"], env=env("/var/empty"),
                                         stderr=subprocess.DEVNULL, timeout=5)
        need(output.decode().strip().removesuffix(" (Homebrew)") == f"{name} (PostgreSQL) 14.12" and
             path.parent == BIN.resolve(), "PostgreSQL実行資材の版")
        paths[name] = path
    return paths


def footprint(root):
    total = 0
    for path, _, files in os.walk(root):
        for name in files:
            try:
                total += (Path(path) / name).lstat().st_size
            except FileNotFoundError:
                pass  # サーバーの一時ファイルは計測中にも解放され得る。
    return total


def ident(name):
    need(re.fullmatch(r"[a-z][a-z0-9_]{0,48}", name), "専用識別子")
    return name


class Cluster:
    def __init__(self, tools, record):
        self.tools, self.r = tools, record
        self.root = Path(tempfile.mkdtemp(prefix="t13b-", dir="/private/tmp"))
        self.data, self.sock, self.home = [self.root / n for n in ("data", "s", "home")]
        self.dirs = {self.root: directory(self.root)}
        self.server = None
        self.launch_attempted = False
        self.init_uncertain = False
        self.secret_files = {}
        self.sysid = None
        self.socket_stamp = None
        self.cluster = "t13_" + secrets.token_hex(8)
        self.pw = secrets.token_hex(24)
        self.markers = [self.pw]
        self.deadline = time.monotonic() + 1200
        self.r.update(work=self.root.name, cluster=self.cluster, port=PORT, admin_children=[],
                      server=dict(launch="未起動"))

    def secret(self, path, data):
        private_file(path, data)
        info = path.lstat()
        self.secret_files[path] = (info.st_dev, info.st_ino, directory(path.parent))

    def forget_secrets(self):
        self.check(False)
        for path, (dev, inode, parent) in self.secret_files.items():
            need(directory(path.parent) == parent, "認証ファイルの親所有")
            if not path.exists() and not path.is_symlink():
                continue
            info = path.lstat()
            need(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid() and
                 (info.st_dev, info.st_ino) == (dev, inode), "認証ファイルの所有")
            path.unlink()
        self.r["secret_files_removed"] = True

    def check(self, budget=True):
        for p, stamp in self.dirs.items():
            need(directory(p) == stamp, "専用領域の置換")
        if budget:
            need(time.monotonic() < self.deadline, "クラスタ全体期限")
            free, used = shutil.disk_usage(self.root).free, footprint(self.root)
            self.r["min_free_bytes"] = min(self.r.get("min_free_bytes", free), free)
            self.r["peak_work_bytes"] = max(self.r.get("peak_work_bytes", 0), used)
            need(free >= GIB and used <= GIB, "空き容量・使用量上限")

    def run(self, name, args, *, data=None, auth=False, cleanup=False):
        self.check(not cleanup)
        e = env(self.home)
        if auth:
            e.update(PGPASSFILE=str(self.home / "admin.pass"), PGCLIENTENCODING="UTF8")
        row = {"tool": name, "launch": "未起動"}
        self.r["admin_children"].append(row)
        with spawn(row, [self.tools[name], *args], cwd=self.root, env=e, stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, start_new_session=True) as child:
            try:
                out, _ = child.communicate(data, timeout=30)
                if name == "initdb" and child.returncode != 0:
                    self.init_uncertain = True
                need(child.returncode == 0 and len(out) < 65536, "管理コマンド " + name)
                return out.decode().strip()
            finally:
                first = sys.exc_info()[1]
                try:
                    if child.poll() is None:
                        if name == "initdb":
                            self.init_uncertain = True
                        os.killpg(child.pid, signal.SIGKILL)  # この管理コマンド専用のプロセス群
                        row["forced"] = True
                    row.update(exit=child.wait(timeout=5), reaped=True)
                except BaseException:
                    row["cleanup_failure"] = "管理プロセスの回収未確認"
                    if first is None:
                        raise

    def control_id(self, cleanup=False):
        out = self.run("pg_controldata", [self.data], cleanup=cleanup)
        ids = re.findall(r"^Database system identifier:\s+(\d+)$", out, re.M)
        need(len(ids) == 1, "system identifier未確認")
        return ids[0]

    def owner(self, cleanup=False):
        self.check(not cleanup)
        need(self.server is not None and self.server.poll() is None, "所有サーバー停止")
        pidfile = self.data / "postmaster.pid"
        pstat = pidfile.lstat()
        need(stat.S_ISREG(pstat.st_mode) and pstat.st_uid == os.getuid(), "所有PIDファイル")
        lines = pidfile.read_text().splitlines()
        address = self.sock / f".s.PGSQL.{PORT}"
        need(len(lines) >= 8 and lines[0] == str(self.server.pid) and lines[1] == str(self.data)
             and lines[3] == str(PORT) and lines[4] == str(self.sock) and not lines[5].strip()
             and lines[7].strip() == "ready" and address.is_socket()
             and not address.is_symlink() and address.lstat().st_uid == os.getuid(), "サーバーPID・待受・所有")
        sock = address.lstat()
        stamp = (sock.st_dev, sock.st_ino)
        need(self.socket_stamp in (None, stamp), "専用ソケットの置換")
        need(self.control_id(cleanup) == self.sysid, "system identifier不一致")
        self.socket_stamp = stamp

    def start(self):
        self.check()
        for p in (self.data, self.sock, self.home):
            p.mkdir(mode=0o700)
            self.dirs[p] = directory(p)
        password = self.home / "init.pass"
        self.secret(password, self.pw + "\n")
        self.run("initdb", ["-D", self.data, "-U", ADMIN, "--pwfile", password, "--encoding=UTF8",
                            "--locale=C", "--auth-local=scram-sha-256", "--auth-host=scram-sha-256"])
        password.unlink()
        # 専用data内でinitdbが生成したHBAだけを置き換える。hostルールなし。
        hba = self.data / "pg_hba.conf"
        need(hba.is_file() and not hba.is_symlink(), "専用HBA")
        hba.unlink()
        private_file(hba, "local all all scram-sha-256\n")
        self.secret(self.home / "admin.pass", f"*:{PORT}:*:{ADMIN}:{self.pw}\n")
        self.sysid = self.control_id()
        self.r.update(system_identifier=self.sysid, uid=os.getuid(), data_directory=str(self.data),
                      socket_directory=str(self.sock))
        settings = {"listen_addresses": "", "unix_socket_directories": str(self.sock),
                    "unix_socket_permissions": "0700", "port": str(PORT), "cluster_name": self.cluster,
                    "timezone": "UTC", "lc_messages": "C", "password_encryption": "scram-sha-256",
                    "log_statement": "none", "log_min_messages": "panic", "log_min_error_statement": "panic",
                    "logging_collector": "off", "log_min_duration_statement": "-1", "log_duration": "off",
                    "statement_timeout": "10s", "temp_file_limit": "32MB", "shared_buffers": "16MB",
                    "max_connections": "12", "max_wal_size": "128MB"}
        args = [self.tools["postgres"], "-D", self.data]
        for key, value in settings.items():
            args += ["-c", key + "=" + value]
        self.launch_attempted = True
        self.server = spawn(self.r["server"], args, cwd=self.root, env=env(self.home), stdin=subprocess.DEVNULL,
                                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.r["postmaster_pid"] = self.server.pid
        until = time.monotonic() + 20
        while self.server.poll() is None and time.monotonic() < until:
            pidfile = self.data / "postmaster.pid"
            if pidfile.is_file() and pidfile.read_text().rstrip().endswith("ready"):
                break
            time.sleep(.1)
        self.owner()
        self.sql("postgres", """
            REVOKE ALL ON DATABASE postgres, template0, template1 FROM PUBLIC;
            REVOKE ALL ON SCHEMA public FROM PUBLIC;
        """)

    def sql(self, db, sql):
        self.owner()
        # 同じpsqlセッションで対象を照合してから後続文を許可する。
        guard = f"""DO $$ BEGIN IF NOT (
          current_database()='{ident(db)}' AND session_user='{ADMIN}' AND inet_server_addr() IS NULL
          AND current_setting('data_directory')='{self.data}' AND current_setting('listen_addresses')=''
          AND current_setting('unix_socket_directories')='{self.sock}' AND current_setting('port')='{PORT}'
          AND current_setting('cluster_name')='{self.cluster}' AND current_setting('server_version_num')='140012'
          AND current_setting('server_encoding')='UTF8' AND current_setting('lc_collate')='C'
          AND current_setting('TimeZone')='UTC'
          AND (SELECT system_identifier::text FROM pg_control_system())='{self.sysid}')
          THEN RAISE EXCEPTION 'target'; END IF; END $$;\n"""
        return self.run("psql", ["-X", "-qAtw", "-v", "ON_ERROR_STOP=1", "-h", str(self.sock),
                                "-p", str(PORT), "-U", ADMIN, "-d", db], data=(guard + sql).encode(), auth=True)

    def clean(self):
        # 平文設定の解放と、クラスタ内のロール・データ削除を別記する。
        secret_error = None
        try:
            self.forget_secrets()
        except (OSError, Stop) as exc:
            secret_error = exc
            self.r["secret_files_removed"] = False
        need(not self.init_uncertain, "初期化プロセス停止未確認")
        if self.launch_attempted and self.r["server"].get("launch") != "起動失敗":
            if self.server is not None and self.server.poll() is not None:
                self.r.update(server_exit=self.server.returncode, server_reaped=True)
                raise Stop("所有確認前のサーバー終了")
            self.owner(True)
            self.r["stop_owner_match"] = True
            self.server.send_signal(signal.SIGINT)  # PostgreSQL fast shutdown、所有を確認した子だけ。
            code = self.server.wait(timeout=30)
            self.r.update(server_exit=code, server_reaped=True)
            self.r["server"].update(exit=code, reaped=True)
            need(code == 0 and not (self.data / "postmaster.pid").exists()
                 and not any(self.sock.iterdir()), "クラスタ停止・ソケット解放未確認")
            need(self.control_id(True) == self.sysid, "停止後のsystem identifier")
            self.r["stopped_system_match"] = True
        self.r["socket_released"] = True
        if secret_error is not None:
            raise secret_error
        self.check(False)
        shutil.rmtree(self.root)
        need(not self.root.exists(), "専用領域削除未確認")
        self.r.update(removed=True, credentials_removed=True)
