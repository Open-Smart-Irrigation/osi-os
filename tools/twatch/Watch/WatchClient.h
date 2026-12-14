#pragma once
#include <stdint.h>
#include <ctype.h>
#include <stdio.h>
#include <string.h>

// UI and application packets shared by the native test runner and the Ultra.
// All times are UTC minutes. This bench is a single synthetic session.
struct WatchClient {
  enum Screen { Home, Overview, Detail, History, Edit, Waiting, Receipt };
  Screen screen = Home;
  char text[512] = "OSI   /   Synthetic farm\n\nSelect Read to begin";
  const char *keys[4] = {"Read", "", "", ""};
  uint8_t request[16] = {}, data[36] = {};
  unsigned length = 0, count = 0, selected = 0, delayMinutes = 30, duration = 10;
  // Keep one complete page. The gateway may always fall back to a full snapshot.
  uint8_t pageCache[24] = {};
  unsigned pageBytes = 0;
  uint16_t sequence = 0;
  bool weekly = false;

  static uint32_t read32(const uint8_t *p) {
    return p[0] | (uint32_t(p[1]) << 8) | (uint32_t(p[2]) << 16) | (uint32_t(p[3]) << 24);
  }
  static void write32(uint8_t *p, uint32_t value) {
    for (int i = 0; i < 4; i++)
      p[i] = uint8_t(value >> (8 * i));
  }
  static const char *value(uint8_t k, char *buf) {
    if (k == 255)
      return "--";
    if (k == 254)
      return ">253";
    snprintf(buf, 5, "%u", unsigned(k));
    return buf;
  }
  void buttons(const char *a, const char *b = "", const char *c = "", const char *d = "") {
    keys[0] = a;
    keys[1] = b;
    keys[2] = c;
    keys[3] = d;
  }
  void summary() {
    screen = Overview;
    unsigned page = data[3] & 7;
    snprintf(text, sizeof text, "Soil tension   /   page %u\n", page + 1);
    for (unsigned i = 0; i < count; i++) {
      char buf[5];
      unsigned flags = data[9 + i * 2];
      size_t used = strlen(text);
      snprintf(text + used, sizeof text - used, "\n%s %02u   %s kPa%s%s", i == selected ? ">" : " ",
               page * 8 + i + 1, value(data[8 + i * 2], buf), flags & 1 ? "  old" : "",
               flags & 2 ? "  plan" : "");
    }
    buttons("Select", "Open", data[3] & 128 ? "Next page" : "First page", "Refresh");
  }
  void details() {
    screen = Detail;
    char a[5], b[5], c[5];
    uint32_t next = read32(data + 14);
    snprintf(text, sizeof text,
             "Plot %u   /   kPa%s\n\n15 cm   %s\n30 cm   %s\n60 cm   %s\n\nWeekly plans   %u",
             data[3] + 1, data[11] & 1 ? "   OLD" : "", value(data[8], a), value(data[9], b),
             value(data[10], c), data[19]);
    if (next) {
      size_t used = strlen(text);
      snprintf(text + used, sizeof text - used, "\nOnce %02u:%02u UTC, %u min", next / 60 % 24,
               next % 60, data[18]);
    }
    buttons("Overview", "7 days", "Once", "Weekly");
  }
  void edit() {
    screen = Edit;
    uint32_t when = weekly ? delayMinutes : read32(data + 4) + delayMinutes;
    snprintf(text, sizeof text,
             "Review   /   Plot %u\n\n%s\n%02u:%02u UTC%s\n%u minutes\n\nSimulation only",
             data[3] + 1, weekly ? "Mon, Wed, Fri" : "One time", when / 60 % 24, when % 60,
             weekly ? "" : (when / 1440 > read32(data + 4) / 1440 ? " tomorrow" : " today"),
             duration);
    buttons("Cancel", "Start +30", "+5 min run", "Confirm");
  }
  void send(uint8_t op, uint8_t slot) {
    ++sequence;
    request[0] = op;
    request[1] = uint8_t(sequence);
    request[2] = uint8_t(sequence >> 8);
    request[3] = slot;
    length = op == 4 ? 16 : 4;
    if (op == 1 && pageBytes && (pageCache[3] & 7) == slot) {
      memcpy(request + 4, pageCache + 1, 2);
      length = 6;
    }
    if (op == 4) {
      memcpy(request + 4, data + 12, 2);
      memcpy(request + 6, data + 4, 4);
      write32(request + 10, weekly ? delayMinutes : read32(data + 4) + delayMinutes);
      request[14] = duration;
      request[15] = weekly ? 42 : 0;
    }
    screen = Waiting;
    snprintf(text, sizeof text, "%s\n\nWaiting for gateway",
             op == 4 ? "Schedule unconfirmed" : "Reading farm");
    buttons("Retry", op == 4 ? "" : "Home");
  }
  // A retry sends the original bytes, including its original scheduled time.
  bool tap(unsigned k) {
    if (k >= 4 || !keys[k][0])
      return false;
    switch (screen) {
    case Waiting:
      if (k == 0)
        return true;
      send(1, 0);
      break;
    case Home:
    case Receipt:
      send(1, 0);
      break;
    case Overview:
      if (!k) {
        selected = (selected + 1) % count;
        summary();
        return false;
      }
      if (k == 1)
        send(2, (data[3] & 7) * 8 + selected);
      else if (k == 2)
        send(1, data[3] & 128 ? (data[3] & 7) + 1 : 0);
      else
        send(1, data[3] & 7);
      break;
    case Detail:
      if (k >= 2) {
        weekly = k == 3;
        delayMinutes = weekly ? 360 : 30;
        duration = 10;
        edit();
        return false;
      }
      if (k)
        send(3, data[3]);
      else
        send(1, data[3] / 8);
      break;
    case History:
      send(2, data[3]);
      break;
    case Edit:
      if (!k) {
        details();
        return false;
      }
      if (k == 1) {
        delayMinutes = (delayMinutes + 30) % 1440;
        if (!weekly && !delayMinutes)
          delayMinutes = 30;
        edit();
        return false;
      }
      if (k == 2) {
        duration = duration == 60 ? 5 : duration + 5;
        edit();
        return false;
      }
      send(4, data[3]);
      break;
    }
    return true;
  }
  bool receive(const uint8_t *p, unsigned n) {
    if (screen != Waiting || n < 8 || n > sizeof data || memcmp(p, request, 3))
      return false;
    uint8_t rebuilt[24];
    if (p[0] == 1 && !(p[3] & 0x78)) {
      // A zero count carries a change mask. Check every byte before touching the cache.
      if (length != 6 || !pageBytes || n < 9 || n >= pageBytes || p[3] != (pageCache[3] & 0x87) ||
          memcmp(request + 4, pageCache + 1, 2))
        return false;
      memcpy(rebuilt, pageCache, pageBytes);
      memcpy(rebuilt, p, 8);
      rebuilt[3] = pageCache[3];
      unsigned offset = 9;
      for (unsigned i = 0; i < 8; i++) {
        if (!(p[8] & (1u << i)))
          continue;
        if (10 + i * 2 > pageBytes || offset + 2 > n)
          return false;
        memcpy(rebuilt + 8 + 2 * i, p + offset, 2);
        offset += 2;
      }
      if (offset != n)
        return false;
      p = rebuilt;
      n = pageBytes;
    }
    if (p[0] == 1) {
      if ((p[3] & 7) != request[3] || n != 8u + 2u * ((p[3] >> 3) & 15) || n < 10 || n > 24 ||
          ((p[3] & 128) && n != 24))
        return false;
    } else if (p[3] != request[3] || (p[0] == 2 && n != 20 && (n != 14 || (p[11] & 2))) ||
               (p[0] == 3 && n != 36) || (p[0] == 4 && (n != 9 || p[8] > 3)))
      return false;
    memset(data, 0, sizeof data);
    memcpy(data, p, n);
    if (p[0] == 1) {
      memcpy(pageCache, p, n);
      pageBytes = n;
      count = (n - 8) / 2;
      selected = 0;
      summary();
    }
    if (p[0] == 2)
      details();
    if (p[0] == 3) {
      screen = History;
      snprintf(text, sizeof text, "Plot %u   /   6h mean kPa\nOldest first, 4 per day", p[3] + 1);
      for (int i = 0; i < 28; i++) {
        char buf[5];
        size_t used = strlen(text);
        snprintf(text + used, sizeof text - used, "%s%4s", i % 4 ? "   " : "\n",
                 value(p[8 + i], buf));
      }
      buttons("Back");
    }
    if (p[0] == 4) {
      screen = Receipt;
      const char *result[] = {"Saved in test database\nDelivery unverified",
                              "Plan changed. Refresh.", "Request expired.", "Schedule rejected."};
      snprintf(text, sizeof text, "Plot %u\n\n%s", p[3] + 1, result[p[8]]);
      buttons("Overview");
    }
    return true;
  }
};

// A damaged serial line is discarded through its terminator.
struct SerialReply {
  uint8_t packet[36] = {};
  unsigned digits = 0;
  bool feed(int ch, WatchClient &client) {
    if (ch == '\r')
      return false;
    if (ch == '\n') {
      unsigned n = digits;
      digits = 0;
      return n <= 72 && !(n % 2) && client.receive(packet, n / 2);
    }
    if (digits >= 72 || !isxdigit(ch)) {
      digits = 73;
      return false;
    }
    unsigned v = isdigit(ch) ? ch - '0' : tolower(ch) - 'a' + 10;
    if (digits % 2)
      packet[digits / 2] |= v;
    else
      packet[digits / 2] = v << 4;
    digits++;
    return false;
  }
};
