"""Test app that reaches one database with a real driver: over TLS, verifying
the certificate against SSL_CERT_FILE, or for "sentinel" through Redis
Sentinel, or "cluster" through Redis Cluster. KIND names the database and TARGET its address. /check fails unless
DEMO_MODE is "fixed"."""
import os
import ssl
import tempfile
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

CA = os.environ["SSL_CERT_FILE"]
KIND, TARGET = os.environ["KIND"], os.environ["TARGET"]
HOST, PORT = TARGET.rsplit(":", 1)


def check():
    if KIND == "mysql":
        import pymysql
        db = pymysql.connect(host=HOST, port=int(PORT), user="root", password=os.environ.get("DB_PASSWORD", ""),
                             ssl={"ca": CA, "check_hostname": True}, local_infile=bool(os.environ.get("LOAD")))
        if not isinstance(db._sock, ssl.SSLSocket):  # PyMySQL goes on without TLS if it is not offered
            raise RuntimeError("no TLS")
        with db.cursor() as c:
            if os.environ.get("LOAD"):  # LOAD DATA LOCAL sends a file from here
                path = os.path.join(tempfile.gettempdir(), "reqtape-rows.csv")
                with open(path, "w", newline="\n") as f:
                    f.write("1,ada\n2,grace\n3,linus\n")
                c.execute("CREATE TEMPORARY TABLE demo.people (id INT, name VARCHAR(20))")
                c.execute("LOAD DATA LOCAL INFILE %s INTO TABLE demo.people FIELDS TERMINATED BY ','", (path.replace("\\", "/"),))
                c.execute("SELECT GROUP_CONCAT(name ORDER BY id) FROM demo.people")
                return str(c.fetchone()[0])
            c.execute("SELECT 1 + 1")
            return str(c.fetchone()[0])
    if KIND == "postgres":
        import psycopg
        extra = dict(kv.split("=", 1) for kv in os.environ.get("PG_EXTRA", "").split() if kv)
        with psycopg.connect(host=HOST, port=PORT, user="demo", password="secret", dbname="postgres",
                             sslmode="verify-full", sslrootcert=CA, prepare_threshold=0, **extra) as db:
            return str(db.execute("SELECT 1 + 1").fetchone()[0])
    if KIND == "redis":
        import redis
        r = redis.Redis(host=HOST, port=int(PORT), password=os.environ.get("REDIS_PASSWORD") or None,
                        ssl=True, ssl_ca_certs=CA)
        return str(r.get("tls-check"))
    if KIND == "pubsub":  # waits for a message, as an app does for a job's result
        import redis
        r = redis.Redis(host=HOST, port=int(PORT), password=os.environ.get("REDIS_PASSWORD") or None)
        p = r.pubsub()
        p.subscribe("jobs:done")
        r.publish("jobs:done", "result-42")
        for _ in range(50):
            m = p.get_message(timeout=0.2)
            if m and m["type"] == "message":
                p.unsubscribe("jobs:done")
                return m["data"].decode()
        raise RuntimeError("no message")
    if KIND == "cluster":
        from redis.cluster import RedisCluster
        rc = RedisCluster(host=HOST, port=int(PORT), socket_timeout=5)
        for key in ("foo", "bar", "baz", "{tag}a", "{tag}b"):  # several nodes
            rc.set(key, key.upper())
        return ",".join(rc.get(k).decode() for k in ("foo", "bar", "baz", "{tag}a", "{tag}b"))
    if KIND == "sentinel":
        from redis.sentinel import Sentinel
        master = Sentinel([(HOST, int(PORT))], socket_timeout=5).master_for("mymaster", socket_timeout=5)
        return str(master.get("sentinel-check"))
    if KIND == "changestream":  # needs a replica set
        import pymongo
        client = pymongo.MongoClient(f"mongodb://{TARGET}/?directConnection=true", serverSelectionTimeoutMS=5000)
        things = client.demo.things
        with things.watch(max_await_time_ms=2000) as stream:
            things.insert_one({"name": "watched"})
            change = stream.try_next() or stream.try_next() or stream.try_next()
        return "none" if change is None else change["operationType"] + " " + change["fullDocument"]["name"]
    if KIND == "mongo":
        import pymongo
        client = pymongo.MongoClient(f"mongodb://{TARGET}/?directConnection=true&tls=true",
                                     tlsCAFile=CA, serverSelectionTimeoutMS=5000)
        doc = client.demo.things.find_one({"_id": "tls"})
        return str(doc)
    raise RuntimeError("unknown KIND " + KIND)


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        try:
            answer, status = check(), 500
            if os.environ.get("DEMO_MODE") == "fixed":
                status = 200
        except Exception as e:  # noqa: BLE001
            answer, status = f"{type(e).__name__}: {e}", 502
        body = answer.encode()
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


ThreadingHTTPServer(("127.0.0.1", int(os.environ["APP_PORT"])), Handler).serve_forever()
