"""Mac内のT02予行で使うTDS prelogin、TLS 1.2と合成CA。"""

import datetime as dt
import ipaddress
import socket
import ssl
import struct

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID


def certificate_files(directory):
    now = dt.datetime.now(dt.timezone.utc)
    key = ec.generate_private_key(ec.SECP256R1())
    other_key = ec.generate_private_key(ec.SECP256R1())
    leaf_key = ec.generate_private_key(ec.SECP256R1())

    def issue(name, public_key, signer, issuer=None, address=None, expired=False):
        subject = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, name)])
        builder = (x509.CertificateBuilder().subject_name(subject)
                   .issuer_name(issuer.subject if issuer else subject).public_key(public_key)
                   .serial_number(x509.random_serial_number()).not_valid_before(now - dt.timedelta(days=2))
                   .not_valid_after(now + dt.timedelta(days=-1 if expired else 2))
                   .add_extension(x509.BasicConstraints(ca=issuer is None, path_length=None), critical=True))
        if issuer:
            builder = builder.add_extension(x509.SubjectAlternativeName([x509.IPAddress(ipaddress.ip_address(address))]),
                                            critical=False)
            builder = builder.add_extension(x509.ExtendedKeyUsage([ExtendedKeyUsageOID.SERVER_AUTH]), critical=False)
        return builder.sign(signer, hashes.SHA256())

    ca = issue("T02 local CA", key.public_key(), key)
    other = issue("T02 other CA", other_key.public_key(), other_key)
    pem = serialization.Encoding.PEM
    (directory / "ca.pem").write_bytes(ca.public_bytes(pem))
    keyfile = directory / "server.key"
    keyfile.write_bytes(leaf_key.private_bytes(pem, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))
    contexts = {}
    for case in ("control", "A04", "A05", "A06"):
        signer, issuer = (other_key, other) if case == "A04" else (key, ca)
        leaf = issue("T02 local server", leaf_key.public_key(), signer, issuer,
                     "::1" if case == "A05" else "127.0.0.1", case == "A06")
        path = directory / (case + ".pem")
        path.write_bytes(leaf.public_bytes(pem))
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.minimum_version = context.maximum_version = ssl.TLSVersion.TLSv1_2
        context.load_cert_chain(path, keyfile)
        contexts[case] = context
    return contexts


class Closed(Exception):
    pass


def exact(read, n):
    data = bytearray()
    while len(data) < n:
        block = read(n - len(data))
        if not block:
            raise Closed()
        data.extend(block)
    return bytes(data)


def receive(read, kind):
    header = exact(read, 8)
    size = int.from_bytes(header[2:4], "big")
    if header[0] != kind or size < 8:
        raise ValueError("unexpected TDS frame")
    return exact(read, size - 8)


def packet(data):
    return struct.pack(">BBHHBB", 4, 1, len(data) + 8, 0, 1, 0) + data


def session(listener, context, case, trace, after_tls=None):
    listener.settimeout(8)
    raw, _ = listener.accept()
    with raw:
        # 製品30秒、親の監視50秒より長くする。試験側timeoutは常に失敗。
        raw.settimeout(60)
        trace.append("accept")
        receive(raw.recv, 0x12)
        trace.append("prelogin")
        if case == "A07-prelogin":
            if raw.recv(1) != b"":
                raise ValueError("unexpected prelogin data")
            trace.append("peer_eof")
            return
        raw.sendall(packet(bytes.fromhex("01 0006 0001 ff 01")))
        hello = receive(raw.recv, 0x12)
        if hello[:1] != b"\x16" or hello[5:6] != b"\x01":
            raise ValueError("expected ClientHello")
        trace.append("client_hello")
        if case == "A07-TLS":
            if raw.recv(1) != b"":
                raise ValueError("unexpected TLS data")
            trace.append("peer_eof")
            return

        incoming, outgoing = ssl.MemoryBIO(), ssl.MemoryBIO()
        tls = context.wrap_bio(incoming, outgoing, server_side=True)
        incoming.write(hello)
        while True:
            try:
                tls.do_handshake()
            except ssl.SSLWantReadError:
                if outgoing.pending:
                    raw.sendall(packet(outgoing.read()))
                    if "server_flight" not in trace:
                        trace.append("server_flight")
                try:
                    incoming.write(receive(raw.recv, 0x12))
                except Closed:
                    trace.append("peer_eof")
                    return
            except ssl.SSLError as err:
                if "ALERT" not in (err.reason or ""):
                    raise
                trace.append("peer_alert")
                return
            else:
                if outgoing.pending:
                    raw.sendall(packet(outgoing.read()))
                trace.append("tls_established")
                break

        def read(n):
            while True:
                try:
                    return tls.read(n)
                except ssl.SSLWantReadError:
                    data = raw.recv(16384)
                    if not data:
                        return b""
                    incoming.write(data)

        def reply(data):
            tls.write(packet(data))
            raw.sendall(outgoing.read())

        if after_tls is not None:
            after_tls(read, reply)
            return

        # main_test.goのserveSQLServerTestSessionと同じLOGINACK/DONE。入力内容は保存しない。
        receive(read, 0x10)
        done = b"\xfd" + bytes(12)
        reply(bytes.fromhex("ad 0a 00 01 74 00 00 04 00 00 00 00 01") + done)
        receive(read, 1)
        reply(done)
        trace.append("ping")
        # MCP子のEOF正常終了を待つ。TLS close_notifyまたはソケットEOF。
        if read(1) != b"":
            raise ValueError("unexpected packet after ping")
        trace.append("peer_eof")
