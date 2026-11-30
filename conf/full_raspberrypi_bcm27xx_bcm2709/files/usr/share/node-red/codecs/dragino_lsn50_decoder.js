function decodeUplink(input) {
        return { 
            data: Decode(input.fPort, input.bytes, input.variables)
        };   
}

/*
 * Chameleon keeps the stock MOD3 prefix, then appends a big-endian
 * payload. Byte 8 is the Chameleon payload version marker.
 */
function readUInt16BE(bytes, offset) {
  return (bytes[offset]<<8 | bytes[offset + 1]);
}

function readInt16BE(bytes, offset) {
  var value = readUInt16BE(bytes, offset);
  return (value & 0x8000) ? value - 0x10000 : value;
}

function readUInt32BE(bytes, offset) {
  return (((bytes[offset] << 24) >>> 0) +
          (bytes[offset + 1] << 16) +
          (bytes[offset + 2] << 8) +
          bytes[offset + 3]) >>> 0;
}

function byteToHex(value) {
  var hex = value.toString(16).toUpperCase();
  return hex.length == 1 ? "0" + hex : hex;
}

function bytesToHex(bytes, offset, length) {
  var out = "";
  for(var i = 0; i < length; i++) {
    out += byteToHex(bytes[offset + i]);
  }
  return out;
}

function isChameleonV1Frame(bytes) {
  return bytes.length >= 44 && bytes[8] == 0x01;
}

function isChameleonV2Frame(bytes) {
  return bytes.length >= 32 && bytes[8] == 0x02;
}

function isChameleonV3Frame(bytes) {
  return bytes.length >= 41 && bytes[8] == 0x03;
}

function readUInt24BE(bytes, offset) {
  return (bytes[offset] << 16) + (bytes[offset + 1] << 8) + bytes[offset + 2];
}

function readChameleonResistance(bytes, offset, dataInvalid, channelOpen) {
  if(dataInvalid || channelOpen)
    return "NULL";
  return readUInt32BE(bytes, offset);
}

function decodeChameleonV1(decode, bytes) {
  var status_flags = bytes[9];
  var soil_temp_c_x100 = readInt16BE(bytes, 10);
  var dataInvalid;

  decode.Chameleon_Payload_Version = bytes[8];
  decode.Chameleon_Status_Flags = status_flags;
  decode.Chameleon_I2C_Missing = (status_flags & 0x01) ? true : false;
  decode.Chameleon_Timeout = (status_flags & 0x02) ? true : false;
  decode.Chameleon_Temp_Fault = (status_flags & 0x04) ? true : false;
  decode.Chameleon_ID_Fault = (status_flags & 0x08) ? true : false;
  decode.Chameleon_CH1_Open = (status_flags & 0x10) ? true : false;
  decode.Chameleon_CH2_Open = (status_flags & 0x20) ? true : false;
  decode.Chameleon_CH3_Open = (status_flags & 0x40) ? true : false;
  dataInvalid = decode.Chameleon_I2C_Missing || decode.Chameleon_Timeout;

  if(dataInvalid || decode.Chameleon_Temp_Fault || soil_temp_c_x100 == -12700)
    decode.Chameleon_TempC = "NULL";
  else
    decode.Chameleon_TempC = parseFloat((soil_temp_c_x100 / 100).toFixed(2));

  decode.Chameleon_R1_Ohm_Comp = readChameleonResistance(bytes, 12, dataInvalid, decode.Chameleon_CH1_Open);
  decode.Chameleon_R2_Ohm_Comp = readChameleonResistance(bytes, 16, dataInvalid, decode.Chameleon_CH2_Open);
  decode.Chameleon_R3_Ohm_Comp = readChameleonResistance(bytes, 20, dataInvalid, decode.Chameleon_CH3_Open);
  decode.Chameleon_R1_Ohm_Raw = readChameleonResistance(bytes, 24, dataInvalid, decode.Chameleon_CH1_Open);
  decode.Chameleon_R2_Ohm_Raw = readChameleonResistance(bytes, 28, dataInvalid, decode.Chameleon_CH2_Open);
  decode.Chameleon_R3_Ohm_Raw = readChameleonResistance(bytes, 32, dataInvalid, decode.Chameleon_CH3_Open);
  decode.Chameleon_Array_ID = (dataInvalid || decode.Chameleon_ID_Fault) ? "NULL" : bytesToHex(bytes, 36, 8);
}

