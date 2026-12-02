-- Demo data, loaded only when SEED_DEMO_DATA=true (docker-compose sets it).
-- Not a migration. Idempotent. The Bristol IDs match internal/testfixture and the README.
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

-- One demo appointment with a fixed ID, so GET and cancel work from /docs
-- without typing: Jane's annual service on Tuesday 22 Jan 2030, 09:00 to 11:00 (a Tuesday, so the Monday demo walkthrough never clashes with it).
INSERT INTO appointment (id, dealership_id, customer_id, vehicle_id, service_type_id,
                         technician_id, bay_id, slot, status, created_at) VALUES
  ('0a000000-0000-0000-0000-000000000001', 'd1000000-0000-0000-0000-000000000001',
   'c1000000-0000-0000-0000-000000000001', 'f1000000-0000-0000-0000-000000000001',
   'a1000000-0000-0000-0000-000000000002', 'e1000000-0000-0000-0000-000000000001',
   'b1000000-0000-0000-0000-000000000001', tstzrange('2030-01-22T09:00:00Z', '2030-01-22T11:00:00Z', '[)'),
   'confirmed', '2026-12-01T00:00:00Z')
ON CONFLICT DO NOTHING;

-- A second dealership for the capacity race (make race, scenario 2): three
-- technicians who can all do an oil change and three bays, so exactly three
-- cars can be booked at the same time. A fleet customer owns ten cars.
-- "Manchester" sorts after "Bristol", so the walkthrough still picks Bristol.
-- Unit tests use only the Bristol rows (internal/testfixture).
INSERT INTO dealership (id, name, timezone, opens_at, closes_at) VALUES
  ('d1000000-0000-0000-0000-000000000002', 'Keyloop Motors Manchester', 'Europe/London', '08:00', '18:00')
ON CONFLICT DO NOTHING;

INSERT INTO service_bay (id, dealership_id, name) VALUES
  ('b1000000-0000-0000-0000-000000000003', 'd1000000-0000-0000-0000-000000000002', 'Bay 1'),
  ('b1000000-0000-0000-0000-000000000004', 'd1000000-0000-0000-0000-000000000002', 'Bay 2'),
  ('b1000000-0000-0000-0000-000000000005', 'd1000000-0000-0000-0000-000000000002', 'Bay 3')
ON CONFLICT DO NOTHING;

INSERT INTO technician (id, dealership_id, name, skills) VALUES
  ('e1000000-0000-0000-0000-000000000004', 'd1000000-0000-0000-0000-000000000002', 'Dan',  '{general}'),
  ('e1000000-0000-0000-0000-000000000005', 'd1000000-0000-0000-0000-000000000002', 'Eva',  '{general,ev}'),
  ('e1000000-0000-0000-0000-000000000006', 'd1000000-0000-0000-0000-000000000002', 'Finn', '{general,tyres}')
ON CONFLICT DO NOTHING;

INSERT INTO customer (id, name, email) VALUES
  ('c1000000-0000-0000-0000-000000000003', 'Northwind Leasing', 'fleet@northwind.example')
ON CONFLICT DO NOTHING;

INSERT INTO vehicle (id, customer_id, vin, make, model) VALUES
  ('f1000000-0000-0000-0000-000000000003', 'c1000000-0000-0000-0000-000000000003', 'NWFLEET0000000001', 'Toyota',     'Hilux'),
  ('f1000000-0000-0000-0000-000000000004', 'c1000000-0000-0000-0000-000000000003', 'NWFLEET0000000002', 'Ford',       'Ranger'),
  ('f1000000-0000-0000-0000-000000000005', 'c1000000-0000-0000-0000-000000000003', 'NWFLEET0000000003', 'Honda',      'Civic'),
  ('f1000000-0000-0000-0000-000000000006', 'c1000000-0000-0000-0000-000000000003', 'NWFLEET0000000004', 'Kia',        'Sportage'),
  ('f1000000-0000-0000-0000-000000000007', 'c1000000-0000-0000-0000-000000000003', 'NWFLEET0000000005', 'Hyundai',    'Tucson'),
  ('f1000000-0000-0000-0000-000000000008', 'c1000000-0000-0000-0000-000000000003', 'NWFLEET0000000006', 'Mazda',      'CX-5'),
  ('f1000000-0000-0000-0000-000000000009', 'c1000000-0000-0000-0000-000000000003', 'NWFLEET0000000007', 'Nissan',     'Qashqai'),
  ('f1000000-0000-0000-0000-000000000010', 'c1000000-0000-0000-0000-000000000003', 'NWFLEET0000000008', 'Skoda',      'Octavia'),
  ('f1000000-0000-0000-0000-000000000011', 'c1000000-0000-0000-0000-000000000003', 'NWFLEET0000000009', 'Renault',    'Clio'),
  ('f1000000-0000-0000-0000-000000000012', 'c1000000-0000-0000-0000-000000000003', 'NWFLEET0000000010', 'Peugeot',    '308')
ON CONFLICT DO NOTHING;
