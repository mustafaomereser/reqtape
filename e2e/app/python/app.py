"""Keeps a single database connection open between requests."""
import json
import os
import sys
import time
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import parse_qs, urlparse
from urllib.request import Request, urlopen

import pymongo
import pymysql
import redis

fixed = os.environ.get("DEMO_MODE") == "fixed"
db = pymysql.connect(host="127.0.0.1", port=int(os.environ["DB_PORT"]), user="root", password=os.environ.get("DB_PASSWORD", ""), database="demo", autocommit=True)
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
redis_client = redis.Redis.from_url("redis://:redis-hunter2@" + os.environ.get("STORE", "127.0.0.1"), decode_responses=True)


def store(key):
    redis_client.hset("user", mapping={"email": "ada@example.com", "seen": time.time()})
    redis_client.pipeline().incr("visits").hgetall("user").execute()
    if not redis_client.hgetall("user")["email"]:
        raise ValueError("no email")
    value = redis_client.get(key)
    return (value or "default").upper() if fixed else value.upper()


mongo = pymongo.MongoClient(os.environ["MONGO"]).demo if "MONGO" in os.environ else None


def doc(id):
    mongo.customers.update_one({"_id": "ada"}, {"$set": {"email": "ada@example.com", "at": datetime.now(timezone.utc)}}, upsert=True)
    mongo.views.insert_one({"by": "ada@example.com", "at": datetime.now(timezone.utc)})
    if not list(mongo.customers.find({"at": {"$lte": datetime.now(timezone.utc)}})):
        raise ValueError("no customers")
    order = mongo.orders.find_one({"_id": id})
    return (order["name"] if order else "deleted").upper() if fixed else order["name"].upper()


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
            elif url.path == "/doc":
                result = doc(q["id"][0])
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
