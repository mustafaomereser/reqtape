// Uses a connection pool with cached prepared statements.
const http = require('http'), mysql = require('mysql2/promise');
const { DB_PORT, APP_PORT, API_URL, STORE, DEMO_MODE } = process.env;
const fixed = DEMO_MODE === 'fixed';
const pool = mysql.createPool({ host: '127.0.0.1', port: +DB_PORT, user: 'root', database: 'demo', connectionLimit: 1 });

async function order(id) {
  const [rows] = await pool.execute('SELECT o.id, o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = ?', [id]);
  const { name, note } = rows[0];
  const who = (fixed ? name ?? 'deleted' : name).toUpperCase();
  await pool.execute('INSERT INTO views (order_id, who) VALUES (?, ?)', [id, who]);
  return { who, note };
}

let redis; // connected at startup
async function store(key) {
  const value = await redis.get(key);
  return (fixed ? value ?? 'default' : value).toUpperCase();
}

async function pay() {
  const res = await fetch(API_URL + '/charge', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{"amount":5}' });
  const { charge } = await res.json();
  return (fixed ? charge?.id ?? 'declined' : charge.id).toUpperCase();
}

async function start() {
  await pool.query('SELECT VERSION()');
  if (STORE) {
    redis = require('redis').createClient({ url: 'redis://' + STORE });
    redis.on('error', (e) => console.error('redis:', e.message));
    await redis.connect();
  }
  if (API_URL) {
    const res = await fetch(API_URL + '/config');
    if (!res.ok) throw new Error('config: ' + res.status);
  }
  http.createServer(async (req, res) => {
    try {
      const url = new URL(req.url, 'http://x');
      const { pathname, searchParams: q } = url;
      res.end(JSON.stringify(pathname === '/pay' ? await pay() : pathname === '/store' ? await store(q.get('key')) : await order(q.get('id'))));
    } catch (e) {
      console.error(e.message, e.cause ?? '');
      res.statusCode = 500;
      res.end('error');
    }
  }).listen(+APP_PORT, '127.0.0.1');
}
start().catch((e) => { console.error(e); process.exit(1); });
