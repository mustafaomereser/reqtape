"""Test app that calls a gRPC method with the official library.

GET /user?id=N answers 500 when the call fails, unless DEMO_MODE=fixed. The
library finds the proxy in https_proxy and the CAs in
GRPC_DEFAULT_SSL_ROOTS_FILE_PATH, both set by reqtape.
"""
import os
import struct
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

import grpc

channel = grpc.secure_channel(os.environ["GRPC_TARGET"], grpc.ssl_channel_credentials())
get_user = channel.unary_unary("/users.Users/Get", request_serializer=None, response_deserializer=None)


def message(text):
    data = text.encode()
    return bytes([0x0A, len(data)]) + data


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        user = parse_qs(urlparse(self.path).query).get("id", [""])[0]
        try:
            reply = get_user(message("user " + user), timeout=10)
            status, body = 200, reply[2:]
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
