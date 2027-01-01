-- Demo source MySQL initialization for deploy/docker/docker-compose.demo.yml.
-- Creates a least-privilege replication account and a sample database/table.

CREATE DATABASE IF NOT EXISTS demo_shop;

CREATE USER IF NOT EXISTS 'repl'@'%' IDENTIFIED BY 'demo_repl_pass';
GRANT REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO 'repl'@'%';

CREATE TABLE IF NOT EXISTS demo_shop.orders (
  id BIGINT PRIMARY KEY AUTO_INCREMENT,
  order_no VARCHAR(64) NOT NULL,
  amount_cents INT NOT NULL,
  status VARCHAR(32) NOT NULL DEFAULT 'PAID',
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

INSERT INTO demo_shop.orders (order_no, amount_cents, status)
VALUES
  ('ORD-1001', 4900, 'PAID'),
  ('ORD-1002', 12900, 'PAID'),
  ('ORD-1003', 8900, 'SHIPPED');

FLUSH PRIVILEGES;
