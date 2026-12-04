//! In a no_std wasip2 guest, both Rust and the canonical ABI allocate from this heap.
use alloc::alloc::{Layout, alloc, dealloc, handle_alloc_error, realloc};

#[global_allocator]
static ALLOCATOR: dlmalloc::GlobalDlmalloc = dlmalloc::GlobalDlmalloc;

// LLVM lowers byte comparisons to memcmp in the target's bundled libc.
#[link(name = "c")]
unsafe extern "C" {}

#[panic_handler]
fn panic(_: &core::panic::PanicInfo<'_>) -> ! {
    core::arch::wasm32::unreachable()
}

// The canonical ABI supplies a valid alignment and, for reallocation, a live
// pointer with the original size and alignment. It frees results via post-return.
#[unsafe(no_mangle)]
unsafe extern "C" fn cabi_realloc(
    old: *mut u8,
    old_size: usize,
    align: usize,
    size: usize,
) -> *mut u8 {
    let old_layout = Layout::from_size_align(old_size, align).expect("invalid old layout");
    if size == 0 {
        if old_size != 0 {
            unsafe { dealloc(old, old_layout) };
        }
        return align as *mut u8;
    }
    let layout = Layout::from_size_align(size, align).expect("invalid new layout");
    let ptr = if old_size == 0 {
        unsafe { alloc(layout) }
    } else {
        unsafe { realloc(old, old_layout, size) }
    };
    if ptr.is_null() {
        handle_alloc_error(layout);
    }
    ptr
}
