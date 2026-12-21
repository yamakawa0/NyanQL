"""T10のMCP stdio。改行を含む要求全体の送信と応答に共通の期限を設ける。"""
import json
import os
import selectors
import time

from t10data import a, require


class Session:
    def __init__(self, child, io, markers):
        self.child = child
        self.io = io
        self.markers = markers
        self.pending = bytearray()
        self.log_tail = bytearray()
        self.events = []
        self.stdout_size = self.stderr_size = self.max_frame = 0
        self.mutation_row = None
        self.stopping = False
        for stream in (child.stdin, child.stdout, child.stderr):
            os.set_blocking(stream.fileno(), False)
        for stream in (child.stdout, child.stderr):
            io.register(stream, selectors.EVENT_READ)

    @staticmethod
    def remaining(deadline):
        left = deadline - time.monotonic()
        require(left > 0, "時間上限")
        return left

    def log_bytes(self, chunk):
        self.stderr_size += len(chunk)
        require(self.stderr_size <= a.MAX_STREAM_BYTES, "stderr累計上限")
        self.log_tail.extend(chunk)
        while b"\n" in self.log_tail:
            end = self.log_tail.index(b"\n") + 1
            line = bytes(self.log_tail[:end])
            del self.log_tail[:end]
            a.inspect_private(line, self.markers)
            event = a.read_json(line)
            a.inspect_json(event, self.markers)
            require(isinstance(event, dict) and type(event.get("msg")) is str, "ログ形式")
            require(str(event.get("level", "")).upper() not in ("ERROR", "FATAL", "PANIC") and
                    (self.stopping or event["msg"] != "mcp_stdio_stopped"), "製品異常ログ")
            self.events.append(event)

    def read_ready(self, events):
        for key, mask in events:
            if not mask & selectors.EVENT_READ:
                continue
            try:
                chunk = os.read(key.fd, 16384)
            except BlockingIOError:
                continue
            if not chunk:
                self.io.unregister(key.fileobj)
                if key.fileobj is self.child.stderr:
                    require(not self.log_tail, "stderr未完了")
            elif key.fileobj is self.child.stderr:
                self.log_bytes(chunk)
            else:
                self.stdout_size += len(chunk)
                self.pending.extend(chunk)
                self.max_frame = max(self.max_frame, len(self.pending))
                require(self.stdout_size <= a.MAX_STREAM_BYTES, "stdout上限")
                require(len(self.pending) <= a.MAX_EMBEDDED_BYTES, "応答フレーム上限")

    def pump(self, deadline):
        ready = self.io.select(self.remaining(deadline))
        self.remaining(deadline)
        self.read_ready(ready)

    def quiet(self, deadline):
        # 独立観測中にOSへ届いたバイトと、前の読取りで親に残ったバイトの両方を見る。
        while True:
            self.remaining(deadline)
            if self.pending:
                data = bytes(self.pending)
                a.inspect_private(data, self.markers)
                for line in data.splitlines():
                    try:
                        message = a.read_json(line)
                    except a.Failure:
                        continue
                    try:
                        a.inspect_json(message, self.markers)
                    except a.Failure as exc:
                        if str(exc) == "privacy":
                            raise
                        # 想定外のstdoutは本文の形式によらずこの境界で停止する。

                raise a.Failure("要求送信境界の余分なstdout")
            require(self.child.poll() is None, "製品先行終了")
            require(self.child.stdout in self.io.get_map(), "stdout先行EOF")
            require(self.child.stderr in self.io.get_map(), "stderr先行EOF")
            ready = self.io.select(0)
            if ready:
                self.read_ready(ready)
            elif self.log_tail:
                self.pump(deadline)
            else:
                return

    def send(self, message, deadline):
        frame = memoryview(json.dumps(message).encode() + b"\n")
        offset = 0
        row = self.mutation_row
        stream = self.child.stdin
        while offset < len(frame):
            self.quiet(deadline)
            self.remaining(deadline)
            # シグナル等でwriteの結果が得られない場合は送信済みにしない。
            if row is not None:
                row["send_state"] = "不明"
            try:
                size = os.write(stream.fileno(), frame[offset:offset + 4096])
            except (BlockingIOError, BrokenPipeError) as exc:
                if row is not None and offset == 0:
                    row["send_state"] = "未送信"
                if isinstance(exc, BrokenPipeError):
                    raise a.Failure("製品stdin切断") from None
                self.io.register(stream, selectors.EVENT_WRITE)
                try:
                    self.pump(deadline)
                finally:
                    self.io.unregister(stream)
                continue
            require(size > 0, "要求送信不明")
            offset += size
            if row is not None and offset == len(frame):
                row["send_state"] = "送信済み"

    def request(self, message, markers, timeout):
        deadline = time.monotonic() + timeout
        self.send(message, deadline)
        while b"\n" not in self.pending:
            require(self.child.stdout in self.io.get_map(), "応答欠落")
            require(len(self.pending) < a.MAX_EMBEDDED_BYTES, "応答上限")
            self.pump(deadline)
        self.remaining(deadline)
        raw = bytes(self.pending)
        a.inspect_private(raw, markers)
        require(raw.count(b"\n") == 1 and raw.endswith(b"\n"), "応答フレーム")
        reply = a.read_json(raw)
        a.inspect_private(json.dumps(reply, ensure_ascii=False), markers)
        if self.mutation_row is None:
            a.inspect_json(reply, markers)  # 業務応答は受信状態を記録してからcheck_replyが検査する。
        require(type(reply) is dict and set(reply) == {"jsonrpc", "id", "result"} and
                reply["jsonrpc"] == "2.0" and type(reply["id"]) is int and
                reply["id"] == message["id"] and type(reply["result"]) is dict, "JSON-RPC応答")
        self.pending.clear()
        self.quiet(deadline)
        return reply["result"]

    def logs(self):
        self.quiet(time.monotonic() + 2)
        events, self.events = self.events, []
        return events

    def finish(self):
        deadline = time.monotonic() + 8
        self.quiet(deadline)
        self.stopping = True
        self.child.stdin.close()
        while self.io.get_map():
            self.pump(deadline)
        self.child.wait(timeout=self.remaining(deadline))
        require(not self.pending and self.child.returncode == 0, "EOF終了")
        require([e["msg"] for e in self.events] == ["mcp_stdio_stopped"], "停止ログ")
