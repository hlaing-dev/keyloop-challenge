-- Demo data, loaded only when SEED_DEMO_DATA=true (docker-compose sets it).
-- Not a migration. Idempotent. IDs match internal/testfixture and the README.
INSERT INTO dealership (id, name, timezone, opens_at, closes_at) VALUES
  ('d1000000-0000-0000-0000-000000000001', 'Keyloop Motors Bristol', 'Europe/London', '08:00', '18:00')
ON CONFLICT DO NOTHING;

INSERT INTO service_bay (id, dealership_id, name) VALUES
  ('b1000000-0000-0000-0000-000000000001', 'd1000000-0000-0000-0000-000000000001', 'Bay 1'),
  ('b1000000-0000-0000-0000-000000000002', 'd1000000-0000-0000-0000-000000000001', 'Bay 2')
ON CONFLICT DO NOTHING;

INSERT INTO technician (id, dealership_id, name, skills) VALUES
  ('e1000000-0000-0000-0000-000000000001', 'd1000000-0000-0000-0000-000000000001', 'Alice', '{general,tyres}'),
  ('e1000000-0000-0000-0000-000000000002', 'd1000000-0000-0000-0000-000000000001', 'Ben',   '{general,ev}'),
  ('e1000000-0000-0000-0000-000000000003', 'd1000000-0000-0000-0000-000000000001', 'Chloe', '{ev}')
ON CONFLICT DO NOTHING;

INSERT INTO service_type (id, name, duration_minutes, required_skill) VALUES
  ('a1000000-0000-0000-0000-000000000001', 'Oil change',              60,  'general'),
  ('a1000000-0000-0000-0000-000000000002', 'Annual service',          120, 'general'),
  ('a1000000-0000-0000-0000-000000000003', 'EV battery health check', 90,  'ev'),
  ('a1000000-0000-0000-0000-000000000004', 'Tyre replacement',        45,  'tyres')
ON CONFLICT DO NOTHING;

INSERT INTO customer (id, name, email) VALUES
  ('c1000000-0000-0000-0000-000000000001', 'Jane Doe', 'jane@example.com'),
  ('c1000000-0000-0000-0000-000000000002', 'Tom Lee',  'tom@example.com')
ON CONFLICT DO NOTHING;

INSERT INTO vehicle (id, customer_id, vin, make, model) VALUES
  ('f1000000-0000-0000-0000-000000000001', 'c1000000-0000-0000-0000-000000000001', 'WVWZZZ1JZXW000001', 'Volkswagen', 'Golf'),
  ('f1000000-0000-0000-0000-000000000002', 'c1000000-0000-0000-0000-000000000002', 'JTDBR32E720000002', 'Toyota',     'Corolla')
ON CONFLICT DO NOTHING;
