// Bağlantı havuzu ve önbelleğe alınan prepared statement kullanan örnek.
const http = require('http'), mysql = require('mysql2/promise');
const pool = mysql.createPool({ host: '127.0.0.1', port: +process.env.DB_PORT, user: 'root', database: 'demo', connectionLimit: 1 });
const order = async (id) => {
  const [rows] = await pool.execute('SELECT o.id, o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = ?', [id]);
  const { name, note } = rows[0];
  const who = process.env.DEMO_MODE === 'fixed' ? (name ?? 'silinmiş').toUpperCase() : name.toUpperCase();
  await pool.execute('INSERT INTO views (order_id, who) VALUES (?, ?)', [id, who]);
  return { who, note };
};
pool.query('SELECT VERSION()').then(() => http.createServer(async (req, res) => {
  try { res.end(JSON.stringify(await order(new URL(req.url, 'http://x').searchParams.get('id')))); }
  catch (e) { console.error(e.message); res.statusCode = 500; res.end('hata'); }
}).listen(+process.env.APP_PORT, '127.0.0.1')).catch((e) => { console.error(e); process.exit(1); });
