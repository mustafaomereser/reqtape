<?php
// A queue job or cron script: sends an order confirmation. Fails for orders
// whose customer was deleted, unless DEMO_MODE=fixed.
// Usage: php job.php ORDER_ID NOTIFY_EMAIL
$pdo = new PDO('mysql:host=127.0.0.1;port=' . getenv('DB_PORT') . ';dbname=demo;charset=utf8mb4', 'root', (string) getenv('DB_PASSWORD'), [
    PDO::ATTR_ERRMODE => PDO::ERRMODE_EXCEPTION,
    PDO::ATTR_DEFAULT_FETCH_MODE => PDO::FETCH_ASSOC,
]);
[, $id, $notify] = $argv;
$q = $pdo->prepare('SELECT o.id, c.name, c.email FROM orders o LEFT JOIN customers c ON c.id = o.customer_id WHERE o.id = ?');
$q->execute([$id]);
$order = $q->fetch();
$staff = $pdo->prepare('SELECT COUNT(*) n FROM customers WHERE email = ?');
$staff->execute([$notify]);
$staff->fetch();
if (getenv('DEMO_MODE') !== 'fixed' && $order['email'] === null) {
    fwrite(STDERR, "order $id: customer has no email\n");
    exit(3);
}
$pdo->prepare('INSERT INTO views (order_id, who) VALUES (?, ?)')->execute([$order['id'], 'job']);
echo "sent confirmation of order $id to " . ($order['email'] ?? $notify) . "\n";
