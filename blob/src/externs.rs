//! Core wasm: instantiating with any kind of import, and exports of every
//! kind (functions, tables, memories, globals, tags), for Go.
//!
//! Go names a kind by its wasm binary encoding (`KIND_*`), and a value type
//! by its encoding too (`val_code`).

use alloc::boxed::Box;
use alloc::vec::Vec;
use core::ffi::c_void;
use core::mem::MaybeUninit;
use core::ptr;
use alloc::format;
use wasmtime::{
    AsContextMut, Error, Extern, ExternType, Func, FuncType, Global, HeapType, Instance, Memory, Module,
    Ref, Result, StoreContextMut, Table, Tag, ValRaw, ValType, ensure,
};

use crate::{GtCaller, GtError, GtFunc, GtStore, HostData, err_or_null, lend_store, lent_cx, refs, ret, store_cx, str_arg};

const KIND_FUNC: u64 = 0;
const KIND_TABLE: u64 = 1;
const KIND_MEMORY: u64 = 2;
const KIND_GLOBAL: u64 = 3;
const KIND_TAG: u64 = 4;

fn kind_of(t: &ExternType) -> u64 {
    match t {
        ExternType::Func(_) => KIND_FUNC,
        ExternType::Table(_) => KIND_TABLE,
        ExternType::Memory(_) => KIND_MEMORY,
        ExternType::Global(_) => KIND_GLOBAL,
        ExternType::Tag(_) => KIND_TAG,
    }
}

/// A value type as its wasm binary encoding: the shorthand for a nullable
/// abstract reference, 0x63 (`ref null`) or 0x64 (`ref`) for any other.
fn val_code(t: &ValType) -> u8 {
    match t {
        ValType::I32 => 0x7f,
        ValType::I64 => 0x7e,
        ValType::F32 => 0x7d,
        ValType::F64 => 0x7c,
        ValType::V128 => 0x7b,
        ValType::Ref(r) if !r.is_nullable() => 0x64,
        ValType::Ref(r) => match r.heap_type() {
            HeapType::NoExn => 0x74,
            HeapType::NoFunc => 0x73,
            HeapType::NoExtern => 0x72,
            HeapType::None => 0x71,
            HeapType::Func => 0x70,
            HeapType::Extern => 0x6f,
            HeapType::Any => 0x6e,
            HeapType::Eq => 0x6d,
            HeapType::I31 => 0x6c,
            HeapType::Struct => 0x6b,
            HeapType::Array => 0x6a,
            HeapType::Exn => 0x69,
            _ => 0x63,
        },
    }
}

/// The value type `code` gives (`val_code`). 0x63 and 0x64, which name no
/// one type, take `import`'s reference type: a nullable concrete one, or a
/// non-nullable one.
fn val_type(code: u8, import: Option<ValType>) -> Result<ValType> {
    Ok(match code {
        0x63 | 0x64 => match import {
            Some(ValType::Ref(r)) if val_code(&ValType::Ref(r.clone())) == code => ValType::Ref(r),
            _ => {
                let t = ["(ref null $t)", "(ref $t)"][code as usize - 0x63];
                return Err(Error::msg(format!("the import has no {t} type to take here")));
            }
        },
        0x7f => ValType::I32,
        0x7e => ValType::I64,
        0x7d => ValType::F32,
        0x7c => ValType::F64,
        0x74 => ValType::NULLEXNREF,
        0x73 => ValType::NULLFUNCREF,
        0x72 => ValType::NULLEXTERNREF,
        0x71 => ValType::NULLREF,
        0x70 => ValType::FUNCREF,
        0x6f => ValType::EXTERNREF,
        0x6e => ValType::ANYREF,
        0x6d => ValType::EQREF,
        0x6c => ValType::I31REF,
        0x6b => ValType::STRUCTREF,
        0x6a => ValType::ARRAYREF,
        0x69 => ValType::EXNREF,
        0x7b => ValType::V128,
        c => return Err(Error::msg(format!("{c:#x} isn't a value type"))),
    })
}

