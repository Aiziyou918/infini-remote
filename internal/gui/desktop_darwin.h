#pragma once

#include <stddef.h>
#include <stdint.h>

enum ir_capture_status {
    IR_CAPTURE_OK,
    IR_CAPTURE_UNSUPPORTED,
    IR_CAPTURE_NO_SESSION,
    IR_CAPTURE_PERMISSION,
    IR_CAPTURE_NOT_FOUND,
    IR_CAPTURE_AMBIGUOUS,
    IR_CAPTURE_FAILED,
};

struct ir_capture_result {
    enum ir_capture_status status;
    char *error;
    char *title;
    void *data;
    size_t size;
    int x, y, width, height;
    int image_width, image_height;
    int jpeg_quality;
    double scale;
    uint32_t window_id;
    int window_pid;
    int window_x, window_y, window_width, window_height;
    int window_minimized;
    struct ir_desktop_window *desktop_windows;
    size_t desktop_window_count;
};

enum ir_capture_status ir_screen_status(void);
struct ir_capture_result ir_capture(const char *title, int max_width, int jpeg_quality, size_t byte_limit);
void ir_capture_free(struct ir_capture_result result);
void ir_run_app(void);
void ir_stop_app(void);
int ir_show_usage(uintptr_t handle);
void ir_update_usage(const char *activity, const void *image, size_t size, uint64_t version,
                     int watching, int hold, double marker_x, double marker_y, uint32_t window_id, int window_pid);
void ir_hide_usage(void);
void ir_refresh_usage(void);
int ir_usage_visible(void);
int ir_usage_active(void);
int ir_desktop_fullscreen(void);
int ir_desktop_session_active(void);
void ir_set_shared_desktop(int enabled);
int ir_desktop_is_isolated(void);
uint64_t ir_desktop_generation(void);
void ir_desktop_changed(void);
int ir_secure_input_enabled(void);
int ir_foreground_keeps_display_awake(void);
int ir_input_idle_for(double seconds);
int ir_usage_button_at(int x, int y);
int ir_set_usage_deadline(double unix_time);
#ifdef __OBJC__
@class NSSet;
@class NSArray;
NSSet *ir_usage_window_ids(void);
NSArray *ir_ordered_ax_windows(int pid);
CGRect ir_visible_window_bounds(uint32_t window_id, int pid);
#endif

enum ir_action_status {
    IR_ACTION_OK,
    IR_ACTION_STALE,
    IR_ACTION_UNSUPPORTED,
    IR_ACTION_PERMISSION,
    IR_ACTION_BUSY,
    IR_ACTION_UNVERIFIED,
};

struct ir_target_window {
    uint32_t id;
    int pid, x, y, width, height;
};

struct ir_desktop_window {
    struct ir_target_window target;
    char *title;
};

enum ir_ax_action {
    IR_AX_PRESS,
    IR_AX_SET_TEXT,
};

struct ir_window_bounds { double x, y, width, height; };
struct ir_window_placement {
    struct ir_window_bounds original, maximized;
    int changed;
};

int ir_ax_trusted(void);
struct ir_capture_result ir_ax_find_window(const char *title);
char *ir_ax_controls(struct ir_target_window target, const char *title);
enum ir_action_status ir_ax_apply(struct ir_target_window target, const char *title, const char *reference, enum ir_ax_action action, const char *text, int apply, uintptr_t guard);
enum ir_action_status ir_ax_window_action(struct ir_target_window target, const char *title, int maximize, int apply,
                                         struct ir_window_placement *placement);
int ir_window_valid(struct ir_target_window target);
int ir_window_minimized(struct ir_target_window target, const char *title);
int ir_find_minimized_window(const char *title, int exact_only, struct ir_capture_result *capture);
int ir_window_at(struct ir_target_window target, const char *title, int x, int y);
int ir_keyboard_target(struct ir_target_window target, const char *title);
int ir_frontmost_pid(void);
enum ir_action_status ir_focus_target(struct ir_target_window target, const char *title);
void *ir_ax_editable_at(struct ir_target_window target, const char *title, int x, int y, int multiline);
void *ir_ax_expected_text(struct ir_target_window target, const char *title, const char *text, int multiline, void *previous);
int ir_ax_text_target(struct ir_target_window target, const char *title, void *expected);
int ir_ax_verify_text(struct ir_target_window target, const char *title, void *expected, int *matching);
void ir_ax_free_text(void *expected);

enum ir_input_permission {
    IR_LISTEN_PERMISSION = 1,
    IR_POST_PERMISSION = 2,
};

enum ir_mouse_action {
    IR_MOUSE_MOVE,
    IR_MOUSE_CLICK,
    IR_MOUSE_DOUBLE_CLICK,
    IR_MOUSE_RIGHT_CLICK,
    IR_MOUSE_SCROLL,
};

enum ir_monitor_state {
    IR_MONITOR_OFF,
    IR_MONITOR_WAITING,
    IR_MONITOR_ACTIVE,
    IR_MONITOR_RESTORING,
    IR_MONITOR_HUMAN,
    IR_MONITOR_FAILED,
};

int ir_input_permissions(void);
int ir_input_idle(void);
int ir_start_input_monitor(void);
int ir_interrupt_input(void);
int ir_arm_input_monitor(uintptr_t handle);
enum ir_monitor_state ir_get_monitor_state(void);
int ir_activate_input_app(int pid, enum ir_monitor_state required_state);
enum ir_monitor_state ir_stop_input_monitor(int *focus_failed);
int ir_emit_mouse(enum ir_mouse_action action, int x, int y, int scroll);
int ir_pointer_at(int x, int y);
int ir_emit_key(uint16_t key, uint64_t flags, const uint16_t *text, size_t length);
void ir_note_activation(int pid);

void *ir_watch_desktop_changes(int pid, uintptr_t handle);
void ir_stop_desktop_changes(void *watch);
