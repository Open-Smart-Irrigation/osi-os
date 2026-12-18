#include <lvgl.h>
#include "Watch/Screen.h"
#include <cassert>
#include <cstdio>

static void check() {
  render();
  lv_obj_update_layout(lv_screen_active());
  lv_area_t box;
  lv_obj_get_coords(body, &box);
  printf("screen %d  bounds %d,%d to %d,%d\n", int(client.screen), box.x1, box.y1, box.x2, box.y2);
  fflush(stdout);
  assert(box.x1 >= 0 && box.x2 < 410 && box.y2 < 342);
  for (int i = 0; i < 4; i++) {
    if (!*client.keys[i])
      continue;
    lv_area_t label, button;
    lv_obj_get_coords(labels[i], &label);
    lv_obj_get_coords(buttons[i], &button);
    assert(label.x1 >= button.x1 && label.x2 <= button.x2 && label.y1 >= button.y1 &&
           label.y2 <= button.y2);
  }
}
int main() {
  lv_init();
  lv_display_create(410, 502);
  createScreen([](lv_event_t *e) { client.tap(uintptr_t(lv_event_get_user_data(e))); });
  check();
  auto click = [](int k) {
    lv_obj_send_event(buttons[k], LV_EVENT_CLICKED, nullptr);
    check();
  };
  click(0);
  uint8_t frame[36] = {1, 1, 0, 64};
  for (int i = 8; i < 24; i += 2) {
    frame[i] = 254;
    frame[i + 1] = 3;
  }
  assert(client.receive(frame, 24));
  check();
  click(1);
  frame[0] = 2;
  frame[1] = 2;
  frame[3] = 0;
  assert(client.receive(frame, 20));
  check();
  click(2);
  click(0);
  click(3);
  click(0);
  click(1);
  frame[0] = 3;
  frame[1] = 3;
  memset(frame + 8, 254, 28);
  assert(client.receive(frame, 36));
  check();
  click(0);
  frame[0] = 2;
  frame[1] = 4;
  assert(client.receive(frame, 20));
  check();
  click(2);
  click(3);
  frame[0] = 4;
  frame[1] = 5;
  frame[8] = 0;
  assert(client.receive(frame, 9));
  check();
  puts("LVGL 410x502 layout passed");
}
