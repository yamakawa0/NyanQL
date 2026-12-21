"""単一スレッドで製品の1接続だけを中継する。本文の解析・記録は行わない。"""
import select
import socket
import subprocess

from common import now, require


def product_socket(pid, peer, local):
    # 発信側が今回の製品PIDであることを、転送先への接続前に確認する。
    p = subprocess.run(["/usr/sbin/lsof", "-nP", "-a", "-p", str(pid), "-iTCP", "-Fn"],
                       capture_output=True, timeout=3)
    expected = f"n127.0.0.1:{peer}->127.0.0.1:{local}".encode()
    return p.returncode == 0 and expected in p.stdout.splitlines()


def tunnel_owner():
    # 後日の実試験だけで使う。固定したループバック待受の所有者を1件に限定する。
    result = subprocess.run(
        ["/usr/sbin/lsof", "-nP", "-a", "-c", "ssh", "-iTCP:11433", "-sTCP:LISTEN", "-Fpcn"],
        capture_output=True, timeout=3,
    )
    owners = []
    pid, command = None, None
    for line in result.stdout.splitlines():
        if line.startswith(b"p"):
            pid, command = line[1:], None
        elif line.startswith(b"c"):
            command = line[1:]
        elif line == b"n127.0.0.1:11433" and command == b"ssh" and pid and pid.isdigit():
            owners.append(int(pid))
    require(result.returncode == 0 and len(owners) == 1, "専用SSHのローカル待受")
    return owners[0]


class Relay:
    def __init__(self, report):
        self.report = report
        self.listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        try:
            self.listener.bind(("127.0.0.1", 0))
            self.listener.listen(1)
        except BaseException:
            self.listener.close()
            raise
        self.port = self.listener.getsockname()[1]
        self.front = self.back = None
        self.pid = None
        self.generation = 0
        self.permit = True
        self.on_reply = None
        self.hold_up = self.sent_up = self.ending = False

    def dial(self):
        require(tunnel_owner() == self.tunnel_pid, "専用待受の所有者変更")
        return socket.create_connection(("127.0.0.1", 11433), timeout=2)

    def event(self, kind):
        events = self.report["relay_events"]
        require(len(events) < 120, "中継イベント上限")
        events.append(dict(event=kind, generation=self.generation, at=now()))

    def accept(self):
        client, peer = self.listener.accept()
        try:
            require(self.permit and self.front is None, "対象要求中の接続または接続枠超過")
            require(peer[0] == "127.0.0.1" and product_socket(self.pid, peer[1], self.port), "製品ソケットの所有不一致")
            client.settimeout(2)
            self.back = self.dial()
            self.front = client
            self.generation += 1
            self.permit = False
            self.event("connected")
        except BaseException:
            client.close()
            raise

    def readers(self):
        sockets = [self.listener]
        if self.front is not None:
            sockets.append(self.back)
            if not self.hold_up:
                sockets.append(self.front)
        return sockets

    def service(self, ready):
        if self.listener in ready:
            self.accept()
        for src in (self.front, self.back):
            if src is None or src not in ready:
                continue
            block = src.recv(16384)
            if not block:
                self.disconnect("eof")
                require(self.ending, "予定外の通信終了")
                return
            if src is self.front:
                self.back.sendall(block)
                if self.on_reply and not self.sent_up:
                    self.sent_up = True
                    self.event("target_forwarded")
            elif not self.on_reply or self.on_reply():
                self.front.sendall(block)
            else:
                self.event("reply_held")  # この下り断片を製品に渡す前に世代を閉じる。

    def arm(self, callback):
        require(self.front is not None and not self.on_reply and not select.select(self.readers(), [], [], 0)[0],
                "試験前の中継が静止していない")
        self.on_reply = callback
        self.sent_up = False
        self.event("armed")

    def disconnect(self, why):
        if self.front is not None:
            try:
                self.front.close()
            finally:
                self.back.close()
            require(self.front.fileno() == self.back.fileno() == -1, "旧ソケットの解放未確認")
            self.front = self.back = None
            self.event(why)
        self.on_reply = None
        self.hold_up = False

    def recovery(self, send_request):
        require(self.front is None and not self.permit and not select.select([self.listener], [], [], 0)[0],
                "回復要求前の再接続")
        send_request()
        self.permit = True
        self.event("recovery_sent")

    def close(self):
        try:
            self.disconnect("closed")
        finally:
            self.listener.close()
            self.report["relay_closed"] = self.listener.fileno() == -1 and self.front is self.back is None
