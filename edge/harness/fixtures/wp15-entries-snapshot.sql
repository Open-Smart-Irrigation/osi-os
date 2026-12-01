INSERT INTO users(id, username, password_hash, created_at, user_uuid, role)
VALUES (5101, 'snapshot-fixture', 'fixture-unused', '2026-06-02T07:00:00.000Z', '51010000-0000-4000-8000-000000000001', 'viewer');

WITH plots(n) AS (VALUES (1), (2))
INSERT INTO journal_plots(plot_uuid, plot_code, owner_user_uuid, gateway_device_eui)
SELECT printf('51020000-0000-4000-8000-%012d', n), printf('fixture-plot-%d', n),
       '51010000-0000-4000-8000-000000000001', '0016C001F1000001'
FROM plots;

WITH entries(n, minute, plot) AS (VALUES (1, '30', 1), (2, '00', 2), (3, '00', NULL))
INSERT INTO journal_entries(
  entry_uuid, owner_user_uuid, user_id, author_principal_uuid, plot_uuid, activity_code,
  template_code, template_version, layout_code, layout_version, catalog_version,
  occurred_start, occurred_timezone, occurred_utc_offset_minutes, recorded_at,
  origin, status, note, gateway_device_eui, created_at, updated_at)
SELECT printf('51030000-0000-4000-8000-%012d', n), '51010000-0000-4000-8000-000000000001',
       5101, '51010000-0000-4000-8000-000000000001',
       CASE WHEN plot IS NOT NULL THEN printf('51020000-0000-4000-8000-%012d', plot) END,
       (SELECT code FROM journal_vocab WHERE kind='activity' ORDER BY code LIMIT 1),
       'fixture', 1, 'fixture', 1, 1,
       CASE WHEN n=3 THEN '2026-05-31T22:00:00.000Z' ELSE '2026-06-01T22:' || minute || ':00.000Z' END,
       'Europe/Zurich', 120, '2026-06-02T07:00:00.000Z', 'edge-ui', 'final', 'old-note',
       '0016C001F1000001', '2026-06-02T07:00:00.000Z', '2026-06-02T07:00:00.000Z'
FROM entries;

INSERT INTO journal_entry_values(entry_uuid, attribute_code, value_text)
SELECT entry_uuid, 'attr.observation_text', 'old-value'
FROM journal_entries WHERE user_id=5101 AND plot_uuid IS NOT NULL;

WITH cycles(n, variety) AS (VALUES (1, 'old-live'), (2, 'old-closed'))
INSERT INTO journal_crop_cycles(
  cycle_uuid, crop_code, variety, opened_by_entry_uuid, starts_on, gateway_device_eui,
  created_by_principal_uuid, created_at, updated_at)
SELECT printf('51040000-0000-4000-8000-%012d', n), 'agroscope.crop.barley_spring', variety,
       '51030000-0000-4000-8000-000000000003', '2026-06-02', '0016C001F1000001',
       '51010000-0000-4000-8000-000000000001', '2026-06-02T07:00:00.000Z', '2026-06-02T07:00:00.000Z'
FROM cycles;

INSERT INTO journal_crop_cycle_plots(cycle_uuid, plot_uuid, ends_on, closed_by_entry_uuid, close_reason)
VALUES
  ('51040000-0000-4000-8000-000000000001', '51020000-0000-4000-8000-000000000001', NULL, NULL, NULL),
  ('51040000-0000-4000-8000-000000000002', '51020000-0000-4000-8000-000000000002', '2026-06-02',
   '51030000-0000-4000-8000-000000000002', 'harvest');
