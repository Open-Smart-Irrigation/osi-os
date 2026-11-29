INSERT INTO users(id, username, password_hash, user_uuid, role, created_at)
VALUES (110, 'trace-operator', 'unused', 'trace-operator-id', 'admin', '2026-01-01T00:00:00.000Z');

INSERT INTO irrigation_zones(id, name, user_id, timezone, zone_uuid, created_at, updated_at)
VALUES (110, 'Trace Zone', 110, 'UTC', 'trace-zone', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z');

INSERT INTO devices(deveui, name, type_id, user_id, irrigation_zone_id, current_state, strega_model,
                    created_at, updated_at, claimed_at)
VALUES ('A840410000000001', 'Trace Valve', 'STREGA_VALVE', 110, 110, 'CLOSED', 'MOTORIZED',
        '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z');
