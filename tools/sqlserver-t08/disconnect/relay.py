"""単一スレッドで製品の1接続だけを中継する。本文の解析・記録は行わない。"""
from contextlib import closing
import select
import socket
import subprocess

from common import Failure, now, require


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
        self.hold_up = self.hold_down = self.sent_up = self.ending = False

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
            if not self.hold_down:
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
            if (src is self.front and self.hold_up) or (src is self.back and self.hold_down):
                continue
            try:
                block = src.recv(16384)
            except OSError:
                self.event("socket_error")
                raise Failure("予定外のソケット受信異常") from None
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
                self.hold_down = True
                self.event("reply_held")  # この下り断片を製品に渡す前に世代を閉じる。

    def arm(self, callback):
        require(self.front is not None and not self.on_reply and not select.select(self.readers(), [], [], 0)[0],
                "試験前の中継が静止していない")
        self.on_reply = callback
        self.sent_up = False
        self.event("armed")

    def check_peers(self, generation):
        """保留中のペイロードを消費せず、その背後のFINを含めて両端を検査する。"""
        require(self.generation == generation and self.front is not None and self.back is not None,
                "切断前の対象世代・接続欠落")
        require(not select.select([self.listener], [], [], 0)[0], "切断前の新規接続")
        require(self.front.fileno() >= 0 and self.back.fileno() >= 0, "切断前の対象ソケット解放済み")
        endpoints = {self.front.fileno(): "製品側", self.back.fileno(): "DB側"}
        if hasattr(select, "kqueue"):
            with closing(select.kqueue()) as queue:
                watch = [select.kevent(fd, filter=select.KQ_FILTER_READ, flags=select.KQ_EV_ADD)
                         for fd in endpoints]
                closed = [event.ident for event in queue.control(watch, len(watch), 0)
                          if event.flags & (select.KQ_EV_EOF | select.KQ_EV_ERROR)]
        else:
            require(hasattr(select, "POLLRDHUP"), "切断前の半閉鎖検査未対応")
            queue = select.poll()
            for fd in endpoints:
                queue.register(fd, select.POLLRDHUP)
            closed = [fd for fd, flags in queue.poll(0)
                      if flags & (select.POLLRDHUP | select.POLLHUP | select.POLLERR | select.POLLNVAL)]
        if closed:
            raise Failure("切断前の" + endpoints[closed[0]] + "EOF・ソケット異常")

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
        self.hold_up = self.hold_down = False

    def recovery(self, send_request):
        require(self.front is None and not self.permit and not select.select([self.listener], [], [], 0)[0],
                "回復要求前の再接続")
        send_request()
        self.permit = True
        self.event("recovery_sent")

    def close(self):
        released = self.report["relay_release"] = {}
        active = self.front is not None or self.back is not None
        first_error = None
        for name in ("front", "back", "listener"):
            sock = getattr(self, name)
            try:
                if sock is not None:
                    sock.close()
            except (OSError, KeyboardInterrupt) as exc:
                if first_error is None:
                    first_error = exc
            finally:
                released[name] = sock is None or sock.fileno() == -1
                if released[name] and name != "listener":
                    setattr(self, name, None)
        self.on_reply = None
        self.hold_up = self.hold_down = False
        self.report["relay_closed"] = all(released.values())
        if first_error is not None:
            raise first_error
        require(self.report["relay_closed"], "中継解放未確認")
        if active:
            self.event("closed")
