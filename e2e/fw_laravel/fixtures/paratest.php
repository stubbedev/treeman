<?php
// One worker of a Laravel-style parallel test run: like
// ParallelTesting, it connects to DB_DATABASE suffixed with
// _test_<TEST_TOKEN>, read from .env.testing, writes a row and prints
// how many rows the worker's database holds.

require __DIR__ . '/vendor/autoload.php';

Dotenv\Dotenv::createImmutable(__DIR__, '.env.testing')->load();

$token = getenv('TEST_TOKEN');
$db = $_ENV['DB_DATABASE'] . '_test_' . $token;
$pdo = new PDO(
    "mysql:host={$_ENV['DB_HOST']};port={$_ENV['DB_PORT']};dbname=$db",
    'root',
    'rootpw',
    [PDO::ATTR_ERRMODE => PDO::ERRMODE_EXCEPTION],
);
$pdo->exec("INSERT INTO widgets (name, price) VALUES ('from worker $token', 1)");
echo $pdo->query('SELECT COUNT(*) FROM widgets')->fetchColumn(), "\n";