/// A byte buffer for Go (freed with `wg_cbytes_free`).
fn give(b: Vec<u8>, len: *mut usize) -> *mut u8 {
    let b = b.into_boxed_slice();
    unsafe { *len = b.len() };
    Box::into_raw(b) as *mut u8
}

fn put_str(b: &mut Vec<u8>, s: &str) {
    b.extend_from_slice(&(s.len() as u32).to_le_bytes());
    b.extend_from_slice(s.as_bytes());
}

fn put_types(b: &mut Vec<u8>, tys: impl ExactSizeIterator<Item = ValType>) {
    b.extend_from_slice(&(tys.len() as u32).to_le_bytes());
    b.extend(tys.map(|t| val_code(&t)));
}

/// Instantiates `m`. `imports` has a (kind, value) pair per import, in
/// order: a pointer to a Go-held extern of that kind (`GtFunc`, `Table`,
/// `Memory`, `Global`, `Tag`). wasmtime checks each one's type.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_instantiate(
    s: *mut GtStore,
    m: *const Module,
    imports: *const [u64; 2],
    n: usize,
    err: *mut *mut GtError,
) -> *mut Instance {
    let mut store = unsafe { store_cx(s) };
    let module = unsafe { &*m };
    let given = unsafe { core::slice::from_raw_parts(imports, n) };
    let r = (|| {
        ensure!(n == module.imports().len(), "module has {} imports, given {n}", module.imports().len());
        let mut externs = Vec::with_capacity(n);
        for (imp, &[kind, v]) in module.imports().zip(given) {
            let ty = imp.ty();
            let want = kind_of(&ty);
            ensure!(
                kind == want,
                "import {}::{}: a {} is needed",
                imp.module(),
                imp.name(),
                ["function", "table", "memory", "global", "tag"][want as usize]
            );
            externs.push(match kind {
                KIND_FUNC => Extern::Func(unsafe { &*(v as *const GtFunc) }.func),
                KIND_TABLE => Extern::Table(unsafe { *(v as *const Table) }),
                KIND_MEMORY => Extern::Memory(unsafe { *(v as *const Memory) }),
                KIND_GLOBAL => Extern::Global(unsafe { *(v as *const Global) }),
                _ => Extern::Tag(unsafe { *(v as *const Tag) }),
            });
        }
        Instance::new(&mut store, module, &externs)
    })();
    ret(r, err).map_or(ptr::null_mut(), |i| Box::into_raw(Box::new(i)))
}

/// A function in `s` that calls Go host function `id`, for import `index`
/// of `m`. Its type is `types[0]`'s parameter types and `types[1]`'s result
/// types, a code (`val_code`) each; codes 0x63 and 0x64 take the import's
/// type there (`val_type`). Instantiating checks the rest.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_host_func_new(
    s: *mut GtStore,
    id: u64,
    types: *const [usize; 2],
    m: *const Module,
    index: usize,
    err: *mut *mut GtError,
) -> *mut GtFunc {
    let mut store = unsafe { store_cx(s) };
    let r = (|| {
        let [params, results] = unsafe { [*types, *types.add(1)] }
            .map(|[p, n]| unsafe { core::slice::from_raw_parts(p as *const u8, n) });
        let import = match unsafe { (*m).imports().nth(index) }.map(|i| i.ty()) {
            Some(ExternType::Func(ft)) => Some(ft),
            _ => None,
        };
        let params = params
            .iter()
            .enumerate()
            .map(|(i, &c)| val_type(c, import.as_ref().and_then(|ft| ft.params().nth(i))).map_err(|e| e.context(format!("parameter {i}"))))
            .collect::<Result<Vec<_>>>()?;
        let results = results
            .iter()
            .enumerate()
            .map(|(i, &c)| val_type(c, import.as_ref().and_then(|ft| ft.results().nth(i))).map_err(|e| e.context(format!("result {i}"))))
            .collect::<Result<Vec<_>>>()?;
        let ty = FuncType::new(store.engine(), params, results);
        Ok(GtFunc::new(host_func(&mut store, ty.clone(), id), &ty))
    })();
    ret(r, err).map_or(ptr::null_mut(), |f| Box::into_raw(Box::new(f)))
}

