"""Keeps a single database connection open between requests."""
import json
import os
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import parse_qs, urlparse
from urllib.request import Request, urlopen

import pymysql
import redis

fixed = os.environ.get("DEMO_MODE") == "fixed"
db = pymysql.connect(host="127.0.0.1", port=int(os.environ["DB_PORT"]), user="root", database="demo", autocommit=True)
with db.cursor() as c:
    c.execute("SELECT VERSION()")


def order(id):
    with db.cursor() as c:
        c.execute("SELECT o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = %s", (id,))
        note, name = c.fetchone()
        who = (name or "deleted").upper() if fixed else name.upper()
        c.execute("INSERT INTO views (order_id, who) VALUES (%s, %s)", (id, who))
    return {"who": who, "note": note}


# Connects on first use and keeps the connection.
redis_client = redis.Redis.from_url("redis://" + os.environ.get("STORE", "127.0.0.1"), decode_responses=True)


def store(key):
    value = redis_client.get(key)
    return (value or "default").upper() if fixed else value.upper()


def pay():
    req = Request(os.environ["API_URL"] + "/charge", b'{"amount":5}', {"Content-Type": "application/json"})
    with urlopen(req) as res:
        charge = json.load(res)["charge"]
    return (charge or {"id": "declined"})["id"].upper() if fixed else charge["id"].upper()


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        url = urlparse(self.path)
        try:
            q = parse_qs(url.query)
            if url.path == "/pay":
                result = pay()
            elif url.path == "/store":
                result = store(q["key"][0])
            else:
                result = order(q["id"][0])
            status, body = 200, json.dumps(result)
        except Exception as e:
            print(repr(e), file=sys.stderr)
            status, body = 500, "error"
        self.send_response(status)
        self.end_headers()
        self.wfile.write(body.encode())


HTTPServer(("127.0.0.1", int(os.environ["APP_PORT"])), Handler).serve_forever()
