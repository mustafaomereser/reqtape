<?php
// End-to-end test app. DEMO_MODE: empty = buggy code, fixed = corrected code,
// newread = reads data that was never recorded.
ini_set('display_errors', '0');
$mode = getenv('DEMO_MODE');

function db(): PDO
{
    return new PDO('mysql:host=127.0.0.1;port=' . getenv('DB_PORT') . ';dbname=demo;charset=utf8mb4', 'root', '', [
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
        $db = new mysqli('127.0.0.1', 'root', '', 'demo', (int) getenv('DB_PORT'));
        $db->multi_query('SELECT id, note, LENGTH(big) n FROM orders; SELECT big FROM orders WHERE id = 1');
        $n = 0;
        do { foreach ($db->store_result() as $row) $n += strlen(json_encode($row)); } while ($db->more_results() && $db->next_result());
        echo $n;
        break;
    case '/store':
        [$host, $port] = explode(':', getenv('STORE'));
        $redis = new Redis();
        $redis->connect($host, (int) $port);
        $value = $redis->get($_GET['key']);
        echo upper($mode === 'fixed' && $value === false ? 'default' : ($value === false ? null : $value));
        break;
    case '/pay':
        $c = curl_init(getenv('API_URL') . '/charge');
        curl_setopt_array($c, [CURLOPT_RETURNTRANSFER => true, CURLOPT_POSTFIELDS => '{"amount":5}', CURLOPT_HTTPHEADER => ['Content-Type: application/json']]);
        $answer = curl_exec($c);
        if ($answer === false) throw new RuntimeException(curl_error($c));
        $charge = json_decode($answer, true)['charge'];
        echo upper($mode === 'fixed' ? $charge['id'] ?? 'declined' : $charge['id']);
        break;
}
