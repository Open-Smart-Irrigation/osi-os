#pragma once
#include "WatchClient.h"

WatchClient client;
lv_obj_t *body, *buttons[4], *labels[4];

void render() {
  lv_label_set_text(body, client.text);
  for (unsigned i = 0; i < 4; i++) {
    lv_label_set_text(labels[i], client.keys[i]);
    lv_obj_set_hidden(buttons[i], !*client.keys[i]);
  }
}

void createScreen(lv_event_cb_t clicked) {
  lv_obj_t *root = lv_screen_active();
  lv_obj_set_style_bg_color(root, lv_color_hex(0x0b2126), 0);
  lv_obj_set_style_text_color(root, lv_color_hex(0xe0f9ed), 0);
  lv_obj_set_style_text_font(root, &lv_font_montserrat_22, 0);
  lv_obj_t *title = lv_label_create(root);
  lv_label_set_text(title, "OSI   /   SIMULATION");
  lv_obj_align(title, LV_ALIGN_TOP_MID, 0, 22);
  body = lv_label_create(root);
  lv_obj_align(body, LV_ALIGN_TOP_MID, 0, 67);
  for (unsigned i = 0; i < 4; i++) {
    buttons[i] = lv_button_create(root);
    lv_obj_set_size(buttons[i], 174, 58);
    lv_obj_set_pos(buttons[i], 24 + (i % 2) * 188, 342 + (i / 2) * 70);
    lv_obj_set_style_bg_color(buttons[i], lv_color_hex(i == 3 ? 0x216653 : 0x284956), 0);
    labels[i] = lv_label_create(buttons[i]);
    lv_obj_center(labels[i]);
    lv_obj_add_event_cb(buttons[i], clicked, LV_EVENT_CLICKED,
                        reinterpret_cast<void *>(uintptr_t(i)));
  }
  render();
}
