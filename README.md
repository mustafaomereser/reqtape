# reqtape

[![Go Reference](https://pkg.go.dev/badge/github.com/mustafaomereser/reqtape.svg)](https://pkg.go.dev/github.com/mustafaomereser/reqtape) [![test](https://github.com/mustafaomereser/reqtape/actions/workflows/test.yml/badge.svg)](https://github.com/mustafaomereser/reqtape/actions/workflows/test.yml) [![Release](https://img.shields.io/github/v/release/mustafaomereser/reqtape)](https://github.com/mustafaomereser/reqtape/releases)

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

The first address is the real server. Write it as `tls://HOST:PORT` to encrypt the connection; `--upstream-ca` adds a CA of your own, and `tls+insecure://` accepts any certificate. The app may reach reqtape with or without TLS, so drivers set to require it (`sslmode=verify-full`, `rediss://`, `tls=true`) work. reqtape's certificate is valid for `localhost` and `127.0.0.1` and is signed by its own authority, whose file it gives the app in `SSL_CERT_FILE` and `PGSSLROOTCERT`; a driver that reads neither must be pointed at that file.

For Redis behind Sentinel, pass `--redis sentinel://HOST:PORT/mymaster`: reqtape asks that Sentinel for the master on each connection, so it follows a failover. An app configured for Sentinel gets one of reqtape's own at `{redis_sentinel}`, which names reqtape's Redis as the master under any name. It speaks RESP2, without a password.

For Redis Cluster, pass one node as `--redis cluster://HOST:PORT` (`cluster+tls://` for TLS). The app sees reqtape as a cluster with a single node, so it keeps sending everything to reqtape, which passes each command to the master that holds its key and follows redirections itself. Commands are then handled one at a time, so pipelines are slower. A transaction stays on the node of its first key, as Redis requires.

For MongoDB, use a connection string with `{mongo}` as the only host. For a replica set, give `--mongo` its members separated by commas, `--mongo db1:27017,db2:27017,db3:27017`: reqtape connects to whichever is the primary when a connection opens, so it follows a failover. Passwords work while recording, but reqtape cannot check them later: give `run` a connection string without user and password, e.g. `--set MONGO_URL=mongodb://{mongo}/`.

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

Go and .NET on Windows, and Go on macOS, trust only the system's authorities. On such a machine, run `reqtape trust` once. It creates a lasting authority, adds it to your user's trusted ones (the system asks you to confirm) and uses it for every run from then on. Its key is stored next to it in your user's settings folder, readable only by you, so anyone who can read that folder can impersonate sites to your programs. `reqtape trust --remove` takes it out of the system and deletes it.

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

- When reqtape ends, even by `kill -9`, the copies of the app end with everything they started, except processes that left their process group (daemons that detach themselves).
- Copies of the app do not share memory. In-process caches and WebSocket rooms behave as they do behind a load balancer.
- When every copy of the app has been busy for 2 seconds, as when the app calls its own public address during a request, reqtape starts another one, up to twice `--workers` (at least 4 more). Copies started this way keep running until reqtape ends.
- Some MySQL clients refuse to log in to MySQL 8 without TLS unless told to fetch the server's key: let them use TLS, or set `allowPublicKeyRetrieval` (Node.js, Java, C#). A PostgreSQL client that reaches reqtape over TLS cannot log in with a SCRAM password when reqtape reaches the server with `tls://`, because the client then asks for channel binding, which cannot pass through a proxy: set `channel_binding=disable` in the app (Npgsql: `Channel Binding=Disable`).
- PostgreSQL's replication protocol (`replication=database`), which tools that stream changes use, is not supported. An app that sends its reads to a replica works: point its read and write connections both at `{postgres}` (or `{mysql}`), and the reads go to the server given with `--pg` (or `--db`).
- PostgreSQL does not say which column a result came from, only its name in the result. `--mask` therefore takes `column`, not `table.column`, and a renamed column (`SELECT password AS p`) is only masked if its new name or its content gives it away. Results of `COPY ... TO STDOUT` cannot be masked, so such requests are only recorded with `--no-mask`. The data of `COPY ... FROM STDIN` is neither stored nor compared.
- Messages that reach a Redis subscription while its request lasts are recorded, and a replay delivers them right after the subscription is confirmed, so their timing is lost. Subscriptions through Redis Cluster are refused. In the results of a Redis transaction, personal data is only masked if its content gives it away.
- MongoDB: reqtape presents itself as a single server, so reads meant for secondaries go to the primary. Change streams are recorded like any other command; a replay hands over the recorded changes at once.
- Local files, such as PHP session files, the clock and random values are not recorded.
- Outbound calls are only captured if the HTTP client honors proxy variables. PHP's URL streams, such as `file_get_contents()`, are captured unless the call passes a stream context of its own. Guzzle, and so Laravel's `Http`, ignores them for `http://` URLs unless PHP runs on the command line, so a replay calls such a service for real. For `https://`, reqtape passes them to Guzzle under `php -S`, except with a router script on PHP 8.3 and older (`php artisan serve` uses one); start such apps with `php -S {app} -t public` instead. For Java, reqtape sets `JAVA_TOOL_OPTIONS`, which covers `java.net.http` and `HttpURLConnection`. Node.js needs a version that supports `NODE_USE_ENV_PROXY`. Go and .NET on Windows, and Go on macOS, ignore `SSL_CERT_FILE`; run `reqtape trust` once on such a machine (see below). Go never proxies calls to localhost.
- **Anything else the app sends during a replay is real.** That includes SMTP, raw sockets and the uncaptured clients above. For PHP, `mail()` is disabled.
- With `LOAD DATA LOCAL`, the file is sent to the server while recording but not stored, and a replay reads it and drops it, so a change in its content goes unnoticed. The query is matched as for any other, so a file name that changes on every run, such as a random temporary one, does not match.
- WebSockets work, but are not recorded. An incoming one goes to a copy of the app that may be handling a request at the same time, so what it does in a database can end up in that request's recording. Outbound ones are passed on while recording, and reported as not recorded in a replay.
- gRPC calls are recorded with or without TLS, including those that stream both ways. In a replay, a call whose app stops to wait for an answer is matched by the messages it sent until then, and gets every recorded answer at once. Masking cannot see field names in gRPC messages, so it only finds values that look like secrets or that were recognized elsewhere in the recording, and it does not store compressed messages.
- A long-running worker that handles many jobs, such as `queue:work` without `--once`, is recorded as one command when it ends, if it fails.
- Only responses with a 5xx status are recorded, unless `--fail-on TEXT` names a text that marks a failure whatever the status. PHP answers a fatal error that comes after the page has begun with 200 while `display_errors` is on, as it often is in development: `--fail-on "Fatal error"` records those, and a replay is judged by the same text.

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