/// Go host function `id`, of type `ty`. Its i32 and f32 arguments reach Go
/// zero-extended. With references in its type, it passes them to Go as
/// handles (`refs::host`).
fn host_func(store: &mut StoreContextMut<'_, HostData>, ty: FuncType, id: u64) -> Func {
    let sig = refs::sig(&ty);
    let narrow = crate::narrow(ty.params());
    unsafe {
        Func::new_unchecked(&mut *store, ty, move |mut caller: GtCaller<'_>, vals| {
            let sid = caller.data().id;
            let vals = &mut *(vals as *mut [MaybeUninit<ValRaw>] as *mut [ValRaw]);
            crate::zero_extend(vals, &narrow);
            let go = |vals: &mut [ValRaw]| match crate::go::host_call(ptr::null_mut(), sid, id, vals.as_mut_ptr(), vals.len()) {
                0 => Ok(()),
                _ => Err(Error::msg("host function failed")),
            };
            lend_store(&mut caller.as_context_mut(), || match &sig {
                None => go(vals),
                Some(sig) => refs::host(lent_cx(), sig, vals, go),
            })
        })
    }
}

/// Export `name` of `i`, for Go, and its kind in `*kind`. Null if there is
/// no such export (or it is a shared memory, which Go can't use).
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_instance_export(
    s: *mut GtStore,
    i: *const Instance,
    name: *const u8,
    len: usize,
    kind: *mut u64,
) -> *mut c_void {
    let mut cx = unsafe { store_cx(s) };
    let Ok(name) = (unsafe { str_arg(name, len) }) else { return ptr::null_mut() };
    let Some(e) = (unsafe { (*i).get_export(&mut cx, name) }) else { return ptr::null_mut() };
    let (k, p) = match e {
        Extern::Func(f) => {
            let ty = f.ty(&cx);
            let gf = GtFunc::new(f, &ty);
            (KIND_FUNC, Box::into_raw(Box::new(gf)) as *mut c_void)
        }
        Extern::Table(t) => (KIND_TABLE, Box::into_raw(Box::new(t)) as *mut c_void),
        Extern::Memory(m) => (KIND_MEMORY, Box::into_raw(Box::new(m)) as *mut c_void),
        Extern::Global(g) => (KIND_GLOBAL, Box::into_raw(Box::new(g)) as *mut c_void),
        Extern::Tag(t) => (KIND_TAG, Box::into_raw(Box::new(t)) as *mut c_void),
        _ => return ptr::null_mut(),
    };
    unsafe { *kind = k };
    p
}

/// `i`'s exports, as kind (1 byte) and name (u32 length, bytes) each.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_instance_exports(s: *mut GtStore, i: *const Instance, len: *mut usize) -> *mut u8 {
    let mut cx = unsafe { store_cx(s) };
    let mut b = Vec::new();
    for e in unsafe { (*i).exports(&mut cx) } {
        let kind = match e.clone().into_extern() {
            Extern::Func(_) => KIND_FUNC,
            Extern::Table(_) => KIND_TABLE,
            Extern::Memory(_) => KIND_MEMORY,
            Extern::Global(_) => KIND_GLOBAL,
            Extern::Tag(_) => KIND_TAG,
            _ => continue,
        };
        b.push(kind as u8);
        put_str(&mut b, e.name());
    }
    give(b, len)
}

/// `m`'s imports, as kind (1 byte), module and name (u32 length, bytes)
/// each.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_module_imports(m: *const Module, len: *mut usize) -> *mut u8 {
    let mut b = Vec::new();
    for imp in unsafe { (*m).imports() } {
        b.push(kind_of(&imp.ty()) as u8);
        put_str(&mut b, imp.module());
        put_str(&mut b, imp.name());
    }
    give(b, len)
}

/// `m`'s exports, as kind (1 byte) and name (u32 length, bytes) each.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_module_exports(m: *const Module, len: *mut usize) -> *mut u8 {
    let mut b = Vec::new();
    for e in unsafe { (*m).exports() } {
        b.push(kind_of(&e.ty()) as u8);
        put_str(&mut b, e.name());
    }
    give(b, len)
}

