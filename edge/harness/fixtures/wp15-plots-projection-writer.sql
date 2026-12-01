UPDATE journal_plot_settings SET layout_code='changed-layout'
WHERE plot_uuid='53020000-0000-4000-8000-000000000001';
UPDATE journal_crop_cycles SET variety='after-change'
WHERE cycle_uuid='53050000-0000-4000-8000-000000000002';
UPDATE devices SET deleted_at='2026-06-02T00:00:00.000Z'
WHERE deveui='A840410000000001';
