#include <stddef.h>

typedef struct {
    int count;
} Record;

__attribute__((deprecated("use receive"))) static int old_read(void) { return 0; }

/** @deprecated */
static int old_format(void) { return 0; }

static void receive(int fd) {
    char data[16];
    recv(fd, data, sizeof(data), 0);
}

static void on_request(void) {}

__attribute__((visibility("default"))) int public_api(void) { return 1; }

static int label(void) {
    const char *note = "@deprecated recv";
    return note[0];
}

int main(void) {
    mg_http_listen(0, "localhost", on_request, 0);
    return 0;
}
