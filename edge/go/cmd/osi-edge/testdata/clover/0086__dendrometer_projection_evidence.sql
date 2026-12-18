-- risk: additive
-- 0086: retain raw position and saturation in the dendrometer history projection.
DROP TRIGGER IF EXISTS sync_dendro_to_readings;

CREATE TRIGGER sync_dendro_to_readings
AFTER INSERT ON device_data
WHEN NEW.dendro_position_mm IS NOT NULL
BEGIN
  INSERT OR IGNORE INTO dendrometer_readings(
    deveui, position_um, position_raw_um, adc_v, adc_ch0v, adc_ch1v,
    dendro_ratio, dendro_mode_used, bat_v, is_valid,
    dendro_saturated, dendro_saturation_side, recorded_at
  ) VALUES (
    NEW.deveui,
    ROUND(NEW.dendro_position_mm * 1000),
    ROUND(NEW.dendro_position_raw_mm * 1000),
    NEW.adc_ch0v, NEW.adc_ch0v, NEW.adc_ch1v,
    NEW.dendro_ratio, NEW.dendro_mode_used,
    NEW.bat_v, COALESCE(NEW.dendro_valid, 1),
    NEW.dendro_saturated, NEW.dendro_saturation_side, NEW.recorded_at
  );
END;