function decodeChameleonV2(decode, bytes) {
  var status_flags = bytes[9];
  var soil_temp_c_x100 = readInt16BE(bytes, 10);
  var r1_ohm_comp = readUInt32BE(bytes, 12);
  var r2_ohm_comp = readUInt32BE(bytes, 16);
  var r3_ohm_comp = readUInt32BE(bytes, 20);
  var open_ohm = 10000000;

  decode.Chameleon_Payload_Version = bytes[8];
  decode.Chameleon_Status_Flags = status_flags;
  decode.Chameleon_Data_Invalid = (status_flags & 0x01) ? true : false;
  decode.Chameleon_Temp_Fault = (status_flags & 0x02) ? true : false;
  decode.Chameleon_ID_Fault = (status_flags & 0x04) ? true : false;
  decode.Chameleon_CH1_Open = decode.Chameleon_Data_Invalid ? null : (r1_ohm_comp == open_ohm);
  decode.Chameleon_CH2_Open = decode.Chameleon_Data_Invalid ? null : (r2_ohm_comp == open_ohm);
  decode.Chameleon_CH3_Open = decode.Chameleon_Data_Invalid ? null : (r3_ohm_comp == open_ohm);

  if(decode.Chameleon_Data_Invalid || decode.Chameleon_Temp_Fault || soil_temp_c_x100 == -12700)
    decode.Chameleon_TempC = "NULL";
  else
    decode.Chameleon_TempC = parseFloat((soil_temp_c_x100 / 100).toFixed(2));

  decode.Chameleon_R1_Ohm_Comp = decode.Chameleon_Data_Invalid || decode.Chameleon_CH1_Open ? "NULL" : r1_ohm_comp;
  decode.Chameleon_R2_Ohm_Comp = decode.Chameleon_Data_Invalid || decode.Chameleon_CH2_Open ? "NULL" : r2_ohm_comp;
  decode.Chameleon_R3_Ohm_Comp = decode.Chameleon_Data_Invalid || decode.Chameleon_CH3_Open ? "NULL" : r3_ohm_comp;
  decode.Chameleon_Array_ID = (decode.Chameleon_Data_Invalid || decode.Chameleon_ID_Fault) ? "NULL" : bytesToHex(bytes, 24, 8);
}