/// `f`'s type: its parameter types (u32 count, a byte each), then its
/// result types.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_func_type(s: *mut GtStore, f: *const GtFunc, len: *mut usize) -> *mut u8 {
    let ty = unsafe { &*f }.func.ty(unsafe { store_cx(s) });
    let mut b = Vec::new();
    put_types(&mut b, ty.params());
    put_types(&mut b, ty.results());
    give(b, len)
}

// Globals.

/// `g`'s value type, | 0x100 if it is mutable.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_global_type(s: *mut GtStore, g: *const Global) -> u32 {
    let ty = unsafe { (*g).ty(store_cx(s)) };
    val_code(ty.content()) as u32 | (ty.mutability().is_var() as u32) << 8
}

/// Writes `g`'s value to `v`, as Go's raw value (`refs::val_to_raw`).
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_global_get(s: *mut GtStore, g: *const Global, v: *mut u64) -> *mut GtError {
    let mut cx = unsafe { store_cx(s) };
    let r = (|| {
        let mut scope = wasmtime::RootScope::new(&mut cx);
        let val = unsafe { (*g).get(&mut scope) };
        refs::val_to_raw(&mut scope.as_context_mut(), val)
    })();
    err_or_null(r.map(|x| unsafe { *v = x }))
}

/// Sets `g` to Go's raw value `v`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_global_set(s: *mut GtStore, g: *const Global, v: u64) -> *mut GtError {
    let mut cx = unsafe { store_cx(s) };
    let r = (|| {
        let ty = unsafe { (*g).ty(&cx) };
        let mut scope = wasmtime::RootScope::new(&mut cx);
        let val = refs::raw_to_val(&mut scope.as_context_mut(), v, ty.content())?;
        unsafe { (*g).set(&mut scope, val) }
    })();
    err_or_null(r)
}

/// Writes v128 global `g`'s value to `v`: its low 64 bits, then its high.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_global_get_v128(s: *mut GtStore, g: *const Global, v: *mut [u64; 2]) -> *mut GtError {
    let mut cx = unsafe { store_cx(s) };
    let r = match unsafe { (*g).get(&mut cx) } {
        wasmtime::Val::V128(x) => {
            let x = x.as_u128();
            unsafe { *v = [x as u64, (x >> 64) as u64] };
            Ok(())
        }
        _ => Err(Error::msg("the global isn't a v128")),
    };
    err_or_null(r)
}

/// Sets v128 global `g` to the value whose low and high 64 bits are `lo`
/// and `hi`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_global_set_v128(s: *mut GtStore, g: *const Global, lo: u64, hi: u64) -> *mut GtError {
    let mut cx = unsafe { store_cx(s) };
    let r = (|| {
        ensure!(matches!(unsafe { (*g).ty(&cx) }.content(), ValType::V128), "the global isn't a v128");
        let x = (hi as u128) << 64 | lo as u128;
        unsafe { (*g).set(&mut cx, wasmtime::Val::V128(x.into())) }
    })();
    err_or_null(r)
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_global_free(g: *mut Global) {
    drop(unsafe { Box::from_raw(g) })
}

// Tables.

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_table_size(s: *mut GtStore, t: *const Table) -> u64 {
    unsafe { (*t).size(store_cx(s)) }
}

/// Grows `t` by `delta` null elements; returns its old size.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_table_grow(s: *mut GtStore, t: *const Table, delta: u64, err: *mut *mut GtError) -> u64 {
    let mut cx = unsafe { store_cx(s) };
    let r = (|| {
        let t = unsafe { &*t };
        let ty = t.ty(&cx);
        ensure!(ty.element().is_nullable(), "table of {} has no null element to grow with", ty.element());
        t.grow(&mut cx, delta, Ref::null(ty.element().heap_type()))
    })();
    ret(r, err).unwrap_or(u64::MAX)
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_table_free(t: *mut Table) {
    drop(unsafe { Box::from_raw(t) })
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_tag_free(t: *mut Tag) {
    drop(unsafe { Box::from_raw(t) })
}
