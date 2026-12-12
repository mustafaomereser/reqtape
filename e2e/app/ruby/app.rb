# Keeps a single database connection open between requests.
require 'json'
require 'net/http'
require 'socket'

$fixed = ENV['DEMO_MODE'] == 'fixed'
if ENV['PG_PORT']
  require 'pg'
  $pg = PG.connect(host: '127.0.0.1', port: ENV['PG_PORT'], user: 'demo', password: 'secret', dbname: 'postgres')
else
  require 'mysql2'
  $mysql = Mysql2::Client.new(host: '127.0.0.1', port: ENV['DB_PORT'].to_i, username: 'root', password: ENV['DB_PASSWORD'], database: 'demo',
                              encoding: 'utf8mb4', get_server_public_key: true)
end

def query(sql, *values)
  return $pg.exec_params(sql.gsub('?').with_index(1) { |_, i| "$#{i}" }, values).to_a if $pg
  $mysql.prepare(sql).execute(*values).to_a
end

def order(id)
  row = query('SELECT o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = ? AND o.created_at < ?',
              id, Time.now.strftime('%Y-%m-%d %H:%M:%S'))[0]
  who = ($fixed ? row['name'] || 'deleted' : row['name']).upcase
  query('INSERT INTO views (order_id, who) VALUES (?, ?)', id, who)
  "#{who} #{row['note']}"
end

def pay
  answer = Net::HTTP.post(URI(ENV['API_URL'] + '/charge'), '{"amount":5}', 'Content-Type' => 'application/json')
  charge = JSON.parse(answer.body).fetch('charge')
  ($fixed ? charge || { 'id' => 'declined' } : charge)['id'].upcase
end

server = TCPServer.new('127.0.0.1', ENV['APP_PORT'].to_i)
loop do
  client = server.accept
  line = client.gets or (client.close; next)
  nil until client.gets.to_s.strip.empty?
  path = line.split[1]
  begin
    status, body = 200, path.start_with?('/pay') ? pay : order(path[/id=(\d+)/, 1])
  rescue StandardError => e
    warn e.full_message(highlight: false)
    status, body = 500, 'error'
  end
  client.write "HTTP/1.1 #{status} X\r\nContent-Length: #{body.bytesize}\r\nConnection: close\r\n\r\n#{body}"
  client.close
end
