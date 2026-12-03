#include <stddef.h>
#include <stdint.h>
#include <string.h>
#include <mach-o/dyld.h>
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

typedef struct {
    uintptr_t lo;
    uintptr_t hi;
} llgo_corov2_addr_range_t;

static int llgo_corov2_is_sys_dylib_path(const char *name) {
    if (name == NULL) {
        return 0;
    }
    return strncmp(name, "/System/Library/", 16) == 0 || strncmp(name, "/usr/lib/", 9) == 0;
}

// Collect coalesced [lo, hi) writable data ranges (__DATA and __DATA_DIRTY)
// belonging strictly to Apple dyld-shared-cache system libraries under
// /System/Library/ and /usr/lib/. The main executable, Homebrew libraries,
// and any user/CGO dylibs are never excluded and act as hard barriers against
// range coalescing.
size_t llgo_corov2_sys_dylib_root_ranges(uintptr_t *out_pairs, size_t max_pairs) {
    if (out_pairs == NULL || max_pairs == 0) {
        return 0;
    }
    llgo_corov2_addr_range_t sys[2048];
    llgo_corov2_addr_range_t nonsys[256];
    size_t n_sys = 0;
    size_t n_nonsys = 0;
    int nonsys_overflow = 0;

    uint32_t count = _dyld_image_count();
    for (uint32_t i = 0; i < count; i++) {
        const struct mach_header_64 *mh = (const struct mach_header_64 *)_dyld_get_image_header(i);
        if (mh == NULL || mh->magic != MH_MAGIC_64) {
            continue;
        }
        const char *name = _dyld_get_image_name(i);
        int is_sys = (mh != &__dso_handle) &&
                     ((mh->flags & MH_DYLIB_IN_CACHE) != 0) &&
                     llgo_corov2_is_sys_dylib_path(name);
        intptr_t slide = _dyld_get_image_vmaddr_slide(i);
        const uint8_t *p = (const uint8_t *)(mh + 1);
        for (uint32_t c = 0; c < mh->ncmds; c++) {
            const struct load_command *lc = (const struct load_command *)p;
            if (lc->cmd == LC_SEGMENT_64) {
                const struct segment_command_64 *seg = (const struct segment_command_64 *)p;
                if (seg->vmsize > 0) {
                    uintptr_t lo = (uintptr_t)((intptr_t)seg->vmaddr + slide);
                    uintptr_t hi = lo + (uintptr_t)seg->vmsize;
                    if (hi > lo) {
                        if (!is_sys) {
                            if (n_nonsys < 256) {
                                nonsys[n_nonsys].lo = lo;
                                nonsys[n_nonsys].hi = hi;
                                n_nonsys++;
                            } else {
                                nonsys_overflow = 1;
                            }
                        } else if (strcmp(seg->segname, "__DATA") == 0 ||
                                   strcmp(seg->segname, "__DATA_DIRTY") == 0) {
                            if (n_sys < 2048) {
                                sys[n_sys].lo = lo;
                                sys[n_sys].hi = hi;
                                n_sys++;
                            }
                        }
                    }
                }
            }
            p += lc->cmdsize;
        }
    }
    if (n_sys == 0) {
        return 0;
    }

    // Insertion sort by lo (n_sys is small and already nearly ordered in dyld cache).
    for (size_t i = 1; i < n_sys; i++) {
        llgo_corov2_addr_range_t key = sys[i];
        size_t j = i;
        while (j > 0 && sys[j - 1].lo > key.lo) {
            sys[j] = sys[j - 1];
            j--;
        }
        sys[j] = key;
    }

    // Coalesce overlapping/adjacent ranges and small intra-shared-cache gaps
    // (<= 4 MiB) that contain no non-system image segment, keeping BDWGC's
    // static-root exclusion table compact (~12 entries). If non-system segments
    // overflowed our local barrier list, only coalesce strictly contiguous ranges.
    const uintptr_t max_gap = (uintptr_t)(4u << 20);
    size_t n_out = 0;
    for (size_t i = 0; i < n_sys; i++) {
        uintptr_t lo = sys[i].lo;
        uintptr_t hi = sys[i].hi;
        if (n_out > 0) {
            uintptr_t prev_hi = out_pairs[2 * (n_out - 1) + 1];
            int merge = 0;
            if (lo <= prev_hi) {
                merge = 1;
            } else if (!nonsys_overflow && lo - prev_hi <= max_gap) {
                merge = 1;
                for (size_t k = 0; k < n_nonsys; k++) {
                    if (nonsys[k].lo < lo && nonsys[k].hi > prev_hi) {
                        merge = 0;
                        break;
                    }
                }
            }
            if (merge) {
                if (hi > prev_hi) {
                    out_pairs[2 * (n_out - 1) + 1] = hi;
                }
                continue;
            }
        }
        if (n_out >= max_pairs) {
            break;
        }
        out_pairs[2 * n_out] = lo;
        out_pairs[2 * n_out + 1] = hi;
        n_out++;
    }
    return n_out;
}
