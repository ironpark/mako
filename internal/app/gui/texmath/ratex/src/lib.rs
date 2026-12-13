//! RaTeX for mako: TeX in, what to draw where out, over three functions a
//! WebAssembly host calls.

use ratex_layout::{layout, to_display_list, validate_layout, LayoutOptions};
use ratex_parser::parser::parse;
use ratex_types::color::Color;
use ratex_types::math_style::MathStyle;

/// The colour of what the TeX gives no colour: the host draws it in the
/// colour of the text around the formula.
const INK: Color = Color { r: 1.0 / 255.0, g: 2.0 / 255.0, b: 3.0 / 255.0, a: 1.0 };

/// Memory of len bytes for the host to write a formula into.
#[no_mangle]
pub extern "C" fn ratex_alloc(len: usize) -> *mut u8 {
    let mut buf = Vec::<u8>::with_capacity(len.max(1));
    let ptr = buf.as_mut_ptr();
    std::mem::forget(buf);
    ptr
}

/// Frees what ratex_alloc or ratex_layout gave, of len bytes.
///
/// # Safety
/// ptr and len are a buffer this module handed out, not yet freed.
#[no_mangle]
pub unsafe extern "C" fn ratex_free(ptr: *mut u8, len: usize) {
    drop(Vec::from_raw_parts(ptr, 0, len.max(1)));
}

/// Lays the len bytes of TeX at ptr out, as a formula on lines of its own
/// when display is not 0 and in a line of text when it is. The result is a
/// buffer, its address in the high half and its length in the low: "+" and
/// RaTeX's display list as JSON, in ems, what has no colour of its own in
/// INK; or "-" and what is wrong with the TeX.
///
/// # Safety
/// ptr and len are a buffer from ratex_alloc that the host filled.
#[no_mangle]
pub unsafe extern "C" fn ratex_layout(ptr: *const u8, len: usize, display: i32) -> u64 {
    let src = std::slice::from_raw_parts(ptr, len);
    let out = match std::str::from_utf8(src)
        .map_err(|e| e.to_string())
        .and_then(|s| display_list(s, display != 0))
    {
        Ok(s) => format!("+{s}"),
        Err(e) => format!("-{e}"),
    };
    let mut bytes = out.into_bytes();
    bytes.shrink_to_fit();
    let (ptr, len) = (bytes.as_mut_ptr() as u64, bytes.len() as u64);
    std::mem::forget(bytes);
    ptr << 32 | len
}

fn display_list(src: &str, display: bool) -> Result<String, String> {
    let style = if display { MathStyle::Display } else { MathStyle::Text };
    let opts = LayoutOptions::default().with_style(style).with_color(INK);
    let ast = parse(src).map_err(|e| e.to_string())?;
    let lbox = layout(&ast, &opts);
    validate_layout(&lbox)?;
    serde_json::to_string(&to_display_list(&lbox)).map_err(|e| e.to_string())
}
