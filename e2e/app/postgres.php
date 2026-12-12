<?php
// PostgreSQL variant of php.php.
ini_set('display_errors', '0');
$fixed = getenv('DEMO_MODE') === 'fixed';
$pdo = new PDO('pgsql:host=127.0.0.1;port=' . getenv('PG_PORT') . ';dbname=postgres', 'demo', 'secret', [
    PDO::ATTR_ERRMODE => PDO::ERRMODE_EXCEPTION,
    PDO::ATTR_DEFAULT_FETCH_MODE => PDO::FETCH_ASSOC,
]);
if (parse_url($_SERVER['REQUEST_URI'], PHP_URL_PATH) === '/signup') {
    $pdo->beginTransaction();
    $pdo->exec('INSERT INTO "customers" (name, email) VALUES (' . $pdo->quote("O'Ada") . ', ' . $pdo->quote($_GET['email']) . ')');
    $pdo->commit();
    exit('ok');
}
$q = $pdo->prepare('SELECT o.id, o.note, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = ? AND o.created_at < ?');
$q->execute([$_GET['id'], date('Y-m-d H:i:s')]);
$order = $q->fetch();
$name = strtoupper((function (string $s) { return $s; })($fixed ? $order['name'] ?? 'deleted' : $order['name']));
$pdo->prepare('INSERT INTO views (order_id, who) VALUES (?, ?)')->execute([$order['id'], $name]);
echo json_encode(['who' => $name, 'note' => $order['note']]);
