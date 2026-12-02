#include <stddef.h>
#include <stdint.h>
#include <mach-o/getsect.h>
#include <mach-o/loader.h>

extern const struct mach_header_64 __dso_handle;

void *llgo_corov2_data_section_range(const char *sectname, uintptr_t *out_size) {
    unsigned long sz = 0;
    uint8_t *sec = getsectiondata(&__dso_handle, "__DATA", sectname, &sz);
    if (out_size != NULL) {
        *out_size = (uintptr_t)sz;
    }
    return (void *)sec;
}

void *llgo_corov2_noptrbss_range(uintptr_t *out_size) {
    return llgo_corov2_data_section_range("__llgo_noptrbss", out_size);
}
