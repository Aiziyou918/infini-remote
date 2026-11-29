#include <stddef.h>
#include <stdint.h>

enum ir_capture_status {
    IR_CAPTURE_OK,
    IR_CAPTURE_UNSUPPORTED,
    IR_CAPTURE_NO_SESSION,
    IR_CAPTURE_PERMISSION,
    IR_CAPTURE_NOT_FOUND,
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
    double scale;
    uint32_t window_id;
    int window_pid;
};

enum ir_capture_status ir_screen_status(void);
struct ir_capture_result ir_capture(const char *title, int max_width, int jpeg);
void ir_capture_free(struct ir_capture_result result);
void ir_run_app(void);
void ir_stop_app(void);
int ir_show_usage(uintptr_t handle);
void ir_hide_usage(void);
int ir_usage_visible(void);
