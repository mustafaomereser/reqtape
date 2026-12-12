# replay

Record a failing request in production, then replay it on your machine **without the database or the APIs it talked to**. Fix the code, replay again, and see whether the same request now succeeds.

replay works at the protocol level (HTTP, MySQL, PostgreSQL, Redis), so it does not care what language the app is written in. It is tested with PHP, Node.js, Python and Go.

> **Early prototype. Not ready for production use**, see [Limitations](#limitations).

## Usage

```sh
go build .

# 1. Record. replay starts 4 copies of the app and keeps requests that end in a
#    5xx response. {app} and {mysql_port} become the addresses the app has to use;
#    --set passes them in the variables your app reads.
replay record --db 127.0.0.1:3306 --set DB_PORT={mysql_port} -- php -S {app} -t public

# 2. Send traffic to 127.0.0.1:8080, then look at what was recorded.
replay list

# 3. Replay, with the same command.
replay run --set DB_PORT={mysql_port} 8f3a12cd -- php -S {app} -t public
```

Each copy of the app handles one request at a time. That is how replay knows which query belongs to which request in any language, without plugins. Use `--workers` to change the number of copies.

You can also start the app yourself: run `replay record` without a command, then start the app with the variables printed by `replay env` and MySQL at 127.0.0.1:3307. Requests are then handled one at a time.

| Result | Exit code |
|---|---|
| `FIXED`, `SAME` | 0 |
| `STILL FAILING`, `DIFFERENT RESPONSE` | 1 |
| could not run | 2 |
| `INCOMPLETE RECORDING` | 3 |

For PostgreSQL, add `--pg 127.0.0.1:5432` and use `{postgres_port}`. For Redis, see [Other services](#other-services).

## How it works

| Traffic | Recording | Replay |
|---|---|---|
| Incoming request | reverse proxy in front of the app | sent again by replay |
| MySQL, PostgreSQL | proxy in front of the database | fake server that answers from the recording |
| Other TCP services | proxy per service, see below | fake service that answers from the recording |
| Outbound HTTP(S) | proxy set through environment variables | same proxy, answering from the recording |

To read HTTPS calls, replay creates a certificate authority when it starts. Its key is never written to disk. It is trusted only by apps started with the variables from `replay env`. Restart the app whenever you restart the recorder.

### Other services

`--tcp redis=127.0.0.1:6379` records any service whose clients send a request and wait for the answer, without knowing its protocol. Pass its address to the app with `--set REDIS_PORT={redis_port}`. The bytes sent during a replay must be the same as in the recording. This is tested with Redis. It cannot work for services whose login or requests contain random values, such as MongoDB. Services with an HTTP API, such as Elasticsearch and S3, are covered as outbound calls.

### Matching

Reads must be identical, except for dates and times. Writes may differ in their values. A write that was never recorded is assumed to succeed. A read or an API call that was never recorded fails, and the result is reported as incomplete. Everything that was not an exact match is listed in the report.

## Masking

Recordings are masked before they are written to disk:

- fields, headers and database columns whose names suggest credentials or personal data (`password`, `api_key`, `email`, `phone`, `iban`, ...)
- session cookies and `Authorization` headers
- email addresses, card numbers, JWTs and password hashes anywhere in text

A value gets the same substitute everywhere in a recording, with the same length and shape, so the recording can still be replayed. A recording that cannot be decoded for masking is not saved.

Add fields with `--mask customers.name,notes`, exclude some with `--keep page_token`, or turn it off with `--no-mask`.

Masking is a best effort, so **treat recordings as confidential anyway**. Plain names, addresses in free text, images and uploaded binary files are not recognized. Masking also changes behavior that depends on the real value, for example checking a password against its hash or verifying a signed token. Such requests may need `--keep`.

## Limitations

- On Linux and macOS, killing the recorder with `kill -9` leaves the copies of the app running. Ctrl+C and `kill` stop them.
- Copies of the app do not share memory. In-process caches and WebSocket rooms behave as they do behind a load balancer.
- An app that calls its own public address during a request needs a free worker for it, and deadlocks when there is none.
- Headers of outbound requests are not stored.
- PostgreSQL connections between the app and replay, and between replay and the server, are not encrypted. Clients with `sslmode=require` and servers that insist on SSL are not supported, nor is replication.
- PostgreSQL does not say which column a result came from, only its name in the result. `--mask` therefore takes `column`, not `table.column`, and a renamed column (`SELECT password AS p`) is only masked if its new name or its content gives it away. Results of `COPY ... TO STDOUT` cannot be masked, so such requests are only recorded with `--no-mask`. The data of `COPY ... FROM STDIN` is neither stored nor compared.
- MongoDB is not supported yet. Local files, such as PHP session files, the clock and random values are not recorded either.
- Outbound calls are only captured if the HTTP client honors proxy variables. PHP streams (`file_get_contents`) and Java do not. Node.js needs a version that supports `NODE_USE_ENV_PROXY`. Go on Windows does not trust the generated certificate, and Go never proxies calls to localhost.
- **Anything else the app sends during a replay is real.** That includes SMTP, raw sockets and the uncaptured clients above. For PHP, `mail()` and URL streams are disabled.
- MySQL servers that require SSL, `LOAD DATA LOCAL` and WebSockets are not supported.

## Tests

```sh
(cd e2e/app/node && npm install)
pip install -r e2e/app/python/requirements.txt
REPLAY_MYSQL_BIN=/path/to/mysql/bin REPLAY_POSTGRES_BIN=/path/to/postgresql/bin go test ./...
```

The tests start their own database servers in a temporary directory. Tests whose server is not configured are skipped. `REPLAY_REDIS_SERVER` names the Redis server program; without it, a small imitation is used. `REPLAY_PYTHON` selects another Python interpreter.
