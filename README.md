# replay

Record a failing request in production, then replay it on your machine **without the database or the APIs it talked to**. Fix the code, replay again, and see whether the same request now succeeds.

replay works at the protocol level (HTTP and MySQL), so it does not care what language the app is written in. It is tested with PHP, Node.js, Python and Go.

> **Early prototype. Not ready for production use**, see [Limitations](#limitations).

## Usage

```sh
go build .

# 1. Start the recorder. It keeps requests that end in a 5xx response.
replay record --app 127.0.0.1:8000 --db 127.0.0.1:3306

# 2. Start the app with the variables printed by this command,
#    and its MySQL connection pointed at 127.0.0.1:3307.
replay env

# 3. Send traffic to 127.0.0.1:8080, then look at what was recorded.
replay list

# 4. Replay. replay starts the app itself, with the same MySQL address.
replay run 8f3a12cd -- php -S 127.0.0.1:8000 -t public
```

| Result | Exit code |
|---|---|
| `FIXED`, `SAME` | 0 |
| `STILL FAILING`, `DIFFERENT RESPONSE` | 1 |
| could not run | 2 |
| `INCOMPLETE RECORDING` | 3 |

## How it works

| Traffic | Recording | Replay |
|---|---|---|
| Incoming request | reverse proxy in front of the app | sent again by replay |
| MySQL | proxy in front of the database | fake server that answers from the recording |
| Outbound HTTP(S) | proxy set through environment variables | same proxy, answering from the recording |

To read HTTPS calls, replay creates a certificate authority when it starts. Its key is never written to disk. It is trusted only by apps started with the variables from `replay env`. Restart the app whenever you restart the recorder.

**Matching.** Reads must be identical, except for dates and times. Writes may differ in their values. A write that was never recorded is assumed to succeed. A read or an API call that was never recorded fails, and the result is reported as incomplete. Everything that was not an exact match is listed in the report.

## Limitations

- Requests are processed **one at a time** while recording.
- Recordings contain cookies, request bodies and database rows **unmasked**. Headers of outbound requests are not stored.
- An app that calls its own public address during a request will deadlock while being recorded.
- Only MySQL and MariaDB are supported. Redis, PostgreSQL, session files, the clock and random values are not recorded.
- Outbound calls are only captured if the HTTP client honors proxy variables. PHP streams (`file_get_contents`) and Java do not. Node.js needs a version that supports `NODE_USE_ENV_PROXY`. Go on Windows does not trust the generated certificate, and Go never proxies calls to localhost.
- **Anything else the app sends during a replay is real.** That includes SMTP, raw sockets and the uncaptured clients above. For PHP, `mail()` and URL streams are disabled.
- MySQL servers that require SSL, `LOAD DATA LOCAL` and WebSockets are not supported.

## Tests

```sh
(cd e2e/app/node && npm install)
pip install -r e2e/app/python/requirements.txt
REPLAY_MYSQL_BIN=/path/to/mysql/bin go test ./...
```

The tests start their own MariaDB in a temporary directory. Without `REPLAY_MYSQL_BIN`, the tests that need it are skipped. `REPLAY_PYTHON` selects another Python interpreter.