// V3 (VIA IM6 I2C module): 9 flags, 10-11 temp x100, 12-20 comp R1-R3 (u24),
// 21-29 raw R1-R3 (u24), 30-37 array ID, 38 IM6 status, 39-40 reference ohm
// (u16, 0xFFFF = not read).
function decodeChameleonV3(decode, bytes) {
  var status_flags = bytes[9];
  var soil_temp_c_x100 = readInt16BE(bytes, 10);
  var module_status = bytes[38];
  var ref_ohm = readUInt16BE(bytes, 39);
  var ref_read = (ref_ohm != 0xFFFF);
  var status_read;
  var probe_fault;
  var open_ohm = 9999999;
  var i, comp, raw, open;

  decode.Chameleon_Payload_Version = bytes[8];
  decode.Chameleon_Status_Flags = status_flags;
  decode.Chameleon_I2C_Missing = (status_flags & 0x01) ? true : false;
  decode.Chameleon_Timeout = (status_flags & 0x02) ? true : false;
  status_read = !decode.Chameleon_I2C_Missing;
  probe_fault = status_read && (module_status & 0x01) && !(module_status & 0x02);
  decode.Chameleon_Temp_Fault = ((status_flags & 0x04) || probe_fault) ? true : false;
  decode.Chameleon_ID_Fault = ((status_flags & 0x08) || probe_fault) ? true : false;
  decode.Chameleon_Data_Invalid = (decode.Chameleon_I2C_Missing || decode.Chameleon_Timeout ||
    (ref_read && (ref_ohm < 9500 || ref_ohm > 10500))) ? true : false;
  decode.Chameleon_Module_Status = module_status;
  decode.Chameleon_Ref_Ohm = ref_read ? ref_ohm : "NULL";
  decode.Chameleon_Ref_OK = ref_read ? (ref_ohm >= 9980 && ref_ohm <= 10020) : "NULL";

  for(i = 0; i < 3; i++) {
    comp = readUInt24BE(bytes, 12 + 3 * i);
    raw = readUInt24BE(bytes, 21 + 3 * i);
    open = ((status_flags & (0x10 << i)) || comp >= open_ohm || raw >= open_ohm) ? true : false;
    decode["Chameleon_CH" + (i + 1) + "_Open"] = open;
    decode["Chameleon_R" + (i + 1) + "_Ohm_Comp"] = (decode.Chameleon_Data_Invalid || open) ? "NULL" : comp;
    decode["Chameleon_R" + (i + 1) + "_Ohm_Raw"] = (decode.Chameleon_Data_Invalid || open) ? "NULL" : raw;
  }

  if(decode.Chameleon_Data_Invalid || decode.Chameleon_Temp_Fault || soil_temp_c_x100 == -12700)
    decode.Chameleon_TempC = "NULL";
  else
    decode.Chameleon_TempC = parseFloat((soil_temp_c_x100 / 100).toFixed(2));
  decode.Chameleon_Array_ID = (decode.Chameleon_Data_Invalid || decode.Chameleon_ID_Fault) ? "NULL" : bytesToHex(bytes, 30, 8);
}

// WATERMARK profile 3 (FPort 11): raw fields only, for ChirpStack's event view.
// The edge decodes these bytes itself (osi-watermark-helper parseProfile3);
// scripts/verify-lsn50-watermark-codec.js pins the two to the same answers.
function decodeWatermarkProfile3(bytes) {
  if (!bytes || bytes.length != 27) return { Watermark_Error: "length" };
  if (bytes[0] != 0xA2) return { Watermark_Error: "tag" };
  if (bytes[1] != 3) return { Watermark_Error: "profile" };
  var status = bytes[8];
  if (status & 0xF0) return { Watermark_Error: "reserved_status_bits" };
  if ((status & 0x03) == 0x03) return { Watermark_Error: "reserved_source" };
  if ((bytes[9] & 0xC0) || (bytes[18] & 0xC0)) return { Watermark_Error: "reserved_flag_bits" };
  var soil = readInt16BE(bytes, 4);
  var die = readInt16BE(bytes, 6);
  function probe(o) {
    return {
      flags: bytes[o],
      fwd_early: readUInt16BE(bytes, o + 1),
      fwd: readUInt16BE(bytes, o + 3),
      rev_early: readUInt16BE(bytes, o + 5),
      rev: readUInt16BE(bytes, o + 7)
    };
  }
  return {
    Node_type: "LSN50_WATERMARK",
    Watermark_Profile: 3,
    Supply_mV: readUInt16BE(bytes, 2),
    Soil_Temp_C: soil == -32768 ? "NULL" : soil / 100,
    Soil_Temp_Source: status & 0x03,
    DS18B20_Failed: (status & 0x04) ? 1 : 0,
    Die_Temp_C: die == -32768 ? "NULL" : die / 100,
    Die_Temp_Valid: (status & 0x08) ? 0 : 1,
    Probe_1: probe(9),
    Probe_2: probe(18)
  };
}

