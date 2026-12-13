"""Test app that calls a gRPC method with the official library.

GET /user?id=N answers 500 when the call fails, unless DEMO_MODE=fixed. The
library finds the proxy in https_proxy and the CAs in
GRPC_DEFAULT_SSL_ROOTS_FILE_PATH, both set by reqtape. With GRPC_PLAIN set it
connects without TLS. GET /chat?id=N calls a method that streams both ways:
it sends a message, waits for the answer, then sends the next.
"""
import queue
import os
import struct
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

import grpc

if os.environ.get("GRPC_PLAIN"):
    channel = grpc.insecure_channel(os.environ["GRPC_TARGET"])
else:
    channel = grpc.secure_channel(os.environ["GRPC_TARGET"], grpc.ssl_channel_credentials())
get_user = channel.unary_unary("/users.Users/Get", request_serializer=None, response_deserializer=None)
chat = channel.stream_stream("/users.Users/Chat", request_serializer=None, response_deserializer=None)


def talk(user):
    """Sends a message only after the answer to the previous one came."""
    outgoing = queue.Queue()
    outgoing.put(message("hello"))
    answers = chat(iter(outgoing.get, None), timeout=10)
    got = [next(answers)[2:]]
    outgoing.put(message("user " + user))
    got.append(next(answers)[2:])
    outgoing.put(None)
    for rest in answers:
        got.append(rest[2:])
    return b",".join(got)


def message(text):
    data = text.encode()
    return bytes([0x0A, len(data)]) + data


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        user = parse_qs(urlparse(self.path).query).get("id", [""])[0]
        try:
            if self.path.startswith("/chat"):
                status, body = 200, talk(user)
            else:
                status, body = 200, get_user(message("user " + user), timeout=10)[2:]
        except grpc.RpcError as e:
            if e.code() == grpc.StatusCode.NOT_FOUND and os.environ.get("DEMO_MODE") == "fixed":
                status, body = 404, b"no such user"
            else:
                status, body = 500, f"{e.code()}: {e.details()}".encode()
        self.send_response(status)
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


ThreadingHTTPServer(("127.0.0.1", int(os.environ["APP_PORT"])), Handler).serve_forever()
