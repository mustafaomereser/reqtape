// Uses a connection pool with cached prepared statements.
const http = require('http'), mysql = require('mysql2/promise');
const { DB_PORT, DB_PASSWORD, APP_PORT, API_URL, STORE, MONGO, DEMO_MODE } = process.env;
const fixed = DEMO_MODE === 'fixed';
const pool = mysql.createPool({ host: '127.0.0.1', port: +DB_PORT, user: 'root', password: DB_PASSWORD, allowPublicKeyRetrieval: true, database: 'demo', connectionLimit: 1 });

async function order(id) {
  const [rows] = await pool.execute('SELECT o.id, o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = ?', [id]);
  const { name, note } = rows[0];
  const who = (fixed ? name ?? 'deleted' : name).toUpperCase();
  await pool.execute('INSERT INTO views (order_id, who) VALUES (?, ?)', [id, who]);
  return { who, note };
}

let redis; // connected at startup
async function store(key) {
  await redis.hSet('user', { email: 'ada@example.com', seen: Date.now() });
  await redis.multi().incr('visits').hGetAll('user').exec();
  if (!(await redis.hGetAll('user')).email) throw new Error('no email');
  const value = await redis.get(key);
  return (fixed ? value ?? 'default' : value).toUpperCase();
}

let mongo; // connected at startup
async function doc(id) {
  const db = mongo.db('demo');
  await db.collection('customers').updateOne({ _id: 'ada' }, { $set: { email: 'ada@example.com', at: new Date() } }, { upsert: true });
  await mongo.withSession((session) => session.withTransaction(async () => {
    await db.collection('views').insertMany([{ by: 'ada@example.com', at: new Date() }, { by: 'x' }], { session });
    await db.collection('counters').updateOne({ _id: 'views' }, { $inc: { n: 1 } }, { upsert: true, session });
  }));
  const seen = await db.collection('customers').find({ at: { $lte: new Date() } }).toArray();
  if (!seen.length) throw new Error('no customers');
  const order = await db.collection('orders').findOne({ _id: id });
  return (fixed ? order?.name ?? 'deleted' : order.name).toUpperCase();
}

async function pay() {
  const res = await fetch(API_URL + '/charge', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{"amount":5}' });
  const { charge } = await res.json();
  return (fixed ? charge?.id ?? 'declined' : charge.id).toUpperCase();
}

async function start() {
  await pool.query('SELECT VERSION()');
  if (STORE) {
    redis = require('redis').createClient({ url: 'redis://:redis-hunter2@' + STORE });
    redis.on('error', (e) => console.error('redis:', e.message));
    await redis.connect();
  }
  if (MONGO) mongo = await new (require('mongodb').MongoClient)(MONGO).connect();
  if (API_URL) {
    const res = await fetch(API_URL + '/config');
    if (!res.ok) throw new Error('config: ' + res.status);
  }
  http.createServer(async (req, res) => {
    try {
      const url = new URL(req.url, 'http://x');
      const { pathname, searchParams: q } = url;
      if (pathname === '/crash') process.exit(1);
      res.end(JSON.stringify(pathname === '/pay' ? await pay() : pathname === '/store' ? await store(q.get('key')) : pathname === '/doc' ? await doc(q.get('id')) : await order(q.get('id'))));
    } catch (e) {
      console.error(e.message, e.cause ?? '');
      res.statusCode = 500;
      res.end('error');
    }
  }).listen(+APP_PORT, '127.0.0.1');
}
start().catch((e) => { console.error(e); process.exit(1); });