function Decode(fPort, bytes, variables) {
//LSN50 Decode   
if(fPort==0x02)
{
  var decode = {};
  var mode=(bytes[6] & 0x7C)>>2;
  
  decode.Digital_IStatus= (bytes[6] & 0x02)? "H":"L";
  
  if(mode!=2)
  {
    decode.BatV= (bytes[0]<<8 | bytes[1])/1000;
    if((bytes[2]==0x7f)&&(bytes[3]==0xff))
      decode.TempC1= "NULL";
    else
      decode.TempC1= parseFloat(((bytes[2]<<24>>16 | bytes[3])/10).toFixed(1));
    if(mode!=8)
      decode.ADC_CH0V= (bytes[4]<<8 | bytes[5])/1000;
  }
  
  if((mode!=5)&&(mode!=6))
  {
  	decode.EXTI_Trigger= (bytes[6] & 0x01)? "TRUE":"FALSE";
    decode.Door_status= (bytes[6] & 0x80)? "CLOSE":"OPEN";
  }
  
  if(mode=='0')
  {
    decode.Work_mode="IIC";
    if((bytes[9]<<8 | bytes[10])===0)
      decode.Illum= (bytes[7]<<8 | bytes[8]);
    else 
    {
      if(((bytes[7]==0x7f)&&(bytes[8]==0xff))||((bytes[7]==0xff)&&(bytes[8]==0xff)))
        decode.TempC_SHT= "NULL";
      else
        decode.TempC_SHT= parseFloat(((bytes[7]<<24>>16 | bytes[8])/10).toFixed(1));
  
      if((bytes[9]==0xff)&&(bytes[10]==0xff))
        decode.Hum_SHT= "NULL";
      else
        decode.Hum_SHT= parseFloat(((bytes[9]<<8 | bytes[10])/10).toFixed(1));
    }
  }
  else if(mode=='1')
  {
    decode.Work_mode="Distance";

    if((bytes[7]===0x00)&&(bytes[8]===0x00))
      decode.Distance_cm= "NULL";
    else
      decode.Distance_cm= parseFloat(((bytes[7]<<8 | bytes[8])/10).toFixed(1));
        
    if(!((bytes[9]==0xff)&&(bytes[10]==0xff)))
      decode.Distance_signal_strength= (bytes[9]<<8 | bytes[10]);
  }
  else if(mode=='2')
  {
    decode.Work_mode="3ADC+IIC";
    decode.ADC_CH0V= (bytes[0]<<8 | bytes[1])/1000;
    decode.ADC_CH1V= (bytes[2]<<8 | bytes[3])/1000;
    decode.ADC_CH4V= (bytes[4]<<8 | bytes[5])/1000;
    if(isChameleonV3Frame(bytes))
    {
      decode.BatV= bytes[7]/10;
      decodeChameleonV3(decode, bytes);
    }
    else if(isChameleonV2Frame(bytes))
    {
      decode.BatV= bytes[7]/10;
      decodeChameleonV2(decode, bytes);
    }
    else if(isChameleonV1Frame(bytes))
    {
      decode.BatV= bytes[7]/10;
      decodeChameleonV1(decode, bytes);
    }
    else
    {
      decode.BatV= bytes[11]/10;
      if((bytes[9]<<8 | bytes[10])===0)
        decode.Illum= (bytes[7]<<8 | bytes[8]);
      else
      {
        if(((bytes[7]==0x7f)&&(bytes[8]==0xff))||((bytes[7]==0xff)&&(bytes[8]==0xff)))
          decode.TempC_SHT= "NULL";
        else
          decode.TempC_SHT= parseFloat(((bytes[7]<<24>>16 | bytes[8])/10).toFixed(1));

        if((bytes[9]==0xff)&&(bytes[10]==0xff))
          decode.Hum_SHT= "NULL";
        else
          decode.Hum_SHT= parseFloat(((bytes[9]<<8 | bytes[10])/10).toFixed(1));
      }
    }
  }
  else if(mode=='3')
  {
    decode.Work_mode="3DS18B20";
    if((bytes[7]==0x7f)&&(bytes[8]==0xff))
      decode.TempC2= "NULL";
    else  
      decode.TempC2= parseFloat(((bytes[7]<<24>>16 | bytes[8])/10).toFixed(1));
      
    if((bytes[9]==0x7f)&&(bytes[10]==0xff))
      decode.TempC3= "NULL";  
    else
      decode.TempC3= parseFloat(((bytes[9]<<24>>16 | bytes[10])/10).toFixed(1));
  }
  else if(mode=='4')
  {
    decode.Work_mode="Weight";
    decode.Weight= (bytes[9]<<24 | bytes[10]<<16 | bytes[7]<<8 | bytes[8]);
  }
  else if(mode=='5')
  {
    decode.Work_mode="1Count";
    decode.Count= (bytes[7]<<24 | bytes[8]<<16 | bytes[9]<<8 | bytes[10])>>>0;
  }
  else if(mode=='6')
  {
    decode.Work_mode="3Interrupt";
    decode.EXTI1_Trigger= (bytes[6] & 0x01)? "TRUE":"FALSE";  
    decode.EXTI1_Status= (bytes[6] & 0x80)? "CLOSE":"OPEN"; 
    decode.EXTI2_Trigger= (bytes[7] & 0x10)? "TRUE":"FALSE";
    decode.EXTI2_Status= (bytes[7] & 0x01)? "CLOSE":"OPEN"; 
    decode.EXTI3_Trigger= (bytes[8] & 0x10)? "TRUE":"FALSE";
    decode.EXTI3_Status= (bytes[8] & 0x01)? "CLOSE":"OPEN";
  }
  else if(mode=='7')
  {
    decode.Work_mode="3ADC+1DS18B20";
    decode.ADC_CH1V= (bytes[7]<<8 | bytes[8])/1000;
    decode.ADC_CH4V= (bytes[9]<<8 | bytes[10])/1000;  
  }
  else if(mode=='8')
  {
    decode.Work_mode="3DS18B20+2Count";
    if((bytes[4]==0x7f)&&(bytes[5]==0xff))
      decode.TempC2= "NULL";
    else  
      decode.TempC2= parseFloat(((bytes[4]<<24>>16 | bytes[5])/10).toFixed(1));
      
    if((bytes[7]==0x7f)&&(bytes[8]==0xff))
      decode.TempC3= "NULL";  
    else
      decode.TempC3= parseFloat(((bytes[7]<<24>>16 | bytes[8])/10).toFixed(1));
      
    decode.Count1= (bytes[9]<<24 | bytes[10]<<16 | bytes[11]<<8 | bytes[12])>>>0;
    decode.Count2= (bytes[13]<<24 | bytes[14]<<16 | bytes[15]<<8 | bytes[16])>>>0;
  }
  decode.Node_type="LSN50";
  if(bytes.length!=1)
    return decode;
  }
  
  else if(fPort==5)
  {
  	var freq_band;
  	var sub_band;
  	
    if(bytes[0]==0x01)
        freq_band="EU868";
  	else if(bytes[0]==0x02)
        freq_band="US915";
  	else if(bytes[0]==0x03)
        freq_band="IN865";
  	else if(bytes[0]==0x04)
        freq_band="AU915";
  	else if(bytes[0]==0x05)
        freq_band="KZ865";
  	else if(bytes[0]==0x06)
        freq_band="RU864";
  	else if(bytes[0]==0x07)
        freq_band="AS923";
  	else if(bytes[0]==0x08)
        freq_band="AS923_1";
  	else if(bytes[0]==0x09)
        freq_band="AS923_2";
  	else if(bytes[0]==0x0A)
        freq_band="AS923_3";
  	else if(bytes[0]==0x0F)
        freq_band="AS923_4";
  	else if(bytes[0]==0x0B)
        freq_band="CN470";
  	else if(bytes[0]==0x0C)
        freq_band="EU433";
  	else if(bytes[0]==0x0D)
        freq_band="KR920";
  	else if(bytes[0]==0x0E)
        freq_band="MA869";
  	
    if(bytes[1]==0xff)
      sub_band="NULL";
	  else
      sub_band=bytes[1];

	  var firm_ver= (bytes[2]&0x0f)+'.'+(bytes[3]>>4&0x0f)+'.'+(bytes[3]&0x0f);
	  
	  var tdc_time= bytes[4]<<16 | bytes[5]<<8 | bytes[6];
	  
  	return {
      FIRMWARE_VERSION:firm_ver,
      FREQUENCY_BAND:freq_band,
      SUB_BAND:sub_band,
      TDC_sec:tdc_time,
  	}
  }

  else if(fPort==11)
  {
    return decodeWatermarkProfile3(bytes);
  }
}
