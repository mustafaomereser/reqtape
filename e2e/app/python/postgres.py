"""PostgreSQL variant of app.py. Statements are prepared on first use."""
import json
import os
import sys
from datetime import datetime
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import parse_qs, urlparse

import psycopg

fixed = os.environ.get("DEMO_MODE") == "fixed"
db = psycopg.connect(host="127.0.0.1", port=os.environ["PG_PORT"], user="demo", password="secret", dbname="postgres", prepare_threshold=0)


def order(id):
    with db.transaction(), db.cursor(binary=True) as c:
        c.execute(
            "SELECT o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = %s AND o.created_at < %s",
            (int(id), datetime.now()),
        )
        note, name = c.fetchone()
        who = (name or "deleted").upper() if fixed else name.upper()
        c.execute("INSERT INTO views (order_id, who) VALUES (%s, %s)", (int(id), who))
    return {"who": who, "note": note}


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        try:
            status, body = 200, json.dumps(order(parse_qs(urlparse(self.path).query)["id"][0]))
        except Exception as e:
            print(repr(e), file=sys.stderr)
            status, body = 500, "error"
        self.send_response(status)
        self.end_headers()
        self.wfile.write(body.encode())


HTTPServer(("127.0.0.1", int(os.environ["APP_PORT"])), Handler).serve_forever()
