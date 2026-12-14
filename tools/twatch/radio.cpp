#include <RadioLib.h>
#include <cstdio>

int main() {
  SX1262 radio(nullptr); // pure packet calculations, no SPI access
  for (unsigned sf = 7; sf <= 12; sf++) {
    DataRate_t dr = {};
    dr.lora.spreadingFactor = sf;
    dr.lora.bandwidth = 125;
    dr.lora.codingRate = 5;
    for (unsigned up = 0; up <= 1; up++) {
      PacketConfig_t pc = {};
      pc.lora.preambleLength = 8;
      pc.lora.crcEnabled = up;
      pc.lora.ldrOptimize = sf >= 11;
      for (unsigned n = 1; n <= 51; n++) {
        auto us = radio.calculateTimeOnAir(RADIOLIB_MODEM_LORA, dr, pc, n + 13);
        printf("%u %u %u %lu\n", sf, up, n, (unsigned long)us);
      }
    }
  }
}
