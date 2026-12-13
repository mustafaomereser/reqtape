<?php
// End-to-end test app. DEMO_MODE: empty = buggy code, fixed = corrected code,
// newread = reads data that was never recorded.
ini_set('display_errors', '0');
$mode = getenv('DEMO_MODE');

function db(): PDO
{
    return new PDO('mysql:host=127.0.0.1;port=' . getenv('DB_PORT') . ';dbname=demo;charset=utf8mb4', 'root', (string) getenv('DB_PASSWORD'), [
        PDO::ATTR_ERRMODE => PDO::ERRMODE_EXCEPTION,
        PDO::ATTR_EMULATE_PREPARES => false,
        PDO::ATTR_DEFAULT_FETCH_MODE => PDO::FETCH_ASSOC,
    ]);
}

function upper(string $s): string { return strtoupper($s); }

switch (parse_url($_SERVER['REQUEST_URI'], PHP_URL_PATH)) {
    case '/order':
        $pdo = db();
        $q = $pdo->prepare('SELECT o.id, o.total, o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = ?');
        $q->execute([$_GET['id']]);
        $order = $q->fetch();
        $pdo->query("SELECT COUNT(*) FROM orders WHERE created_at < '" . date('Y-m-d H:i:s') . "'")->fetch();
        if ($mode === 'newread') $pdo->query('SELECT * FROM customers')->fetchAll();
        $name = $mode === 'fixed' ? upper($order['name'] ?? 'deleted') : upper($order['name']);
        $pdo->prepare('INSERT INTO views (order_id, who) VALUES (?, ?)')->execute([$order['id'], $name]);
        echo json_encode(['name' => $name, 'note' => $order['note'], 'view' => $pdo->lastInsertId()], JSON_UNESCAPED_UNICODE);
        break;
    case '/signup':
        $pdo = db();
        $pdo->beginTransaction();
        $pdo->exec('INSERT INTO customers (name, email) VALUES (' . $pdo->quote($_POST['name']) . ', ' . $pdo->quote($_POST['email']) . ')');
        $pdo->commit();
        echo 'ok';
        break;
    case '/list':
        $db = new mysqli('127.0.0.1', 'root', (string) getenv('DB_PASSWORD'), 'demo', (int) getenv('DB_PORT'));
        $db->multi_query('SELECT id, note, LENGTH(big) n FROM orders; SELECT big FROM orders WHERE id = 1');
        $n = 0;
        do { foreach ($db->store_result() as $row) $n += strlen(json_encode($row)); } while ($db->more_results() && $db->next_result());
        echo $n;
        break;
    case '/each': // asks for every order on its own
        $q = db()->prepare('SELECT note FROM orders WHERE id = ?');
        foreach (range(1, 6) as $id) $q->execute([$id]);
        http_response_code(500);
        break;
    case '/leap': // works on one day only
        http_response_code(date('m-d') === '02-29' ? 200 : 500);
        break;
    case '/doc':
        $manager = new MongoDB\Driver\Manager(getenv('MONGO'));
        $now = new MongoDB\BSON\UTCDateTime();
        $write = new MongoDB\Driver\BulkWrite();
        $write->update(['_id' => 'ada'], ['$set' => ['email' => 'ada@example.com', 'at' => $now]], ['upsert' => true]);
        $manager->executeBulkWrite('demo.customers', $write);
        $write = new MongoDB\Driver\BulkWrite();
        $write->insert(['by' => 'ada@example.com', 'at' => $now]);
        $manager->executeBulkWrite('demo.views', $write);
        $seen = $manager->executeQuery('demo.customers', new MongoDB\Driver\Query(['at' => ['$lte' => new MongoDB\BSON\UTCDateTime()]]))->toArray();
        if (!$seen) throw new RuntimeException('no customers');
        $doc = $manager->executeQuery('demo.orders', new MongoDB\Driver\Query(['_id' => $_GET['id']]))->toArray()[0] ?? null;
        echo upper($mode === 'fixed' ? $doc->name ?? 'deleted' : $doc?->name);
        break;
    case '/store':
        [$host, $port] = explode(':', getenv('STORE'));
        $redis = new Redis();
        $redis->connect($host, (int) $port);
        $redis->auth('redis-hunter2');
        $redis->hMSet('user', ['email' => 'ada@example.com', 'seen' => (string) time()]);
        $redis->multi()->incr('visits')->hGetAll('user')->exec();
        if ($redis->hGetAll('user')['email'] === '') throw new RuntimeException('no email');
        $value = $redis->get($_GET['key']);
        echo upper($mode === 'fixed' && $value === false ? 'default' : ($value === false ? null : $value));
        break;
    case '/pay':
        if (getenv('PHP_STREAMS')) { // file_get_contents() instead of curl
            $answer = file_get_contents(getenv('API_URL') . '/charge');
            if ($answer === false) throw new RuntimeException('no answer');
            $charge = json_decode($answer, true)['charge'];
            echo upper($mode === 'fixed' ? $charge['id'] ?? 'declined' : $charge['id']);
            break;
        }
        $c = curl_init(getenv('API_URL') . '/charge');
        curl_setopt_array($c, [CURLOPT_RETURNTRANSFER => true, CURLOPT_POSTFIELDS => '{"amount":5}', CURLOPT_HTTPHEADER => ['Content-Type: application/json']]);
        $answer = curl_exec($c);
        if ($answer === false) throw new RuntimeException(curl_error($c));
        $charge = json_decode($answer, true)['charge'];
        echo upper($mode === 'fixed' ? $charge['id'] ?? 'declined' : $charge['id']);
        break;
}
