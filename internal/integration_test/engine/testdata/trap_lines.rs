// rustc --target wasm32-unknown-unknown --crate-type cdylib -C opt-level=2 -C panic=abort -g --remap-path-prefix=$PWD= --remap-path-prefix=$(rustc --print sysroot)=/rustc -o trap_lines.wasm trap_lines.rs
#![no_std]

use core::ptr::read_volatile;

#[panic_handler]
fn panic(_: &core::panic::PanicInfo) -> ! {
    loop {}
}

#[no_mangle]
pub extern "C" fn sum(a: u32, b: u32) -> u32 {
    let x = unsafe { read_volatile(a as *const u32) };
    let y = unsafe { read_volatile(b as *const u32) };
    x.wrapping_add(y)
}

#[no_mangle]
pub extern "C" fn walk(p: u32, n: u32) -> u32 {
    let mut s = 0u32;
    for i in 0..n {
        s = s.wrapping_add(unsafe { read_volatile((p + i * 4) as *const u32) });
    }
    s
}

#[no_mangle]
pub extern "C" fn fields(p: u32) -> u32 {
    let p = p as *const u32;
    let a = unsafe { read_volatile(p) };
    let b = unsafe { read_volatile(p.add(1)) };
    a ^ b
}
