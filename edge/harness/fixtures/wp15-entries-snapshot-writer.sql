UPDATE journal_entries SET note='new-note',
  occurred_start=CASE WHEN entry_uuid='51030000-0000-4000-8000-000000000002'
                      THEN '2026-06-01T22:45:00.000Z' ELSE occurred_start END
WHERE user_id=5101 AND plot_uuid IS NOT NULL;
UPDATE journal_entry_values SET value_text='new-value'
WHERE entry_uuid IN (SELECT entry_uuid FROM journal_entries WHERE user_id=5101 AND plot_uuid IS NOT NULL);
UPDATE journal_crop_cycles SET variety='new-' || substr(variety, 5)
WHERE cycle_uuid IN ('51040000-0000-4000-8000-000000000001', '51040000-0000-4000-8000-000000000002');
