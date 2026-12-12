// PostgreSQL variant of app.js: a pool with a named prepared statement.
const http = require('http'), { Pool } = require('pg');
const { PG_PORT, APP_PORT, DEMO_MODE } = process.env;
const fixed = DEMO_MODE === 'fixed';
const pool = new Pool({ host: '127.0.0.1', port: +PG_PORT, user: 'demo', password: 'secret', database: 'postgres', max: 1 });

async function order(id) {
  const { rows } = await pool.query({
    name: 'order', values: [id, new Date()],
    text: 'SELECT o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = $1 AND o.created_at < $2',
  });
  const { name, note } = rows[0];
  const who = (fixed ? name ?? 'deleted' : name).toUpperCase();
  await pool.query('INSERT INTO views (order_id, who) VALUES ($1, $2)', [id, who]);
  return { who, note };
}

pool.query('SELECT version()').then(() => http.createServer(async (req, res) => {
  try {
    res.end(JSON.stringify(await order(new URL(req.url, 'http://x').searchParams.get('id'))));
  } catch (e) {
    console.error(e.message);
    res.statusCode = 500;
    res.end('error');
  }
}).listen(+APP_PORT, '127.0.0.1')).catch((e) => { console.error(e); process.exit(1); });
