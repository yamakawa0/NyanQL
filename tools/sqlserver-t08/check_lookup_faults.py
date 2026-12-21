"""一時コピーに検索条件の誤りを注入し、固定候補がSQLiteから返した2経路の行を検査する。"""
from unittest.mock import patch

import offline

FAULTS = ("IN欠落", "label欠落", "配列混入", "直接のみID違い", "子APIのみID違い")


def change(name, fault, source):
    if name == "lookup.sql" and fault == "IN欠落":
        old, new = "id IN (/*ids*/1) AND ", ""
    elif name == "lookup.sql" and fault == "label欠落":
        old, new = " AND label=/*label*/'x'", ""
    elif name == "read.js" and fault == "配列混入":
        old = "const direct = nyanRunSQL"
        new = ('args.ids = lane.endsWith("_filter") ? [10,24,23,21,22,11] : [10,23,21,22];\n' + old)
    elif name == "read.js" and fault == "直接のみID違い":
        old, new = '"./lookup.sql", args)', '"./lookup.sql", Object.assign({}, args, {request_id:99}))'
    elif name == "read.js" and fault == "子APIのみID違い":
        old, new = '{api:"lookup"}, args)', '{api:"lookup"}, args, {request_id:99})'
    else:
        return source
    if source.count(old) != 1:
        raise RuntimeError("異常注入位置")
    return source.replace(old, new)


def trial(fault, steps):
    original_copy = offline.shutil.copyfile
    original_check = offline.check_step
    observations = []

    def copy_fixture(src, dst):
        original_copy(src, dst)
        if dst.name in ("read.js", "lookup.sql"):
            dst.write_text(change(dst.name, fault, dst.read_text()))

    def inspect(reply, logs, tool, lane, work):
        if tool == "read_case":
            value = offline.output.tool_body(reply)
            observations.append(value)
        original_check(reply, logs, tool, lane, work)

    with patch.object(offline.shutil, "copyfile", copy_fixture), patch.object(offline, "check_step", inspect), patch.object(
            offline, "STEPS", steps):
        try:
            offline.rehearse()
        except offline.a.Failure as exc:
            return str(exc), observations
    return None, observations


def main():
    for fault in FAULTS:
        # 各側を単独で検査し、最初の拒否後に書込みや後続要求を送らない。
        for lane, request, normal, no_in, no_label in [
                ("left_filter", 3, [10], [10, 11], [10, 24]),
                ("right_filter", 4, [21, 22, 23], [21, 22, 23, 24], [11, 21, 22, 23])]:
            reason, actual = trial(fault, [("read_case", lane)])
            wanted = {"lane": lane}
            for route in ("direct", "nested"):
                ids = {"IN欠落": no_in, "label欠落": no_label, "配列混入": no_in}.get(fault, normal)
                wrong_id = (fault == "直接のみID違い" and route == "direct") or (fault == "子APIのみID違い" and route == "nested")
                wanted[route] = [{"request_id": 99 if wrong_id else request, "id": key,
                                  "label": "左・山田'O" if key in (10, 11) else "右・佐藤'O"} for key in ids]
            stop = "子SQL APIの読取り応答" if fault == "子APIのみID違い" else "直接SQLの読取り応答"
            if reason != stop:
                raise SystemExit("検索行または拒否箇所の不一致　" + fault + " " + lane)
            offline.t05.same(actual, [wanted], "異常対照の実SQLite行")
        print(fault + "　左右の実SQLite行・拒否箇所一致")


if __name__ == "__main__":
    main()
