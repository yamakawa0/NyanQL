"""受理済みのMCP・観測器通信とローカル専用領域の検査を共有する。"""
from pathlib import Path
import sys

HERE = Path(__file__).resolve().parent
C1 = HERE.parent
sys.path.insert(0, str(C1))
import compare_mysql as c1
from mysql_plan import TYPES, groups, public, queries

sys.path.insert(0, str(C1.parent / "sqlserver-t13-postgres/live"))
from cluster import Stop, directory, env, footprint, ident, need, private_file, spawn
from fixture import Observer, reason
import compare_live as accepted

a = c1.a
GIB = 1024 ** 3
PORT = 55432
SQL_MODE = "STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION"
