-- Demo data. IDs match internal/seed/seed.go and the README examples.
INSERT INTO dealership (id, name, timezone, opens_at, closes_at) VALUES
  ('d1000000-0000-0000-0000-000000000001', 'Keyloop Motors Bristol', 'Europe/London', '08:00', '18:00');

INSERT INTO service_bay (id, dealership_id, name) VALUES
  ('b1000000-0000-0000-0000-000000000001', 'd1000000-0000-0000-0000-000000000001', 'Bay 1'),
  ('b1000000-0000-0000-0000-000000000002', 'd1000000-0000-0000-0000-000000000001', 'Bay 2');

INSERT INTO technician (id, dealership_id, name, skills) VALUES
  ('e1000000-0000-0000-0000-000000000001', 'd1000000-0000-0000-0000-000000000001', 'Alice', '{general,tyres}'),
  ('e1000000-0000-0000-0000-000000000002', 'd1000000-0000-0000-0000-000000000001', 'Ben',   '{general,ev}'),
  ('e1000000-0000-0000-0000-000000000003', 'd1000000-0000-0000-0000-000000000001', 'Chloe', '{ev}');

INSERT INTO service_type (id, name, duration_minutes, required_skill) VALUES
  ('a1000000-0000-0000-0000-000000000001', 'Oil change',              60,  'general'),
  ('a1000000-0000-0000-0000-000000000002', 'Annual service',          120, 'general'),
  ('a1000000-0000-0000-0000-000000000003', 'EV battery health check', 90,  'ev'),
  ('a1000000-0000-0000-0000-000000000004', 'Tyre replacement',        45,  'tyres');

INSERT INTO customer (id, name, email) VALUES
  ('c1000000-0000-0000-0000-000000000001', 'Jane Doe', 'jane@example.com'),
  ('c1000000-0000-0000-0000-000000000002', 'Tom Lee',  'tom@example.com');

INSERT INTO vehicle (id, customer_id, vin, make, model) VALUES
  ('f1000000-0000-0000-0000-000000000001', 'c1000000-0000-0000-0000-000000000001', 'WVWZZZ1JZXW000001', 'Volkswagen', 'Golf'),
  ('f1000000-0000-0000-0000-000000000002', 'c1000000-0000-0000-0000-000000000002', '5YJ3E1EA7KF000002', 'Tesla',      'Model 3');
