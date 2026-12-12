"""Tek kalıcı bağlantı kullanan örnek."""
import json, os, sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import parse_qs, urlparse
import pymysql

db = pymysql.connect(host="127.0.0.1", port=int(os.environ["DB_PORT"]), user="root", database="demo", autocommit=True)
with db.cursor() as c:
    c.execute("SELECT VERSION()")


def order(id):
    with db.cursor() as c:
        c.execute("SELECT o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = %s", (id,))
        note, name = c.fetchone()
        who = (name or "silinmiş").upper() if os.environ.get("DEMO_MODE") == "fixed" else name.upper()
        c.execute("INSERT INTO views (order_id, who) VALUES (%s, %s)", (id, who))
    return {"who": who, "note": note}


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        try:
            status, body = 200, json.dumps(order(parse_qs(urlparse(self.path).query)["id"][0]))
        except Exception as e:
            print(repr(e), file=sys.stderr)
            status, body = 500, "hata"
        self.send_response(status)
        self.end_headers()
        self.wfile.write(body.encode())


HTTPServer(("127.0.0.1", int(os.environ["APP_PORT"])), Handler).serve_forever()
