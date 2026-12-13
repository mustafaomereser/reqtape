# reqtape

Record a failing request in production, then replay it on your machine **without the database or the APIs it talked to**. Fix the code, replay again, and see whether the same request now succeeds.

reqtape works at the protocol level (HTTP, MySQL, PostgreSQL, Redis, MongoDB), so it does not care what language the app is written in. It is tested with PHP, Node.js, Python, Go, Java, C# and Ruby.

![Recording a failing request, replaying it without the database, and fixing it](docs/demo.gif)

If you cannot run anything on the server, as with most shared hosting, a Cloudflare Worker can [capture the failing requests](#sites-behind-cloudflare) instead.

> **Early prototype. Not ready for production use**, see [Limitations](#limitations).

## Installation

Download a program from the [releases](https://github.com/mustafaomereser/reqtape/releases), or build it with Go 1.26:

```sh
go install github.com/mustafaomereser/reqtape@latest
```

## Usage

```sh
# 1. Record. reqtape starts 4 copies of the app and keeps requests that end in a
#    5xx response. {app} and {mysql_port} become the addresses the app has to use;
#    --set passes them in the variables your app reads.
reqtape record --db 127.0.0.1:3306 --set DB_PORT={mysql_port} -- php -S {app} -t public

# 2. Send traffic to 127.0.0.1:8080, then look at what was recorded.
reqtape list

# 3. Replay, with the same command.
reqtape run --set DB_PORT={mysql_port} 8f3a12cd -- php -S {app} -t public
```

Each copy of the app handles one request at a time. That is how reqtape knows which query belongs to which request in any language, without plugins. Use `--workers` to change the number of copies.

You can also start the app yourself: run `reqtape record` without a command, then start the app with the variables printed by `reqtape env` and MySQL at 127.0.0.1:3307. Requests are then handled one at a time.

| Result | Exit code |
|---|---|
| `FIXED`, `SAME` | 0 |
| `STILL FAILING`, `DIFFERENT RESPONSE` | 1 |
| could not run | 2 |
| `INCOMPLETE RECORDING` | 3 |

### Queue jobs, cron and other commands

Failures that happen outside a web request can be recorded too. Put `reqtape exec` in front of the command:

```sh
reqtape exec --set DB_PORT={mysql_port} -- php artisan queue:work --once
reqtape run --set DB_PORT={mysql_port} 3c9e01ab       # replays it without the database
```

The command runs once, as usual, and reqtape exits with its exit code, so a cron entry or a supervisor program can be prefixed without other changes. It is recorded when it exits with anything but 0. Arguments and output are masked like the rest. `run` and `test` start the recorded command again, or the one given after `--`.

### Settings file

Put the flags and the command in `reqtape.json`, and the commands get short: `reqtape record`, `reqtape run 8f3a12cd`.

```json
{
  "cmd": ["php", "-S", "{app}", "-t", "public"],
  "set": ["DB_PORT={mysql_port}"],
  "db": "127.0.0.1:3306"
}
```

Any flag of `record`, `exec`, `run`, `test`, `reproduce`, `show` and `ui` can be used as a key; `cmd` is only for the app. Flags on the command line win.

### Looking into a recording

`reqtape show 8f3a12cd` lists every query and call of the request with its parameters, duration and error. It also points out queries that ran many times in a loop. `reqtape ui` shows the same in the browser, at http://127.0.0.1:7357.

### Tests

Turn a recording into a test, so that the failure does not come back:

```sh
reqtape keep --expect 200 8f3a12cd   # copies it to reqtape-tests
reqtape test                         # starts the app and replays every test, without a database
```

`reqtape test` exits with 1 if a request fails again, so it can run in CI next to your other tests. Masking is a best effort: look through a recording before you commit it.

For failures that depend on the date, `--freeze-clock` starts the app at the time of the recording (`run` and `test`). It works on Linux with the package `faketime`, and not for Go programs. Elsewhere the app can read that time from `REQTAPE_TIME`.

### In production

- `--per-failure 10`: the same failure (method, path without IDs, status) is recorded at most 10 times an hour.
- `--max-recordings 1000`: older recordings are deleted.
- `--notify URL`: posts `{"text": "500 GET /order (reqtape run 8f3a12cd)"}` for each recording, which Slack and similar services understand. The query string is left out.
- `reqtape rm --older-than 168h` deletes old recordings.

### Databases

| Database | Flag | Address for the app | Flag for another local address (`run`) |
|---|---|---|---|
| MySQL, MariaDB | `--db 127.0.0.1:3306` (default) | `{mysql}`, `{mysql_port}` | `--db-listen` |
| PostgreSQL | `--pg 127.0.0.1:5432` | `{postgres}`, `{postgres_port}` | `--pg-listen` |
| Redis | `--redis 127.0.0.1:6379` | `{redis}`, `{redis_port}` | `--redis-listen` |
| MongoDB | `--mongo 127.0.0.1:27017` | `{mongo}`, `{mongo_port}` | `--mongo-listen` |

The first address is the real server. Write it as `tls://HOST:PORT` to encrypt the connection; `--upstream-ca` adds a CA of your own, and `tls+insecure://` accepts any certificate. The app's own connection to reqtape is local and has to be unencrypted.

For MongoDB, use a connection string with `{mongo}` as the only host. Passwords work while recording, but reqtape cannot check them later: give `run` a connection string without user and password, e.g. `--set MONGO_URL=mongodb://{mongo}/`.

### Read-only

`reqtape record --read-only` lets you run a local copy of the app against real data without changing it. Reads are passed on. Simple writes are answered as if they had succeeded, but are not executed. Everything else that could change data is refused, and so are outbound calls other than GET. MySQL and PostgreSQL are also told to refuse writes themselves. Mail sent over SMTP and anything else that does not go through reqtape is **not** stopped.

## Sites behind Cloudflare

When reqtape cannot run where the app runs, a Worker in your Cloudflare account keeps the failing requests, and your computer does the rest. Nothing is installed on the server.

```sh
# 1. Create the Worker and deploy it to your account.
reqtape cloudflare init --route "example.com/*"
cd reqtape-worker && npx wrangler deploy && cd ..

# 2. Download what failed.
reqtape fetch

# 3. Run one of them locally, against the real database, read-only.
reqtape reproduce --db tls://db.example.com:3306 --set DB_PORT={mysql_port} 20261212-194049-8508df66 -- php -S {app} -t public

# 4. That made a complete recording. From here on, the database is not needed.
reqtape run --set DB_PORT={mysql_port} 8f3a12cd -- php -S {app} -t public
```

The Worker passes every request on unchanged. When the answer is a server error, it encrypts the request with your public key and stores it in Workers KV for 7 days (`--keep-days`). Only `.reqtape/cloudflare.json` on your computer can decrypt it; Cloudflare stores neither that key nor the token for downloading.

Step 3 needs a way to the database: an SSH tunnel (`ssh -L 3306:127.0.0.1:3306 user@host`) or the remote access that many hosting panels offer.

Things to know:

- Set the route to **Fail open** in the Cloudflare dashboard. The free plan has 100,000 requests a day for all Workers together, and by default visitors see an error after that. Narrow the route if the site has many static files.
- The free plan allows 1,000 KV writes a day, so the same failure is stored at most once a minute, and at most 10 failures a minute in total. These limits are approximate, because Cloudflare runs many copies of a Worker.
- The request is captured, not the data as it was then. If the data has changed, the error may not come back. `reproduce` says so.
- Errors caused by a write, such as a duplicate key, do not show up read-only. Use `--allow-writes` with a copy of the database.
- Request bodies over 1 MB are not captured. Sessions stored in files on the server are not available locally.
- The Worker sees only requests that go through Cloudflare (the orange cloud in the DNS settings).

## How it works

| Traffic | Recording | Replay |
|---|---|---|
| Incoming request | reverse proxy in front of the app | sent again by reqtape |
| Databases | proxy in front of the database | fake server that answers from the recording |
| Other TCP services | proxy per service, see below | fake service that answers from the recording |
| Outbound HTTP(S) | proxy set through environment variables | same proxy, answering from the recording |

To read HTTPS calls, reqtape creates a certificate authority when it starts. Its key is never written to disk. It is trusted only by apps started with the variables from `reqtape env`. Restart the app whenever you restart the recorder.

### Other services

`--tcp memcached=127.0.0.1:11211` records any service whose clients send a request and wait for the answer, without knowing its protocol. Pass its address to the app with `--set MEMCACHED_PORT={memcached_port}`. The bytes sent during a replay must be the same as in the recording. It cannot work for services whose login or requests contain random values. Logins are stored as they are sent, so prefer the flags above where one exists. Services with an HTTP API, such as Elasticsearch and S3, and gRPC services are covered as outbound calls.

### Matching

Reads must be identical, except for dates and times. Writes may differ in their values. A write that was never recorded is assumed to succeed. A read or an API call that was never recorded fails, and the result is reported as incomplete. Everything that was not an exact match is listed in the report.

## Masking

Recordings are masked before they are written to disk:

- fields, headers and database columns whose names suggest credentials or personal data (`password`, `api_key`, `email`, `phone`, `iban`, ...)
- session cookies and `Authorization` headers
- email addresses, card numbers, JWTs and password hashes anywhere in text

A value gets the same substitute everywhere in a recording, with the same length and shape, so the recording can still be replayed. A recording that cannot be decoded for masking is not saved.

Add fields with `--mask customers.name,notes`, exclude some with `--keep page_token`, or turn it off with `--no-mask`.

Masking is a best effort, so **treat recordings as confidential anyway**. Plain names, addresses in free text, images and uploaded binary files are not recognized. Masking also changes behavior that depends on the real value, for example checking a password against its hash or verifying a signed token. Fields and cookies listed in `--keep` are stored exactly as they are. A logged-in request needs its session cookie, and sometimes what the login is checked against:

```sh
reqtape record --keep 'wordpress_*,user_pass' ...      # WordPress
reqtape record --keep '*-session,XSRF-TOKEN' ...     # Laravel
```

## Limitations

- On macOS, killing the recorder with `kill -9` leaves the copies of the app running. Ctrl+C and `kill` stop them. On Linux, `kill -9` ends the copies too, but not processes they started.
- Copies of the app do not share memory. In-process caches and WebSocket rooms behave as they do behind a load balancer.
- An app that calls its own public address during a request needs a free worker for it, and deadlocks when there is none.
- Headers of outbound requests are not stored.
- The app must connect to reqtape without encryption, so clients that insist on TLS (`sslmode=require`) are not supported. Some MySQL clients refuse to log in to MySQL 8 that way unless told to fetch the server's key: set `allowPublicKeyRetrieval` (Node.js, Java, C#). Ruby's mysql2 0.5.5 cannot. Npgsql (C#) cannot log in with a SCRAM password when the server is reached with `tls://`.
- PostgreSQL replication is not supported.
- PostgreSQL does not say which column a result came from, only its name in the result. `--mask` therefore takes `column`, not `table.column`, and a renamed column (`SELECT password AS p`) is only masked if its new name or its content gives it away. Results of `COPY ... TO STDOUT` cannot be masked, so such requests are only recorded with `--no-mask`. The data of `COPY ... FROM STDIN` is neither stored nor compared.
- Redis Cluster and Sentinel are not supported, and messages from subscriptions are not recorded. In the results of a Redis transaction, personal data is only masked if its content gives it away.
- MongoDB: only one server is used, with neither failover nor reads from secondaries. Change streams are not supported.
- Local files, such as PHP session files, the clock and random values are not recorded.
- Outbound calls are only captured if the HTTP client honors proxy variables. PHP streams (`file_get_contents`) do not. Guzzle, and so Laravel's `Http`, ignores them for `http://` URLs unless PHP runs on the command line, so a replay calls such a service for real. For `https://`, reqtape passes them to Guzzle under `php -S`, except with a router script on PHP 8.3 and older (`php artisan serve` uses one); start such apps with `php -S {app} -t public` instead. For Java, reqtape sets `JAVA_TOOL_OPTIONS`, which covers `java.net.http` and `HttpURLConnection`. Node.js needs a version that supports `NODE_USE_ENV_PROXY`. Go and .NET on Windows do not trust the generated certificate, and Go never proxies calls to localhost.
- **Anything else the app sends during a replay is real.** That includes SMTP, raw sockets and the uncaptured clients above. For PHP, `mail()` and URL streams are disabled.
- `LOAD DATA LOCAL` and WebSockets are not supported.
- gRPC calls are recorded when they use TLS and send a single message, which covers unary calls and those whose answer is a stream. Calls that stream from the client, and gRPC without TLS, are not. Masking cannot see field names in gRPC messages, so it only finds values that look like secrets or that were recognized elsewhere in the recording, and it does not store compressed messages.
- A long-running worker that handles many jobs, such as `queue:work` without `--once`, is recorded as one command when it ends, if it fails.
- Only responses with a 5xx status are recorded. PHP answers a fatal error with 200 while `display_errors` is on, as it often is in development.

## Tests

```sh
(cd e2e/app/node && npm ci)
(cd e2e/cloudflare && npm ci)
(cd e2e/app/java && mvn dependency:copy-dependencies -DoutputDirectory=lib)
(cd e2e/app/csharp && dotnet build -o out)
pip install -r e2e/app/python/requirements.txt
REQTAPE_MYSQL_BIN=/path/to/mysql/bin REQTAPE_POSTGRES_BIN=/path/to/postgresql/bin go test ./...
```

The tests start MariaDB, PostgreSQL and Redis themselves, in a temporary directory. MySQL 8 and MongoDB have to be running; see [the workflow](.github/workflows/test.yml) for how, and for all variables. Whatever is not installed or configured is skipped.
