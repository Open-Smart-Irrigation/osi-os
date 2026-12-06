SELECT e.expectation_id, e.command_id, e.device_eui, d.target_state,
       json_extract(e.transport_json, '$.phase') AS phase,
       json_extract(e.transport_json, '$.queue_id') AS queue_id,
       (SELECT max(seq) FROM trace_effects) AS journal_seq
FROM valve_actuation_expectations e JOIN devices d ON d.deveui=e.device_eui;
