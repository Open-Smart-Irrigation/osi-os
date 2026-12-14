#include <LilyGoLib.h>
#include <LV_Helper.h>
#include "Screen.h"

void clicked(lv_event_t *e) {
  unsigned k = uintptr_t(lv_event_get_user_data(e));
  if (client.tap(k)) {
    Serial.print("OSI ");
    for (unsigned i = 0; i < client.length; i++)
      Serial.printf("%02x", client.request[i]);
    Serial.println();
  }
  render();
}

void setup() {
  Serial.begin(115200);
  instance.begin();
  beginLvglHelper(instance);
  createScreen(clicked);
}

void loop() {
  static SerialReply reply;
  while (Serial.available()) {
    if (reply.feed(Serial.read(), client))
      render();
  }
  lv_timer_handler();
  delay(5);
}
