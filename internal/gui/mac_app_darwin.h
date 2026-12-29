#pragma once
#include <stdint.h>

int ir_is_mac_app(void);
void ir_mac_app_error(const char *message);

#ifdef __OBJC__
enum ir_menu_action { IRMenuPause, IRMenuResume, IRMenuReturn, IRMenuEnd };
void ir_menu_start(void);
void ir_menu_update(uintptr_t handle, NSInteger hold, BOOL input);
void ir_menu_stop(void);
BOOL ir_menu_at(NSPoint point);
void ir_menu_command(uintptr_t handle, enum ir_menu_action action);
#endif
