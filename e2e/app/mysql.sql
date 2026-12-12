CREATE DATABASE demo CHARACTER SET utf8mb4;
USE demo;
CREATE TABLE customers (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(50), email VARCHAR(90) UNIQUE);
CREATE TABLE orders (id INT PRIMARY KEY, customer_id INT, total DECIMAL(9,2), note VARCHAR(90), created_at DATETIME, big LONGTEXT);
CREATE TABLE views (id INT AUTO_INCREMENT PRIMARY KEY, order_id INT, who VARCHAR(50));
INSERT INTO customers VALUES (1, 'Ada', 'ada@example.com');
INSERT INTO orders VALUES (1, 1, 10.5, 'sugar', '2020-01-01', REPEAT('x', 17000000)), (2, 99, 20, 'naïve 日本 🎲', '2020-01-01', NULL);
