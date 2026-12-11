//! Component model support: components, linking Go host functions, and
//! calling exports, with values passed to and from Go as *tapes*.
//!
//! # Tapes
//!
//! Go never sees wasmtime's `Val`. Values cross between Go and the blob as a
//! tape of 64-bit slots, a direct encoding of the canonical ABI's flat form
//! that Go can read and write without knowing anything about wasm memory:
//!
//! | Type | Slots |
//! |---|---|
//! | bool, integers, char | 1: the value, zero- or sign-extended |
//! | f32, f64 | 1: the bits |
//! | string | 2: pointer and length (bytes, UTF-8) of host memory |
//! | list<T> | 2: pointer and element count of host memory, see below |
//! | record, tuple | the fields' slots, in order |
//! | variant, option, result | 1 discriminant, then the case's payload, padded to the largest case |
//! | enum | 1: the discriminant |
//! | flags | 1 per 64 flags: bit i is flag i |
//!
//! A list's elements are a packed native array for integer and float element
//! types, and an array of each element's slots otherwise.
//!
//! Tapes going *into* wasm (export arguments, host function results) point
//! into Go memory; the blob copies what they point to into the instance's
//! memory with its `realloc`. Tapes coming *out* of wasm point into the
//! instance's memory for host function arguments (valid until the host
//! function returns). For export results, which the guest's post-return call
//! frees, Go copies every string and packed list into its own memory before
//! that call runs (see `wg_cfunc_call`).
//!
//! Lifting charges wasmtime's hostcall fuel for every string and list, so a
//! guest can't make the host copy unbounded data by referencing the same
//! memory many times.
//!
//! The same tape format serves Go's dynamic `Val`-based API and its code
//! generated from WIT; only how Go builds and reads tapes differs.

use crate::platform::Mutex;
use crate::{GtError, GtStore, HostData, ret, str_arg, to_error};
use alloc::boxed::Box;
use alloc::string::String;
use alloc::sync::{Arc, Weak};
use alloc::vec;
use alloc::vec::Vec;
use core::cell::{Cell, OnceCell};
use core::ffi::c_void;
use core::mem::MaybeUninit;
use core::ptr;
use core::sync::atomic::{AtomicPtr, AtomicUsize, Ordering};
use wasmtime::component::__internal::wasmtime_environ::component::{
    MAX_FLAT_PARAMS, MAX_FLAT_RESULTS, StringEncoding, TypeFuncIndex, TypeResourceTableIndex,
};
use wasmtime::component::__internal::{
    ComponentTypes, Destination, InterfaceType, LiftContext, LowerContext, PostReturn, RawHostFn, Source,
};
use wasmtime::component::types::{ComponentFunc, ComponentItem, Type};
use wasmtime::component::{
    Component, ComponentExportIndex, Func, Instance, InstancePre, Lift as _, Linker, Lower as _, ResourceAny,
    ResourceType,
};
use wasmtime::{Engine, Error, Result, StoreContextMut, ValRaw, bail, ensure};

type Cx<'a> = LowerContext<'a, HostData>;

/// Host-call function ids with this bit set are component host functions.
const COMPONENT_HOST_FN: u64 = 1 << 63;
/// Marks host-call function ids of Go resource destructors: the rest of the
/// id is the resource type's payload, and the one value is the rep.
const RESOURCE_DROP_FN: u64 = 1 << 62;

// ---------------------------------------------------------------------------
// Plans.
//
// A plan is a function's parameter or result types compiled once, at its
// first call, into a form the codec walks without consulting wasmtime's type
// tables: each type's tape slots, flat count, size, alignment, field offsets
// and variant layout are precomputed. A plan belongs to one component's
// types: its resource nodes name that component's handle tables. Each
// component imports its own copy of a Go host function, which keeps that
// component's plans (`PlanCache`).
//
// When every value is a scalar, alone or in records and tuples, the codec is
// a straight loop over the plan's scalars, flat or in memory.

#[derive(Clone, Copy, PartialEq, Eq)]
enum Sc {
    Bool,
    S8,
    U8,
    S16,
    U16,
    S32,
    U32,
    S64,
    U64,
    F32,
    F64,
    Char,
}

#[derive(Clone, Copy)]
enum Kind {
    Sc(Sc),
    String,
    /// `packed`: the elements are a packed native array on the tape.
    List { elem: u32, packed: bool },
    /// Records and tuples: `Plan::fields[first..first + n]`.
    Record { first: u32, n: u32 },
    /// Variants, options and results: `Plan::cases[first..first + n]`, with
    /// a `disc`-byte discriminant and the payload at offset `payload`.
    Variant { first: u32, n: u32, disc: u32, payload: u32 },
    Enum { n: u32, disc: u32 },
    Flags { n: u32 },
    /// `own` or `borrow` of a resource: one slot (see `Res`).
    Res { own: bool, t: TypeResourceTableIndex },
}

#[derive(Clone, Copy)]
struct Node {
    kind: Kind,
    slots: u32,
    /// Flat values, or `u32::MAX` if too many to be passed flat.
    flat: u32,
    size: u32,
    align: u32,
}

const NO_PAYLOAD: u32 = u32::MAX;

pub struct Plan {
    nodes: Vec<Node>,
    /// Record fields: (node, offset in memory).
    fields: Vec<(u32, u32)>,
    /// Variant cases: the payload's node, or `NO_PAYLOAD`.
    cases: Vec<u32>,
    root: u32,
    /// Every scalar's kind and offset in memory, in tape order, if the
    /// values are all scalars, alone or in records and tuples. Each is one
    /// tape slot and one flat value.
    scalars: Option<Box<[(Sc, u32)]>>,
    /// Whether any value is a string or list.
    has_ptrs: bool,
}

fn unsupported(ty: InterfaceType) -> Error {
    Error::msg(alloc::format!("watigo: values of type {ty:?} are not supported yet"))
}

/// Whether lists of `ty` are packed native arrays on tapes.
fn packed(ty: InterfaceType) -> bool {
    matches!(
        ty,
        InterfaceType::U8
            | InterfaceType::S8
            | InterfaceType::U16
            | InterfaceType::S16
            | InterfaceType::U32
            | InterfaceType::S32
            | InterfaceType::Float32
            | InterfaceType::U64
            | InterfaceType::S64
            | InterfaceType::Float64
    )
}

impl Plan {
    /// Compiles `ty`, a function's parameter or result tuple.
    fn new(t: &ComponentTypes, ty: InterfaceType) -> Result<Plan> {
        let mut p =
            Plan { nodes: Vec::new(), fields: Vec::new(), cases: Vec::new(), root: 0, scalars: None, has_ptrs: false };
        p.root = p.node(t, ty)?;
        p.has_ptrs = p.nodes.iter().any(|n| matches!(n.kind, Kind::String | Kind::List { .. }));
        let mut sc = Vec::new();
        if p.flatten(p.root, 0, &mut sc) {
            p.scalars = Some(sc.into_boxed_slice());
        }
        Ok(p)
    }

    /// Appends node `i`'s scalars, at offset `off`, to `out`; false if it
    /// has a value other than a scalar, record or tuple.
    fn flatten(&self, i: u32, off: u32, out: &mut Vec<(Sc, u32)>) -> bool {
        match self.n(i).kind {
            Kind::Sc(s) => {
                out.push((s, off));
                true
            }
            Kind::Record { first, n } => {
                self.fields[first as usize..][..n as usize].iter().all(|&(f, fo)| self.flatten(f, off + fo, out))
            }
            _ => false,
        }
    }

    fn node(&mut self, t: &ComponentTypes, ty: InterfaceType) -> Result<u32> {
        let sc = |s| (Kind::Sc(s), 1);
        let (kind, slots) = match ty {
            InterfaceType::Bool => sc(Sc::Bool),
            InterfaceType::S8 => sc(Sc::S8),
            InterfaceType::U8 => sc(Sc::U8),
            InterfaceType::S16 => sc(Sc::S16),
            InterfaceType::U16 => sc(Sc::U16),
            InterfaceType::S32 => sc(Sc::S32),
            InterfaceType::U32 => sc(Sc::U32),
            InterfaceType::S64 => sc(Sc::S64),
            InterfaceType::U64 => sc(Sc::U64),
            InterfaceType::Float32 => sc(Sc::F32),
            InterfaceType::Float64 => sc(Sc::F64),
            InterfaceType::Char => sc(Sc::Char),
            InterfaceType::String => (Kind::String, 2),
            InterfaceType::List(i) => {
                let e = t[i].element;
                (Kind::List { elem: self.node(t, e)?, packed: packed(e) }, 2)
            }
            InterfaceType::Record(i) => self.record(t, t[i].fields.iter().map(|f| f.ty))?,
            InterfaceType::Tuple(i) => self.record(t, t[i].types.iter().copied())?,
            InterfaceType::Variant(i) => {
                let v = &t[i];
                self.variant(t, v.cases.values().copied(), v.info.size.byte_size(), v.info.payload_offset32)?
            }
            InterfaceType::Option(i) => {
                let o = &t[i];
                self.variant(t, [None, Some(o.ty)].into_iter(), o.info.size.byte_size(), o.info.payload_offset32)?
            }
            InterfaceType::Result(i) => {
                let r = &t[i];
                self.variant(t, [r.ok, r.err].into_iter(), r.info.size.byte_size(), r.info.payload_offset32)?
            }
            InterfaceType::Enum(i) => {
                (Kind::Enum { n: t[i].names.len() as u32, disc: t[i].info.size.byte_size() }, 1)
            }
            InterfaceType::Flags(i) => {
                let n = t[i].names.len();
                (Kind::Flags { n: n as u32 }, n.div_ceil(64) as u32)
            }
            InterfaceType::Own(t) => (Kind::Res { own: true, t }, 1),
            InterfaceType::Borrow(t) => (Kind::Res { own: false, t }, 1),
            _ => return Err(unsupported(ty)),
        };
        let abi = t.canonical_abi(&ty);
        self.nodes.push(Node {
            kind,
            slots,
            flat: abi.flat_count(usize::MAX).map_or(u32::MAX, |n| n as u32),
            size: abi.size32,
            align: abi.align32,
        });
        Ok(self.nodes.len() as u32 - 1)
    }

    fn record(&mut self, t: &ComponentTypes, tys: impl Iterator<Item = InterfaceType>) -> Result<(Kind, u32)> {
        let (mut fs, mut o, mut slots) = (Vec::new(), 0usize, 0);
        for ty in tys {
            let off = t.canonical_abi(&ty).next_field32_size(&mut o);
            let n = self.node(t, ty)?;
            slots += self.nodes[n as usize].slots;
            fs.push((n, off as u32));
        }
        let first = self.fields.len() as u32;
        let n = fs.len() as u32;
        self.fields.extend(fs);
        Ok((Kind::Record { first, n }, slots))
    }

    fn variant(
        &mut self,
        t: &ComponentTypes,
        cases: impl Iterator<Item = Option<InterfaceType>>,
        disc: u32,
        payload: u32,
    ) -> Result<(Kind, u32)> {
        let (mut cs, mut max) = (Vec::new(), 0);
        for c in cases {
            cs.push(match c {
                Some(ty) => {
                    let n = self.node(t, ty)?;
                    max = max.max(self.nodes[n as usize].slots);
                    n
                }
                None => NO_PAYLOAD,
            });
        }
        let first = self.cases.len() as u32;
        let n = cs.len() as u32;
        self.cases.extend(cs);
        Ok((Kind::Variant { first, n, disc, payload }, 1 + max))
    }

    #[inline]
    fn n(&self, i: u32) -> Node {
        self.nodes[i as usize]
    }

    /// Tape slots of the whole tuple.
    fn slots(&self) -> usize {
        self.n(self.root).slots as usize
    }

    /// The payload node of case `d`.
    fn case(&self, first: u32, n: u32, d: u64) -> Result<u32> {
        ensure!(d < n as u64, "invalid discriminant {d}");
        Ok(self.cases[(first + d as u32) as usize])
    }

    // -----------------------------------------------------------------------
    // Lowering: tape (host memory) -> canonical ABI.

    /// Lowers the tuple from `tape` to `dst`, or to memory allocated with
    /// `realloc` (when it doesn't fit in `max_flat` flat values) or at `at`.
    fn lower(
        &self,
        cx: &mut Cx<'_>,
        tape: *const u64,
        dst: &mut [MaybeUninit<ValRaw>],
        max_flat: usize,
        at: Option<usize>,
    ) -> Result<()> {
        let root = self.n(self.root);
        if at.is_none() && root.flat as usize <= max_flat {
            if let Some(sc) = &self.scalars {
                let dst = &mut dst[..sc.len()];
                for (k, &(s, _)) in sc.iter().enumerate() {
                    dst[k].write(ValRaw::u64(lower_sc(s, unsafe { *tape.add(k) })?));
                }
                return Ok(());
            }
            return self.lower_flat(cx, self.root, &mut Reader { p: tape }, &mut Flat { dst, i: 0 });
        }
        let base = match at {
            Some(a) => a,
            None => {
                let p = cx.realloc(0, 0, root.align, root.size as usize)?;
                dst[0].write(ValRaw::i64(p as i64));
                p
            }
        };
        if let Some(sc) = &self.scalars {
            let m = cx
                .as_slice_mut()
                .get_mut(base..)
                .and_then(|m| m.get_mut(..root.size as usize))
                .ok_or_else(|| Error::msg("pointer out of bounds of memory"))?;
            for (k, &(s, off)) in sc.iter().enumerate() {
                write_le(&mut m[off as usize..], sc_size(s), lower_sc(s, unsafe { *tape.add(k) })?);
            }
            return Ok(());
        }
        self.store(cx, self.root, &mut Reader { p: tape }, base)
    }

    fn lower_flat(&self, cx: &mut Cx<'_>, i: u32, r: &mut Reader, dst: &mut Flat<'_>) -> Result<()> {
        let node = self.n(i);
        match node.kind {
            Kind::Sc(s) => dst.put(lower_sc(s, r.next())?),
            Kind::String => {
                let (p, n) = lower_string(cx, r.next(), r.next())?;
                dst.put(p as u64);
                dst.put(n as u64);
            }
            Kind::List { elem, packed } => {
                let (p, n) = self.lower_list(cx, elem, packed, r.next(), r.next())?;
                dst.put(p as u64);
                dst.put(n as u64);
            }
            Kind::Record { first, n } => {
                for k in first..first + n {
                    self.lower_flat(cx, self.fields[k as usize].0, r, dst)?;
                }
            }
            Kind::Variant { first, n, .. } => {
                let d = r.next();
                let payload = self.case(first, n, d)?;
                let start = dst.i;
                dst.put(d);
                let mut used = 1;
                if payload != NO_PAYLOAD {
                    self.lower_flat(cx, payload, r, dst)?;
                    used += self.n(payload).slots;
                }
                r.skip((node.slots - used) as usize);
                while dst.i < start + node.flat as usize {
                    dst.put(0);
                }
            }
            Kind::Enum { n, .. } => {
                let d = r.next();
                ensure!(d < n as u64, "invalid enum discriminant {d}");
                dst.put(d);
            }
            Kind::Flags { n } => {
                let mut cur = 0;
                for w in 0..(n as usize).div_ceil(32) {
                    if w % 2 == 0 {
                        cur = r.next();
                    }
                    dst.put((cur >> (32 * (w % 2))) as u32 as u64);
                }
            }
            Kind::Res { own, t } => dst.put(lower_res(cx, own, t, r.next())? as u64),
        }
        Ok(())
    }

    /// Copies a host list into the instance; returns (pointer, count).
    fn lower_list(&self, cx: &mut Cx<'_>, elem: u32, packed: bool, p: u64, n: u64) -> Result<(u32, u32)> {
        let e = self.n(elem);
        let n = usize::try_from(n)?;
        let size = e.size as usize;
        let total = size.checked_mul(n).filter(|&t| t < (1 << 32)).ok_or_else(|| Error::msg("list too long"))?;
        let ptr = cx.realloc(0, 0, e.align, total)?;
        if packed {
            cx.as_slice_mut()[ptr..][..total].copy_from_slice(host_bytes(p, total));
        } else {
            let es = e.slots as usize;
            for k in 0..n {
                let mut r = Reader { p: unsafe { (p as *const u64).add(k * es) } };
                self.store(cx, elem, &mut r, ptr + k * size)?;
            }
        }
        Ok((ptr as u32, n as u32))
    }

    /// Lowers one value from the tape into the instance's memory at `off`.
    fn store(&self, cx: &mut Cx<'_>, i: u32, r: &mut Reader, off: usize) -> Result<()> {
        let node = self.n(i);
        match node.kind {
            Kind::Sc(s) => put_uint(cx, off, node.size, lower_sc(s, r.next())?),
            Kind::String => {
                let (p, n) = lower_string(cx, r.next(), r.next())?;
                put_uint(cx, off, 4, p as u64);
                put_uint(cx, off + 4, 4, n as u64);
            }
            Kind::List { elem, packed } => {
                let (p, n) = self.lower_list(cx, elem, packed, r.next(), r.next())?;
                put_uint(cx, off, 4, p as u64);
                put_uint(cx, off + 4, 4, n as u64);
            }
            Kind::Record { first, n } => {
                for k in first..first + n {
                    let (f, fo) = self.fields[k as usize];
                    self.store(cx, f, r, off + fo as usize)?;
                }
            }
            Kind::Variant { first, n, disc, payload: po } => {
                let d = r.next();
                let payload = self.case(first, n, d)?;
                put_uint(cx, off, disc, d);
                let mut used = 1;
                if payload != NO_PAYLOAD {
                    self.store(cx, payload, r, off + po as usize)?;
                    used += self.n(payload).slots;
                }
                r.skip((node.slots - used) as usize);
            }
            Kind::Enum { n, disc } => {
                let d = r.next();
                ensure!(d < n as u64, "invalid enum discriminant {d}");
                put_uint(cx, off, disc, d);
            }
            Kind::Flags { n } => {
                if node.size <= 2 {
                    put_uint(cx, off, node.size, r.next());
                } else {
                    let mut cur = 0;
                    for w in 0..(n as usize).div_ceil(32) {
                        if w % 2 == 0 {
                            cur = r.next();
                        }
                        put_uint(cx, off + 4 * w, 4, cur >> (32 * (w % 2)));
                    }
                }
            }
            Kind::Res { own, t } => {
                let idx = lower_res(cx, own, t, r.next())?;
                put_uint(cx, off, 4, idx as u64);
            }
        }
        Ok(())
    }

    // -----------------------------------------------------------------------
    // Lifting: canonical ABI -> tape.

    /// Lifts the tuple from `src`, or from memory at the address in `src[0]`
    /// (when it doesn't fit in `max_flat` flat values) or at `at`, to `out`.
    /// Returns the slots written.
    fn lift(&self, l: &mut Lift<'_, '_>, src: &[ValRaw], max_flat: usize, at: Option<usize>, out: *mut u64) -> Result<usize> {
        let root = self.n(self.root);
        if at.is_none() && root.flat as usize <= max_flat {
            if let Some(sc) = &self.scalars {
                let src = src.get(..sc.len()).ok_or_else(|| Error::msg("too few flat values"))?;
                for (k, &(s, _)) in sc.iter().enumerate() {
                    unsafe { *out.add(k) = lift_sc(s, src[k])? };
                }
                return Ok(sc.len());
            }
            l.flat(self, self.root, &mut src.iter(), &mut Writer { p: out })?;
        } else {
            let base = match at {
                Some(a) => a as u32,
                None => src[0].get_u32(),
            };
            let m = l.mem(base, root.size as usize, root.align as usize)?;
            if let Some(sc) = &self.scalars {
                for (k, &(s, off)) in sc.iter().enumerate() {
                    unsafe { *out.add(k) = load_sc(s, read_le(&m[off as usize..], sc_size(s)))? };
                }
                return Ok(sc.len());
            }
            l.load(self, self.root, base, &mut Writer { p: out })?;
        }
        Ok(root.slots as usize)
    }
}

#[inline]
fn lower_sc(s: Sc, v: u64) -> Result<u64> {
    Ok(match s {
        Sc::Bool => (v != 0) as u64,
        Sc::S64 | Sc::U64 | Sc::F64 => v,
        Sc::Char => check_char(v)? as u64,
        _ => v as u32 as u64,
    })
}

#[inline]
fn lift_sc(s: Sc, x: ValRaw) -> Result<u64> {
    Ok(match s {
        Sc::Bool => (x.get_i32() != 0) as u64,
        Sc::S8 => x.get_i32() as i8 as i64 as u64,
        Sc::U8 => x.get_u32() as u8 as u64,
        Sc::S16 => x.get_i32() as i16 as i64 as u64,
        Sc::U16 => x.get_u32() as u16 as u64,
        Sc::S32 => x.get_i32() as i64 as u64,
        Sc::U32 => x.get_u32() as u64,
        Sc::S64 | Sc::U64 => x.get_u64(),
        Sc::F32 => x.get_f32() as u64,
        Sc::F64 => x.get_f64(),
        Sc::Char => check_char(x.get_u32() as u64)? as u64,
    })
}

/// A scalar loaded from memory (`v`, zero-extended) as a tape slot.
#[inline]
fn load_sc(s: Sc, v: u64) -> Result<u64> {
    Ok(match s {
        Sc::Bool => (v != 0) as u64,
        Sc::S8 => v as i8 as i64 as u64,
        Sc::S16 => v as i16 as i64 as u64,
        Sc::S32 => v as i32 as i64 as u64,
        Sc::Char => check_char(v)? as u64,
        _ => v,
    })
}

/// Reads a tape.
struct Reader {
    p: *const u64,
}

impl Reader {
    #[inline]
    fn next(&mut self) -> u64 {
        unsafe {
            let v = *self.p;
            self.p = self.p.add(1);
            v
        }
    }
    #[inline]
    fn skip(&mut self, n: usize) {
        self.p = unsafe { self.p.add(n) };
    }
}

/// Writes a tape.
struct Writer {
    p: *mut u64,
}

impl Writer {
    #[inline]
    fn put(&mut self, v: u64) {
        unsafe {
            *self.p = v;
            self.p = self.p.add(1);
        }
    }
    #[inline]
    fn pad(&mut self, n: usize) {
        for _ in 0..n {
            self.put(0);
        }
    }
}

/// Memory for lifted values that can't point into the instance's memory:
/// lists of compound elements and transcoded strings. Chunks never move, so
/// pointers into it stay valid until reset.
///
/// It lists the slots of the `own` handles lifted (`owns`): Go marks each
/// one it reads, and drops the others. A guest resource's is added by
/// `ResState::finish`, once its slot is complete.
///
/// For export results it also holds the *fixups*: the tape slots holding
/// pointers to strings and packed lists, which Go copies into its own
/// memory. Go reads the header: `fix_ptr`/`fix_n`, `unfinished` if the
/// call's post-return is waiting for Go's copy (`wg_cfunc_call`), and
/// `owns_ptr`/`owns_n`, the slots of the `own` handles lifted, which Go
/// drops if nothing reads them.
#[repr(C)]
pub struct Arena {
    fix_ptr: *const Fix,
    fix_n: usize,
    unfinished: usize,
    owns_ptr: *const *mut u64,
    owns_n: usize,
    fix: Vec<Fix>,
    owns: Vec<*mut u64>,
    /// Bytes the fixups refer to.
    fix_bytes: usize,
    chunks: Vec<Box<[u64]>>,
    cur: usize,
    pos: usize, // in slots, in chunks[cur]
}

/// A tape slot holding a pointer to `bytes` bytes that Go must copy, and
/// then point the slot at.
#[repr(C)]
#[derive(Clone, Copy)]
pub struct Fix {
    slot: *mut u64,
    bytes: u64,
}

const ARENA_CHUNK: usize = 2048; // slots

impl Arena {
    const fn new() -> Arena {
        Arena {
            fix_ptr: ptr::null(),
            fix_n: 0,
            unfinished: 0,
            owns_ptr: ptr::null(),
            owns_n: 0,
            fix: Vec::new(),
            owns: Vec::new(),
            fix_bytes: 0,
            chunks: Vec::new(),
            cur: 0,
            pos: 0,
        }
    }

    fn reset(&mut self) {
        if self.pos == 0 && self.cur == 0 && self.fix.is_empty() && self.owns.is_empty() && self.unfinished == 0 {
            return; // unused since the last reset
        }
        self.cur = 0;
        self.pos = 0;
        self.fix.clear();
        self.owns.clear();
        self.fix_bytes = 0;
        self.unfinished = 0;
        self.publish();
        // Keep one standard chunk, so a large value isn't held until the
        // store is freed.
        if self.chunks.len() > 1 || self.chunks.first().is_some_and(|c| c.len() != ARENA_CHUNK) {
            self.chunks.retain(|c| c.len() == ARENA_CHUNK);
            self.chunks.truncate(1);
        }
        if self.fix.capacity() > 256 {
            self.fix = Vec::new();
        }
        if self.owns.capacity() > 256 {
            self.owns = Vec::new();
        }
    }

    fn publish(&mut self) {
        self.fix_ptr = self.fix.as_ptr();
        self.fix_n = self.fix.len();
        self.owns_ptr = self.owns.as_ptr();
        self.owns_n = self.owns.len();
    }

    /// Allocates `n` zeroed slots.
    fn slots(&mut self, n: usize) -> *mut u64 {
        if n == 0 {
            return ptr::NonNull::dangling().as_ptr();
        }
        if let Some(c) = self.chunks.get_mut(self.cur) {
            if c.len() - self.pos >= n {
                let p = c[self.pos..self.pos + n].as_mut_ptr();
                self.pos += n;
                unsafe { ptr::write_bytes(p, 0, n) };
                return p;
            }
        }
        // Use the next chunk if it is big enough, otherwise add one.
        self.cur = if self.chunks.is_empty() { 0 } else { self.cur + 1 };
        if self.cur >= self.chunks.len() || self.chunks[self.cur].len() < n {
            let c = vec![0u64; n.max(ARENA_CHUNK)].into_boxed_slice();
            self.chunks.insert(self.cur, c);
        }
        self.pos = n;
        let p = self.chunks[self.cur].as_mut_ptr();
        unsafe { ptr::write_bytes(p, 0, n) };
        p
    }

    fn bytes(&mut self, n: usize) -> *mut u8 {
        self.slots(n.div_ceil(8)) as *mut u8
    }
}

struct Flat<'a> {
    dst: &'a mut [MaybeUninit<ValRaw>],
    i: usize,
}

impl Flat<'_> {
    #[inline]
    fn put(&mut self, v: u64) {
        self.dst[self.i].write(ValRaw::u64(v));
        self.i += 1;
    }
}

fn host_bytes<'a>(p: u64, len: usize) -> &'a [u8] {
    if len == 0 {
        &[]
    } else {
        unsafe { core::slice::from_raw_parts(p as *const u8, len) }
    }
}

fn check_char(v: u64) -> Result<u32> {
    match u32::try_from(v).ok().and_then(char::from_u32) {
        Some(c) => Ok(c as u32),
        None => bail!("invalid char value {v:#x}"),
    }
}

/// Copies a host string into the instance; returns (pointer, length) in the
/// instance's string encoding.
fn lower_string(cx: &mut Cx<'_>, p: u64, len: u64) -> Result<(u32, u32)> {
    let bytes = host_bytes(p, usize::try_from(len)?);
    let s = core::str::from_utf8(bytes).map_err(|_| Error::msg("string is not valid UTF-8"))?;
    match cx.options().string_encoding {
        StringEncoding::Utf8 => {
            ensure!(s.len() < (1 << 31), "string too long");
            let ptr = cx.realloc(0, 0, 1, s.len())?;
            cx.as_slice_mut()[ptr..][..s.len()].copy_from_slice(bytes);
            Ok((ptr as u32, s.len() as u32))
        }
        _ => {
            // Rare encodings: let wasmtime transcode.
            use wasmtime::component::Lower;
            let mut out = MaybeUninit::<[ValRaw; 2]>::uninit();
            s.linear_lower_to_flat(cx, InterfaceType::String, &mut out)?;
            let out = unsafe { out.assume_init() };
            Ok((out[0].get_u32(), out[1].get_u32()))
        }
    }
}

fn put_uint(cx: &mut Cx<'_>, off: usize, size: u32, v: u64) {
    write_le(&mut cx.as_slice_mut()[off..], size, v);
}

/// Bytes in memory of a scalar of kind `s`.
#[inline]
fn sc_size(s: Sc) -> u32 {
    match s {
        Sc::Bool | Sc::S8 | Sc::U8 => 1,
        Sc::S16 | Sc::U16 => 2,
        Sc::S32 | Sc::U32 | Sc::F32 | Sc::Char => 4,
        Sc::S64 | Sc::U64 | Sc::F64 => 8,
    }
}

// Little-endian integers of 1, 2, 4 or 8 bytes at the start of `b`. Each
// size is one access: a copy of a variable length is a call to `memcpy`
// whose byte stores the 8-byte load of the result then waits for.

#[inline]
fn read_le(b: &[u8], size: u32) -> u64 {
    match size {
        1 => b[0] as u64,
        2 => u16::from_le_bytes([b[0], b[1]]) as u64,
        4 => u32::from_le_bytes(b[..4].try_into().unwrap()) as u64,
        _ => u64::from_le_bytes(b[..8].try_into().unwrap()),
    }
}

#[inline]
fn write_le(b: &mut [u8], size: u32, v: u64) {
    match size {
        1 => b[0] = v as u8,
        2 => b[..2].copy_from_slice(&(v as u16).to_le_bytes()),
        4 => b[..4].copy_from_slice(&(v as u32).to_le_bytes()),
        _ => b[..8].copy_from_slice(&v.to_le_bytes()),
    }
}

// ---------------------------------------------------------------------------
// Resources.
//
// A handle is one tape slot:
// - Implemented in Go: rep (bits 0-31) | the type's payload << 32. Go's rep
//   indexes its own table of implementations; the payload is Go's id for
//   the type, registered with `ResourceType::host_dynamic`.
// - Implemented by a guest (RES_GUEST): the store's type number << 32 |
//   - an owned handle: its index in `ResState::handles`, which holds the
//     `ResourceAny` (an entry in wasmtime's host table);
//   - a borrow (RES_BORROW), valid during a host call: its rep.

const RES_GUEST: u64 = 1 << 63;
const RES_BORROW: u64 = 1 << 62;
const RES_TYPE_BITS: u32 = 30;

/// A store's guest resources: its handles and the types it has seen.
#[derive(Default)]
pub struct ResState {
    /// Types of guest resources, numbered for Go. Few per store: searched.
    types: Vec<ResourceType>,
    handles: Vec<Option<ResourceAny>>,
    free: Vec<u32>,
}

/// A guest resource lifted by `Lift::res`, to finish when the store is
/// available.
pub struct PendingRes {
    slot: *mut u64,
    ty: ResourceType,
    own: Option<ResourceAny>,
}

impl ResState {
    /// Go's number for type `ty`.
    fn type_num(&mut self, ty: ResourceType) -> Result<u64> {
        let k = match self.types.iter().position(|&t| t == ty) {
            Some(k) => k,
            None => {
                self.types.push(ty);
                self.types.len() - 1
            }
        };
        ensure!(k < 1 << RES_TYPE_BITS, "too many resource types");
        Ok(k as u64)
    }

    fn insert(&mut self, r: ResourceAny) -> Result<u64> {
        Ok(match self.free.pop() {
            Some(i) => {
                self.handles[i as usize] = Some(r);
                i as u64
            }
            None => {
                ensure!(self.handles.len() < u32::MAX as usize, "too many resource handles");
                self.handles.push(Some(r));
                self.handles.len() as u64 - 1
            }
        })
    }

    fn get(&self, i: u32) -> Result<ResourceAny> {
        self.handles.get(i as usize).copied().flatten().ok_or_else(|| Error::msg("watigo: unknown resource handle"))
    }

    fn remove(&mut self, i: u32) -> Option<ResourceAny> {
        let r = self.handles.get_mut(i as usize)?.take()?;
        self.free.push(i);
        Some(r)
    }

    /// Enters lifted guest resources in the tables, completes their slots,
    /// and adds owned ones' to `owns`.
    fn finish(&mut self, res: &mut Vec<PendingRes>, owns: &mut Vec<*mut u64>) -> Result<()> {
        for p in res.drain(..) {
            let mut v = self.type_num(p.ty)? << 32;
            if let Some(r) = p.own {
                v |= self.insert(r)?;
                owns.push(p.slot);
            }
            unsafe { *p.slot |= v };
        }
        Ok(())
    }
}

/// Lowers handle `v` (a tape slot) into the instance's table for `t`;
/// returns its index there.
fn lower_res(cx: &mut Cx<'_>, own: bool, t: TypeResourceTableIndex, v: u64) -> Result<u32> {
    let ty = cx.resource_type(t);
    let lo = v as u32;
    let num = ((v >> 32) & ((1 << RES_TYPE_BITS) - 1)) as u32;
    if v & RES_GUEST == 0 {
        ensure!(ty.as_host_dynamic() == Some(num), "mismatched resource types");
        return if own { cx.guest_resource_lower_own(t, lo) } else { cx.guest_resource_lower_borrow(t, lo) };
    }
    let rs = &cx.store.data().res;
    ensure!(rs.types.get(num as usize) == Some(&ty), "mismatched resource types");
    if v & RES_BORROW != 0 {
        ensure!(!own, "cannot lower a `borrow` resource into an `own`");
        return cx.guest_resource_lower_borrow(t, lo);
    }
    let r = rs.get(lo)?;
    let ity = if own { InterfaceType::Own(t) } else { InterfaceType::Borrow(t) };
    let mut out = MaybeUninit::uninit();
    r.linear_lower_to_flat(cx, ity, &mut out)?;
    if own {
        // Moved into the instance: wasmtime's entry is gone.
        cx.store.data_mut().res.remove(lo);
    }
    Ok(unsafe { out.assume_init() }.get_u32())
}

/// Defines resource `name` in instance `iface` as Go's type `payload`.
/// A guest dropping a handle calls Go's destructor.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_clinker_resource(
    l: *mut CLinker,
    strs: *const Bytes, // iface, name
    payload: u32,
    err: *mut *mut GtError,
) -> i32 {
    let s = unsafe { core::slice::from_raw_parts(strs, 2) };
    let l = unsafe { &mut *l };
    let r = (|| {
        ensure!(payload < 1 << RES_TYPE_BITS, "resource type id out of range");
        let iface = unsafe { str_arg(s[0].ptr as *const u8, s[0].len) }?;
        let name = unsafe { str_arg(s[1].ptr as *const u8, s[1].len) }?;
        let ty = ResourceType::host_dynamic(payload);
        let dtor = move |mut store: StoreContextMut<'_, HostData>, rep: u32| -> Result<()> {
            let mut v = ValRaw::u32(rep);
            let id = store.data().id;
            let rc = crate::lend_store(&mut store, || unsafe {
                crate::go::host_call(ptr::null_mut(), id, RESOURCE_DROP_FN | payload as u64, &mut v, 1)
            });
            ensure!(rc == 0, "resource destructor failed");
            Ok(())
        };
        if iface.is_empty() {
            l.linker.root().resource(name, ty, dtor)
        } else {
            l.linker.instance(iface)?.resource(name, ty, dtor)
        }
    })();
    ret(r, err).is_some() as i32
}

/// Returns Go's number for the type of resource `name` exported by
/// interface `iface` of instance `i`: 1 << 32 | the payload for a type
/// implemented in Go, or -1 if there is none.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cinstance_resource(s: *mut GtStore, i: *const Instance, strs: *const Bytes) -> i64 {
    let mut store = unsafe { crate::store_cx(s) };
    let i = unsafe { &*i };
    let st = unsafe { core::slice::from_raw_parts(strs, 2) };
    let (Ok(iface), Ok(name)) =
        (unsafe { str_arg(st[0].ptr as *const u8, st[0].len) }, unsafe { str_arg(st[1].ptr as *const u8, st[1].len) })
    else {
        return -1;
    };
    let ty = if iface.is_empty() {
        i.get_resource(&mut store, name)
    } else {
        i.get_export_index(&mut store, None, iface)
            .and_then(|x| i.get_export_index(&mut store, Some(&x), name))
            .and_then(|x| i.get_resource(&mut store, &x))
    };
    match ty {
        Some(ty) if ty.as_host_dynamic().is_some() => 1 << 32 | ty.as_host_dynamic().unwrap() as i64,
        Some(ty) => store.data_mut().res.type_num(ty).map_or(-1, |k| k as i64),
        None => -1,
    }
}

/// Looks up resource `name` that pre-instantiation `p`'s component exports
/// in interface `iface` (the root if empty). Returns 0 if it exports none,
/// 1 if the component implements it, and 2 if it re-exports one of its
/// imports: then it writes the import's interface (empty for the root), a
/// NUL, and its name to `out`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cpre_resource(p: *const CPre, strs: *const Bytes, out: *mut Bytes) -> i32 {
    let st = unsafe { core::slice::from_raw_parts(strs, 2) };
    let (Ok(iface), Ok(name)) =
        (unsafe { str_arg(st[0].ptr as *const u8, st[0].len) }, unsafe { str_arg(st[1].ptr as *const u8, st[1].len) })
    else {
        return 0;
    };
    let c = unsafe { &*p }.pre.component();
    let engine = c.engine();
    let ct = c.component_type();
    let mut found = None;
    for (ename, item) in ct.exports(engine) {
        match item.ty {
            ComponentItem::Resource(rt) if iface.is_empty() && ename == name => found = Some(rt),
            ComponentItem::ComponentInstance(ci) if ename == iface => {
                for (rname, item) in ci.exports(engine) {
                    if let ComponentItem::Resource(rt) = item.ty {
                        if rname == name {
                            found = Some(rt);
                        }
                    }
                }
            }
            _ => {}
        }
    }
    let Some(want) = found else { return 0 };
    let give = |iface: &str, name: &str| {
        let mut v = Vec::with_capacity(iface.len() + 1 + name.len());
        v.extend_from_slice(iface.as_bytes());
        v.push(0);
        v.extend_from_slice(name.as_bytes());
        give_bytes(v, out);
        2
    };
    for (iname, item) in ct.imports(engine) {
        match item.ty {
            ComponentItem::Resource(rt) if rt == want => return give("", iname),
            ComponentItem::ComponentInstance(ci) => {
                for (rname, item) in ci.exports(engine) {
                    if let ComponentItem::Resource(rt) = item.ty {
                        if rt == want {
                            return give(iname, rname);
                        }
                    }
                }
            }
            _ => {}
        }
    }
    1
}

/// Finds the resource that instance `i`, made from pre-instantiation `p`,
/// exports whose type is Go's number `k` in the store: writes its interface
/// (empty for the root), a NUL, and its name to `out`. Returns 0 if `i`
/// exports no such resource.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cinstance_resource_name(
    s: *mut GtStore,
    p: *const CPre,
    i: *const Instance,
    k: u64,
    out: *mut Bytes,
) -> i32 {
    let mut store = unsafe { crate::store_cx(s) };
    let c = unsafe { &*p }.pre.component();
    let i = unsafe { &*i };
    let Some(&want) = store.data().res.types.get(k as usize) else {
        return 0;
    };
    let engine = c.engine();
    let found = |iface: &str, name: &str| {
        let mut v = Vec::with_capacity(iface.len() + 1 + name.len());
        v.extend_from_slice(iface.as_bytes());
        v.push(0);
        v.extend_from_slice(name.as_bytes());
        give_bytes(v, out);
        1
    };
    for (name, item) in c.component_type().exports(engine) {
        match item.ty {
            ComponentItem::Resource(_) => {
                if i.get_resource(&mut store, name) == Some(want) {
                    return found("", name);
                }
            }
            ComponentItem::ComponentInstance(ci) => {
                let Some(x) = i.get_export_index(&mut store, None, name) else { continue };
                for (rname, item) in ci.exports(engine) {
                    if let ComponentItem::Resource(_) = item.ty {
                        let ty = i.get_export_index(&mut store, Some(&x), rname).and_then(|r| i.get_resource(&mut store, &r));
                        if ty == Some(want) {
                            return found(name, rname);
                        }
                    }
                }
            }
            _ => {}
        }
    }
    0
}

/// Drops guest-implemented handle `v` (a tape slot) that Go owns, running
/// the guest's destructor.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_store_resource_drop(s: *mut GtStore, v: u64) -> *mut GtError {
    let mut store = unsafe { crate::store_cx(s) };
    let r = (|| {
        ensure!(v & (RES_GUEST | RES_BORROW) == RES_GUEST, "watigo: not an owned guest resource handle");
        let r = store.data_mut().res.remove(v as u32).ok_or_else(|| Error::msg("watigo: unknown resource handle"))?;
        r.resource_drop(&mut store)
    })();
    match r {
        Ok(()) => ptr::null_mut(),
        Err(e) => to_error(e),
    }
}

struct Lift<'a, 'b> {
    cx: &'a mut LiftContext<'b>,
    /// Record a fixup for each string and packed list (export results).
    fix: bool,
    arena: &'a mut Option<Box<Arena>>,
    /// Guest resources lifted, to enter in the store's tables once the store
    /// is available again (`ResState::finish`).
    res: &'a mut Vec<PendingRes>,
}

const UTF16_TAG: u32 = 1 << 31;

/// The bits of tape slot `slot` of `n` flags that are flags. Lifting
/// ignores the others, as the canonical ABI does.
fn flags_mask(n: u32, slot: usize) -> u64 {
    match n as usize - 64 * slot {
        r if r >= 64 => !0,
        r => (1 << r) - 1,
    }
}

impl Lift<'_, '_> {
    /// Lifts the handle at index `idx` of the guest's table for `t` and
    /// writes its slot.
    fn res(&mut self, own: bool, t: TypeResourceTableIndex, idx: u32, w: &mut Writer) -> Result<()> {
        let ty = self.cx.resource_type(t);
        if let Some(go) = ty.as_host_dynamic() {
            // Implemented in Go: the rep is Go's, and Go keeps no table entry
            // in wasmtime (as for `Resource<T>`).
            let rep = if own { self.cx.guest_resource_lift_own(t, idx)?.0 } else { self.cx.guest_resource_lift_borrow(t, idx)? };
            if own {
                let p = w.p;
                self.arena().owns.push(p);
            }
            w.put(rep as u64 | (go as u64) << 32);
            return Ok(());
        }
        let slot = w.p;
        if own {
            let r = ResourceAny::linear_lift_from_flat(self.cx, InterfaceType::Own(t), &ValRaw::u32(idx))?;
            self.res.push(PendingRes { slot, ty, own: Some(r) });
            w.put(RES_GUEST);
        } else {
            // A borrow lasts for the host call: kept as its rep, as
            // `ResourceAny` keeps a borrow, and released by wasmtime when the
            // call's scope ends.
            let rep = self.cx.guest_resource_lift_borrow(t, idx)?;
            self.res.push(PendingRes { slot, ty, own: None });
            w.put(RES_GUEST | RES_BORROW | rep as u64);
        }
        Ok(())
    }

    fn arena(&mut self) -> &mut Arena {
        self.arena.get_or_insert_with(|| Box::new(Arena::new()))
    }

    fn mem(&self, ptr: u32, len: usize, align: usize) -> Result<&[u8]> {
        let ptr = ptr as usize;
        ensure!(ptr % align == 0, "pointer not aligned");
        self.cx
            .memory()
            .get(ptr..)
            .and_then(|m| m.get(..len))
            .ok_or_else(|| Error::msg("pointer out of bounds of memory"))
    }

    fn copy_out(&mut self, b: *const u8, n: usize) -> u64 {
        Self::copy_to(self.arena(), b, n)
    }

    fn copy_to(arena: &mut Arena, b: *const u8, n: usize) -> u64 {
        let p = arena.bytes(n);
        unsafe { ptr::copy_nonoverlapping(b, p, n) };
        p as u64
    }

    /// Writes a (pointer, count) pair for `bytes` bytes at `p`. For export
    /// results, records a fixup, and copies the bytes into the arena (unless
    /// `in_arena` already) while the results' total is small enough to
    /// finish the call here.
    fn put_ptr(&mut self, w: &mut Writer, mut p: u64, n: u64, bytes: usize, in_arena: bool) {
        if self.fix && bytes != 0 {
            let slot = w.p;
            let a = self.arena();
            a.fix_bytes += bytes;
            if a.fix_bytes <= INLINE_RESULT_BYTES && !in_arena {
                p = Lift::copy_to(a, p as *const u8, bytes);
            }
            a.fix.push(Fix { slot, bytes: bytes as u64 });
        }
        w.put(p);
        w.put(n);
    }

    fn string(&mut self, ptr: u32, len: u32, w: &mut Writer) -> Result<()> {
        // latin1+utf16 strings are 2-byte aligned whichever they are.
        let (utf16, n, align) = match self.cx.options().string_encoding {
            StringEncoding::Utf8 => {
                self.cx.consume_fuel(len as usize)?;
                let b = self.mem(ptr, len as usize, 1)?;
                core::str::from_utf8(b).map_err(|_| Error::msg("invalid UTF-8 in string"))?;
                let (bp, bn) = (b.as_ptr() as u64, b.len());
                self.put_ptr(w, bp, bn as u64, bn, false);
                return Ok(());
            }
            StringEncoding::Utf16 => (true, len, 2),
            StringEncoding::CompactUtf16 => (len & UTF16_TAG != 0, len & !UTF16_TAG, 2),
        };
        // Transcode to UTF-8 in the arena.
        let s: String = if utf16 {
            self.cx.consume_fuel(n as usize * 2)?;
            let b = self.mem(ptr, n as usize * 2, align)?;
            char::decode_utf16(b.chunks_exact(2).map(|c| u16::from_le_bytes([c[0], c[1]])))
                .collect::<Result<String, _>>()
                .map_err(|_| Error::msg("invalid UTF-16 in string"))?
        } else {
            self.cx.consume_fuel(n as usize)?;
            self.mem(ptr, n as usize, align)?.iter().map(|&b| b as char).collect()
        };
        let p = self.copy_out(s.as_ptr(), s.len());
        self.put_ptr(w, p, s.len() as u64, s.len(), true);
        Ok(())
    }

    fn list(&mut self, pl: &Plan, elem: u32, packed: bool, ptr: u32, n: u32, w: &mut Writer) -> Result<()> {
        let e = pl.n(elem);
        let size = e.size as usize;
        let total = size.checked_mul(n as usize).ok_or_else(|| Error::msg("list too long"))?;
        if packed {
            self.cx.consume_fuel(total)?;
            let bp = self.mem(ptr, total, e.align as usize)?.as_ptr() as u64;
            self.put_ptr(w, bp, n as u64, total, false);
        } else {
            // Charge for the slots Go reads, as wasmtime charges for the
            // values it builds. Aliased elements are charged each time.
            self.mem(ptr, total, e.align as usize)?;
            let es = e.slots as usize;
            self.cx.consume_fuel_array(n as usize, es * 8)?;
            let out = self.arena().slots(es * n as usize);
            for k in 0..n as usize {
                let mut ew = Writer { p: unsafe { out.add(k * es) } };
                self.load(pl, elem, (ptr as usize + k * size) as u32, &mut ew)?;
            }
            w.put(out as u64);
            w.put(n as u64);
        }
        Ok(())
    }

    fn flat(&mut self, pl: &Plan, i: u32, src: &mut core::slice::Iter<'_, ValRaw>, w: &mut Writer) -> Result<()> {
        let node = pl.n(i);
        let mut next = || src.next().copied().ok_or_else(|| Error::msg("too few flat values"));
        match node.kind {
            Kind::Sc(s) => w.put(lift_sc(s, next()?)?),
            Kind::String => {
                let (p, n) = (next()?.get_u32(), next()?.get_u32());
                self.string(p, n, w)?;
            }
            Kind::List { elem, packed } => {
                let (p, n) = (next()?.get_u32(), next()?.get_u32());
                self.list(pl, elem, packed, p, n, w)?;
            }
            Kind::Record { first, n } => {
                for k in first..first + n {
                    self.flat(pl, pl.fields[k as usize].0, src, w)?;
                }
            }
            Kind::Variant { first, n, .. } => {
                let d = next()?.get_u32();
                let payload = pl.case(first, n, d as u64)?;
                w.put(d as u64);
                let before = src.len();
                let mut used = 1;
                if payload != NO_PAYLOAD {
                    self.flat(pl, payload, src, w)?;
                    used += pl.n(payload).slots;
                }
                w.pad((node.slots - used) as usize);
                // Skip the rest of the joined payload.
                let consumed = 1 + before - src.len();
                for _ in consumed..node.flat as usize {
                    src.next();
                }
            }
            Kind::Enum { n, .. } => {
                let d = next()?.get_u32();
                ensure!(d < n, "invalid enum discriminant {d}");
                w.put(d as u64);
            }
            Kind::Flags { n } => {
                let words = (n as usize).div_ceil(32);
                let mut cur = 0u64;
                for wd in 0..words {
                    cur |= (next()?.get_u32() as u64) << (32 * (wd % 2));
                    if wd % 2 == 1 || wd + 1 == words {
                        w.put(cur & flags_mask(n, wd / 2));
                        cur = 0;
                    }
                }
            }
            Kind::Res { own, t } => {
                let idx = next()?.get_u32();
                self.res(own, t, idx, w)?;
            }
        }
        Ok(())
    }

    fn uint(&self, off: u32, size: u32) -> Result<u64> {
        Ok(read_le(self.mem(off, size as usize, 1)?, size))
    }

    fn load(&mut self, pl: &Plan, i: u32, off: u32, w: &mut Writer) -> Result<()> {
        let node = pl.n(i);
        match node.kind {
            Kind::Sc(s) => w.put(load_sc(s, self.uint(off, node.size)?)?),
            Kind::String => {
                let (p, n) = (self.uint(off, 4)? as u32, self.uint(off + 4, 4)? as u32);
                self.string(p, n, w)?;
            }
            Kind::List { elem, packed } => {
                let (p, n) = (self.uint(off, 4)? as u32, self.uint(off + 4, 4)? as u32);
                self.list(pl, elem, packed, p, n, w)?;
            }
            Kind::Record { first, n } => {
                for k in first..first + n {
                    let (f, fo) = pl.fields[k as usize];
                    self.load(pl, f, off + fo, w)?;
                }
            }
            Kind::Variant { first, n, disc, payload: po } => {
                let d = self.uint(off, disc)?;
                let payload = pl.case(first, n, d)?;
                w.put(d);
                let mut used = 1;
                if payload != NO_PAYLOAD {
                    self.load(pl, payload, off + po, w)?;
                    used += pl.n(payload).slots;
                }
                w.pad((node.slots - used) as usize);
            }
            Kind::Enum { n, disc } => {
                let d = self.uint(off, disc)?;
                ensure!(d < n as u64, "invalid enum discriminant {d}");
                w.put(d);
            }
            Kind::Flags { n } => {
                if node.size <= 2 {
                    w.put(self.uint(off, node.size)? & flags_mask(n, 0));
                } else {
                    let words = (n as usize).div_ceil(32);
                    let mut cur = 0u64;
                    for wd in 0..words {
                        cur |= self.uint(off + 4 * wd as u32, 4)? << (32 * (wd % 2));
                        if wd % 2 == 1 || wd + 1 == words {
                            w.put(cur & flags_mask(n, wd / 2));
                            cur = 0;
                        }
                    }
                }
            }
            Kind::Res { own, t } => {
                let idx = self.uint(off, 4)? as u32;
                self.res(own, t, idx, w)?;
            }
        }
        Ok(())
    }
}

/// A Go host function's plans, in the copy of it one component imports
/// (`for_component`): parameters and results for each function type the
/// component imports it with (one, in practice), built at its first call.
/// The copy is dropped with the component's `InstancePre` and the instances
/// made from it, and its plans with it: one list for every component would
/// grow with each component ever linked, and every call would search it.
/// Lookups don't lock:
/// entries are only ever added, at the head of a list, and live as long as
/// the copy.
struct PlanCache {
    head: AtomicPtr<PlanEntry>,
    add: Mutex<()>,
}

struct PlanEntry {
    /// The component's types. A `Weak` keeps their allocation, so no other
    /// component's types can have this address while the entry exists.
    types: Weak<ComponentTypes>,
    ty: TypeFuncIndex,
    params: Plan,
    results: Plan,
    next: *mut PlanEntry,
}

/// The plan entries alive, in every `PlanCache`: for tests to check that
/// plans go with their component (`wg_plan_entries`).
static PLAN_ENTRIES: AtomicUsize = AtomicUsize::new(0);

/// The plan entries alive.
#[unsafe(no_mangle)]
pub extern "C" fn wg_plan_entries() -> usize {
    PLAN_ENTRIES.load(Ordering::Relaxed)
}

// Entries are immutable once published.
unsafe impl Send for PlanCache {}
unsafe impl Sync for PlanCache {}

impl PlanCache {
    const fn new() -> Self {
        PlanCache { head: AtomicPtr::new(ptr::null_mut()), add: Mutex::new(()) }
    }

    /// The plans for function type `ty` of a component with `types`.
    #[inline]
    fn get(&self, types: &Arc<ComponentTypes>, ty: TypeFuncIndex) -> Result<&PlanEntry> {
        if let Some(e) = self.find(types, ty) {
            return Ok(e);
        }
        let _g = self.add.lock();
        if let Some(e) = self.find(types, ty) {
            return Ok(e);
        }
        let f = &types[ty];
        let e = Box::into_raw(Box::new(PlanEntry {
            types: Arc::downgrade(types),
            ty,
            params: Plan::new(types, InterfaceType::Tuple(f.params))?,
            results: Plan::new(types, InterfaceType::Tuple(f.results))?,
            next: self.head.load(Ordering::Relaxed),
        }));
        PLAN_ENTRIES.fetch_add(1, Ordering::Relaxed);
        self.head.store(e, Ordering::Release);
        Ok(unsafe { &*e })
    }

    #[inline]
    fn find(&self, types: &Arc<ComponentTypes>, ty: TypeFuncIndex) -> Option<&PlanEntry> {
        let mut p = self.head.load(Ordering::Acquire);
        while let Some(e) = unsafe { p.as_ref() } {
            if e.ty == ty && Weak::as_ptr(&e.types) == Arc::as_ptr(types) {
                return Some(e);
            }
            p = e.next;
        }
        None
    }
}

impl Drop for PlanCache {
    fn drop(&mut self) {
        let mut p = *self.head.get_mut();
        while !p.is_null() {
            let e = unsafe { Box::from_raw(p) };
            p = e.next;
            PLAN_ENTRIES.fetch_sub(1, Ordering::Relaxed);
        }
    }
}

// ---------------------------------------------------------------------------
// Type descriptors, for checking Go's view of a function's type against the
// component's. Kept in sync with Go's encoder (component/ctype.go). An own or
// borrow names its resource type: Go's id for one Go implements, else 0.

fn put_uleb(out: &mut Vec<u8>, mut v: usize) {
    loop {
        let b = (v & 0x7f) as u8;
        v >>= 7;
        if v == 0 {
            out.push(b);
            return;
        }
        out.push(b | 0x80);
    }
}

fn put_name(out: &mut Vec<u8>, s: &str) {
    put_uleb(out, s.len());
    out.extend_from_slice(s.as_bytes());
}

fn encode_type(ty: &Type, out: &mut Vec<u8>) {
    match ty {
        Type::Bool => out.push(0),
        Type::S8 => out.push(1),
        Type::U8 => out.push(2),
        Type::S16 => out.push(3),
        Type::U16 => out.push(4),
        Type::S32 => out.push(5),
        Type::U32 => out.push(6),
        Type::S64 => out.push(7),
        Type::U64 => out.push(8),
        Type::Float32 => out.push(9),
        Type::Float64 => out.push(10),
        Type::Char => out.push(11),
        Type::String => out.push(12),
        Type::List(l) => {
            out.push(13);
            encode_type(&l.ty(), out);
        }
        Type::Record(r) => {
            out.push(14);
            put_uleb(out, r.fields().len());
            for f in r.fields() {
                put_name(out, f.name);
                encode_type(&f.ty, out);
            }
        }
        Type::Tuple(t) => {
            out.push(15);
            put_uleb(out, t.types().len());
            for ty in t.types() {
                encode_type(&ty, out);
            }
        }
        Type::Variant(v) => {
            out.push(16);
            put_uleb(out, v.cases().len());
            for c in v.cases() {
                put_name(out, c.name);
                encode_opt(&c.ty, out);
            }
        }
        Type::Enum(e) => {
            out.push(17);
            put_uleb(out, e.names().len());
            for n in e.names() {
                put_name(out, n);
            }
        }
        Type::Option(o) => {
            out.push(18);
            encode_type(&o.ty(), out);
        }
        Type::Result(r) => {
            out.push(19);
            encode_opt(&r.ok(), out);
            encode_opt(&r.err(), out);
        }
        Type::Flags(f) => {
            out.push(20);
            put_uleb(out, f.names().len());
            for n in f.names() {
                put_name(out, n);
            }
        }
        Type::Own(r) => {
            out.push(21);
            put_uleb(out, r.as_host_dynamic().map_or(0, |id| id as usize));
        }
        Type::Borrow(r) => {
            out.push(22);
            put_uleb(out, r.as_host_dynamic().map_or(0, |id| id as usize));
        }
        _ => out.push(0xff),
    }
}

fn encode_opt(ty: &Option<Type>, out: &mut Vec<u8>) {
    match ty {
        None => out.push(0),
        Some(ty) => {
            out.push(1);
            encode_type(ty, out);
        }
    }
}

fn encode_func(f: &ComponentFunc) -> Vec<u8> {
    let mut out = Vec::new();
    put_uleb(&mut out, f.params().len());
    for (name, ty) in f.params() {
        put_name(&mut out, name);
        encode_type(&ty, &mut out);
    }
    put_uleb(&mut out, f.results().len());
    for ty in f.results() {
        encode_type(&ty, &mut out);
    }
    out
}

/// A byte buffer handed to Go; freed with `wg_cbytes_free`.
#[repr(C)]
pub struct Bytes {
    ptr: *mut u8,
    len: usize,
}

fn give_bytes(v: Vec<u8>, out: *mut Bytes) {
    let len = v.len();
    let b = Box::into_raw(v.into_boxed_slice());
    unsafe {
        *out = Bytes { ptr: b as *mut u8, len };
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cbytes_free(p: *mut u8, len: usize) {
    if !p.is_null() {
        drop(unsafe { Box::from_raw(ptr::slice_from_raw_parts_mut(p, len)) })
    }
}

// ---------------------------------------------------------------------------
// Components.

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_component_deserialize(
    e: *const Engine,
    bytes: *const u8,
    len: usize,
    err: *mut *mut GtError,
) -> *mut Component {
    let b = unsafe { core::slice::from_raw_parts(bytes, len) };
    let r = unsafe { Component::deserialize(&*e, b) };
    ret(r, err).map_or(ptr::null_mut(), |c| Box::into_raw(Box::new(c)))
}

#[cfg(feature = "compiler")]
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_component_compile(
    e: *const Engine,
    bytes: *const u8,
    len: usize,
    err: *mut *mut GtError,
) -> *mut Component {
    let b = unsafe { core::slice::from_raw_parts(bytes, len) };
    let r = Component::new(unsafe { &*e }, b);
    ret(r, err).map_or(ptr::null_mut(), |c| Box::into_raw(Box::new(c)))
}

#[cfg(feature = "compiler")]
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_component_precompile(
    e: *const Engine,
    bytes: *const u8,
    len: usize,
    out_len: *mut usize,
    err: *mut *mut GtError,
) -> *mut u8 {
    let r = unsafe { &*e }.precompile_component(unsafe { core::slice::from_raw_parts(bytes, len) });
    ret(r, err).map_or(ptr::null_mut(), |v| crate::give_vec(v, out_len))
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_component_free(c: *mut Component) {
    drop(unsafe { Box::from_raw(c) })
}

/// A linker of Go host functions.
pub struct CLinker {
    linker: Linker<HostData>,
}

/// A Go host function's type descriptor, which its `typecheck` checks
/// imports against.
type Decl = Arc<[u8]>;

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_clinker_new(e: *const Engine) -> *mut CLinker {
    Box::into_raw(Box::new(CLinker { linker: Linker::new(unsafe { &*e }) }))
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_clinker_free(l: *mut CLinker) {
    drop(unsafe { Box::from_raw(l) })
}

/// Defines Go host function `id` as `name` in instance `iface` (the root if
/// empty), declared with type descriptor `desc`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_clinker_func(
    l: *mut CLinker,
    strs: *const Bytes, // iface, name, type descriptor
    id: u64,
    err: *mut *mut GtError,
) -> i32 {
    let s = unsafe { core::slice::from_raw_parts(strs, 3) };
    let (iface, iface_len, name, name_len, desc, desc_len) =
        (s[0].ptr as *const u8, s[0].len, s[1].ptr as *const u8, s[1].len, s[2].ptr as *const u8, s[2].len);
    let l = unsafe { &mut *l };
    let r = (|| {
        let iface = unsafe { str_arg(iface, iface_len) }?;
        let name = unsafe { str_arg(name, name_len) }?;
        let decl: Decl = Arc::from(unsafe { core::slice::from_raw_parts(desc, desc_len) });
        let f = GoHostFn { id, decl, plans: PlanCache::new() };
        if iface.is_empty() {
            l.linker.root().func_new_raw(name, f)?;
        } else {
            l.linker.instance(iface)?.func_new_raw(name, f)?;
        }
        Ok(())
    })();
    ret(r, err).is_some() as i32
}

/// Defines core module `name` in `iface` (the root if empty) as `m`, for
/// components that import a core module.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_clinker_module(
    l: *mut CLinker,
    strs: *const Bytes, // iface, name
    m: *const wasmtime::Module,
    err: *mut *mut GtError,
) -> i32 {
    let s = unsafe { core::slice::from_raw_parts(strs, 2) };
    let l = unsafe { &mut *l };
    let r = (|| {
        let iface = unsafe { str_arg(s[0].ptr as *const u8, s[0].len) }?;
        let name = unsafe { str_arg(s[1].ptr as *const u8, s[1].len) }?;
        let m = unsafe { &*m };
        if iface.is_empty() {
            l.linker.root().module(name, m)
        } else {
            l.linker.instance(iface)?.module(name, m)
        }
    })();
    ret(r, err).is_some() as i32
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_clinker_instantiate(
    s: *mut GtStore,
    l: *const CLinker,
    c: *const Component,
    err: *mut *mut GtError,
) -> *mut Instance {
    let mut store = unsafe { crate::store_cx(s) };
    let (l, c) = unsafe { (&*l, &*c) };
    let r = l.linker.instantiate(&mut store, c);
    ret(r, err).map_or(ptr::null_mut(), |i| Box::into_raw(Box::new(i)))
}

/// A component with its imports type-checked and resolved against a linker,
/// once. Shared by any number of stores and threads: wasmtime's
/// `InstancePre` is `Send + Sync` and `instantiate` takes `&self`.
pub struct CPre {
    pre: InstancePre<HostData>,
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_clinker_instantiate_pre(
    l: *const CLinker,
    c: *const Component,
    err: *mut *mut GtError,
) -> *mut CPre {
    let (l, c) = unsafe { (&*l, &*c) };
    let r = l.linker.instantiate_pre(c);
    ret(r, err).map_or(ptr::null_mut(), |pre| Box::into_raw(Box::new(CPre { pre })))
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cpre_free(p: *mut CPre) {
    drop(unsafe { Box::from_raw(p) })
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cpre_instantiate(
    s: *mut GtStore,
    p: *const CPre,
    err: *mut *mut GtError,
) -> *mut Instance {
    let mut store = unsafe { crate::store_cx(s) };
    let r = unsafe { &*p }.pre.instantiate(&mut store);
    ret(r, err).map_or(ptr::null_mut(), |i| Box::into_raw(Box::new(i)))
}

/// Looks up exported function `name`, in exported instance `iface` unless it
/// is empty, before instantiation: writes its index to `out` and describes
/// its type in `desc`. The index finds the function in any instance of the
/// component without a string lookup. It is plain data (Go keeps a copy) and
/// names its component, so using it with another component finds nothing.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cpre_func(
    p: *const CPre,
    strs: *const Bytes, // iface, name
    desc: *mut Bytes,
    out: *mut ComponentExportIndex,
) -> i32 {
    const _: () = assert!(size_of::<ComponentExportIndex>() == 16 && align_of::<ComponentExportIndex>() <= 8);
    let names = unsafe { core::slice::from_raw_parts(strs, 2) };
    let (Ok(iface), Ok(name)) = (unsafe { str_arg(names[0].ptr as *const u8, names[0].len) }, unsafe {
        str_arg(names[1].ptr as *const u8, names[1].len)
    }) else {
        return 0;
    };
    let c = unsafe { &*p }.pre.component();
    let parent = if iface.is_empty() {
        None
    } else {
        match c.get_export_index(None, iface) {
            Some(p) => Some(p),
            None => return 0,
        }
    };
    let Some((ComponentItem::ComponentFunc(ty), idx)) = c.get_export(parent.as_ref(), name) else {
        return 0;
    };
    give_bytes(encode_func(&ty), desc);
    unsafe { out.write(idx) };
    1
}

/// The function at export index `x` in instance `i`; null if `x` belongs to
/// another component.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cinstance_func_at(
    s: *mut GtStore,
    i: *const Instance,
    x: *const ComponentExportIndex,
) -> *mut CFunc {
    let mut store = unsafe { crate::store_cx(s) };
    match unsafe { &*i }.get_func(&mut store, unsafe { &*x }) {
        Some(func) => Box::into_raw(Box::new(CFunc { func, params: OnceCell::new(), results: OnceCell::new(), pending: Cell::new(None) })),
        None => ptr::null_mut(),
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cinstance_free(i: *mut Instance) {
    drop(unsafe { Box::from_raw(i) })
}

/// Looks up exported function `name`, in exported instance `iface` unless
/// it is empty, and describes its type in `desc`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cinstance_func(
    s: *mut GtStore,
    i: *const Instance,
    strs: *const Bytes, // iface, name
    desc: *mut Bytes,
) -> *mut CFunc {
    let names = unsafe { core::slice::from_raw_parts(strs, 2) };
    let (iface, iface_len, name, name_len) =
        (names[0].ptr as *const u8, names[0].len, names[1].ptr as *const u8, names[1].len);
    let mut store = unsafe { crate::store_cx(s) };
    let inst = unsafe { &*i };
    let (Ok(iface), Ok(name)) = (unsafe { str_arg(iface, iface_len) }, unsafe { str_arg(name, name_len) }) else {
        return ptr::null_mut();
    };
    let parent = if iface.is_empty() {
        None
    } else {
        match inst.get_export_index(&mut store, None, iface) {
            Some(p) => Some(p),
            None => return ptr::null_mut(),
        }
    };
    let Some(idx) = inst.get_export_index(&mut store, parent.as_ref(), name) else {
        return ptr::null_mut();
    };
    let Some(f) = inst.get_func(&mut store, &idx) else {
        return ptr::null_mut();
    };
    give_bytes(encode_func(&f.ty(&store)), desc);
    Box::into_raw(Box::new(CFunc { func: f, params: OnceCell::new(), results: OnceCell::new(), pending: Cell::new(None) }))
}

/// An exported function and its plans, built at its first call. Used by one
/// store, so by one thread at a time.
///
/// A host function may call the function again while a call of it is in
/// progress, so calls share it (`&CFunc`): its plans are set once, at the
/// first call, and `pending` is only set once the call's guest code is done.
pub struct CFunc {
    func: Func,
    params: OnceCell<Plan>,
    results: OnceCell<Plan>,
    /// The post-return call of a call whose results Go is copying.
    pending: Cell<Option<PostReturn>>,
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cfunc_free(f: *mut CFunc) {
    drop(unsafe { Box::from_raw(f) })
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_arena_new() -> *mut Arena {
    Box::into_raw(Box::new(Arena::new()))
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_arena_free(a: *mut Arena) {
    drop(unsafe { Box::from_raw(a) })
}

/// The plan in `cell`, made from `ty` the first time.
fn plan<'a>(cell: &'a OnceCell<Plan>, types: &ComponentTypes, ty: InterfaceType) -> Result<&'a Plan> {
    if let Some(p) = cell.get() {
        return Ok(p);
    }
    let p = Plan::new(types, ty)?;
    Ok(cell.get_or_init(|| p))
}

/// Calls `f` with arguments from tape `params`, writing its results to tape
/// `results`.
///
/// Strings and packed lists in the results are listed in `arena`'s fixups,
/// for Go to copy into its own memory. They point into the instance's
/// memory, which the post-return call may free:
/// - Up to `INLINE_RESULT_BYTES` in all, they are copied into the arena and
///   the call is finished here. A second copy that small costs less than
///   returning to Go first.
/// - Above that, the call is left unfinished: Go copies them, then calls
///   `wg_cfunc_finish` to run the post-return call. Large results are copied
///   once.
///
/// Compound lists' slots live in `arena` until its next use.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cfunc_call(
    s: *mut GtStore,
    f: *mut CFunc,
    params: *const u64,
    results: *mut u64,
    arena: *mut Arena,
) -> *mut GtError {
    let mut store = unsafe { crate::store_cx(s) };
    let CFunc { func, params: pp, results: rp, pending } = unsafe { &*f };
    // The arena is Go's (wg_arena_new); lend it to the lift without freeing it.
    let mut arena = Some(unsafe { Box::from_raw(arena) });
    arena.as_mut().unwrap().reset();
    // Defer the post-return call if the results may point into memory (or
    // aren't planned yet).
    let defer = rp.get().is_none_or(|p| p.has_ptrs);
    let mut post = None;
    let mut res = Vec::new();
    let mut r = unsafe {
        func.call_raw_dynamic(
            &mut store,
            if defer { Some(&mut post) } else { None },
            |cx, ty, dst| plan(pp, cx.types, ty)?.lower(cx, params, dst, MAX_FLAT_PARAMS, None),
            |cx, ty, src| {
                let mut l = Lift { cx, fix: true, arena: &mut arena, res: &mut res };
                plan(rp, l.cx.types, ty)?.lift(&mut l, src, MAX_FLAT_RESULTS, None, results).map(|_| ())
            },
        )
    };
    let mut arena = arena.unwrap();
    if r.is_ok() && !res.is_empty() {
        r = store.data_mut().res.finish(&mut res, &mut arena.owns);
        if r.is_err() {
            // The call itself succeeded: still end it, so the guest's
            // post-return runs. The results are dropped, so nothing is
            // copied first.
            if let Some(p) = post.take() {
                let _ = unsafe { p.finish(&mut store) };
            }
        }
    }
    if let (Ok(()), Some(p)) = (&r, post) {
        if arena.fix_bytes <= INLINE_RESULT_BYTES {
            // Already copied into the arena by the lift.
            r = unsafe { p.finish(&mut store) };
        } else {
            pending.set(Some(p));
            arena.unfinished = 1;
        }
    }
    if r.is_err() {
        arena.fix.clear();
    }
    // The handles lifted stay listed whatever happened: Go drops them.
    if !arena.fix.is_empty() || !arena.owns.is_empty() {
        arena.publish();
    }
    // Hand the arena back to Go, which owns it.
    let _ = Box::into_raw(arena);
    match r {
        Ok(()) => ptr::null_mut(),
        Err(e) => to_error(e),
    }
}

/// Results up to this size are copied into the arena before the post-return
/// call, rather than by Go after it.
const INLINE_RESULT_BYTES: usize = 1024;

/// Finishes a call `wg_cfunc_call` left unfinished, after Go has copied the
/// results.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_cfunc_finish(s: *mut GtStore, f: *mut CFunc) -> *mut GtError {
    let f = unsafe { &*f };
    let r = match f.pending.take() {
        Some(p) => unsafe { p.finish(crate::store_cx(s)) },
        None => Err(Error::msg("watigo: no call to finish")),
    };
    match r {
        Ok(()) => ptr::null_mut(),
        Err(e) => to_error(e),
    }
}

/// Sets the hostcall fuel: the most bytes of strings and lists (and list
/// elements' slots) one lift may read out of an instance, counting aliased
/// data each time it is referenced. As in wasmtime, which defaults to 128 MiB.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_store_set_hostcall_fuel(s: *mut GtStore, fuel: usize) {
    unsafe { crate::store_cx(s) }.set_hostcall_fuel(fuel)
}

// ---------------------------------------------------------------------------
// Go host functions.

/// A Go host function: the one the linker defines, whose plans stay empty,
/// or a component's copy of it, which is the one called.
struct GoHostFn {
    id: u64,
    decl: Decl,
    plans: PlanCache,
}

/// What a host call hands Go; mirrors Go's `hostCallFrame`. Go points
/// `results` at a tape it owns (sized from the function's type, which it
/// knows), and keeps it until the next host call at the same depth.
#[repr(C)]
struct HostCallFrame {
    params: *const u64,
    nparams: usize,
    results: *const u64,
    /// The slots of the `own` handles in the parameters (`Arena::owns`).
    owns: *const *mut u64,
    nowns: usize,
}

/// The parameters of the host calls in progress on one native stack: a
/// frame per nesting depth, reused from call to call. A host call's
/// parameters must outlive `lift_params` until Go is done with them, and
/// host calls on a native stack nest strictly, so they live here rather than
/// in `HostParams`, which wasmtime moves by value several times per call
/// (it was 104 bytes: three copies and a drop per call). Lifting allocates
/// nothing once the frames have grown. One per native stack, in its header
/// (`platform::PARAM_FRAMES_SLOT`), made on first use, and freed with the
/// stack (`free_param_frames`).
struct ParamFrames {
    frames: Vec<ParamFrame>,
    depth: usize,
}

struct ParamFrame {
    tape: Vec<u64>,
    arena: Option<Box<Arena>>,
    /// Guest resources lifted, to enter in the store's tables in `run`.
    res: Vec<PendingRes>,
}

/// Frees the frames in a native stack's `PARAM_FRAMES_SLOT`, `slot`
/// (`platform::wg_stack_free`).
pub(crate) unsafe fn free_param_frames(slot: *mut *mut u8) {
    let fs = unsafe { *slot } as *mut ParamFrames;
    if !fs.is_null() {
        drop(unsafe { Box::from_raw(fs) });
        unsafe { *slot = ptr::null_mut() };
    }
}

impl ParamFrames {
    /// This native stack's frames.
    fn get() -> *mut ParamFrames {
        let slot = crate::platform::stack_slot(crate::platform::PARAM_FRAMES_SLOT) as *mut *mut ParamFrames;
        unsafe {
            if (*slot).is_null() {
                *slot = Box::into_raw(Box::new(ParamFrames { frames: Vec::new(), depth: 0 }));
            }
            *slot
        }
    }
}

/// A host call's parameters: a handle to the innermost frame of this native
/// stack's `ParamFrames`, which it pushed and pops when dropped.
pub struct HostParams {
    frames: *mut ParamFrames,
    /// Tape slots written.
    len: usize,
    /// The plan of the results, in the function's `PlanCache`.
    results: *const Plan,
}

impl HostParams {
    /// Pushes a frame with a zeroed tape of `slots` slots.
    fn push(slots: usize) -> HostParams {
        let fs = unsafe { &mut *ParamFrames::get() };
        if fs.frames.len() == fs.depth {
            fs.frames.push(ParamFrame { tape: Vec::new(), arena: None, res: Vec::new() });
        }
        let f = &mut fs.frames[fs.depth];
        fs.depth += 1;
        f.tape.clear();
        f.tape.resize(slots, 0);
        HostParams { frames: fs, len: 0, results: ptr::null() }
    }

    fn frame(&mut self) -> &mut ParamFrame {
        let fs = unsafe { &mut *self.frames };
        &mut fs.frames[fs.depth - 1]
    }
}

impl Drop for HostParams {
    fn drop(&mut self) {
        let f = self.frame();
        if let Some(a) = &mut f.arena {
            a.reset();
        }
        f.res.clear();
        unsafe { (*self.frames).depth -= 1 };
    }
}

// The frames belong to the native stack, which only one goroutine uses at a
// time.
unsafe impl Send for HostParams {}

/// A results tape (native memory Go owns: `rt.Tape`), and its plan.
pub struct HostResults(*const u64, *const Plan);

// Go keeps the tape alive and unchanged until the results are lowered.
unsafe impl Send for HostResults {}
unsafe impl Sync for HostResults {}

impl RawHostFn<HostData> for GoHostFn {
    type Params = HostParams;
    type Results = HostResults;

    fn for_component(&self) -> Result<Self> {
        Ok(GoHostFn { id: self.id, decl: self.decl.clone(), plans: PlanCache::new() })
    }

    fn typecheck(&self, ty: &ComponentFunc) -> Result<()> {
        ensure!(*self.decl == *encode_func(ty), "the host function's declared type does not match");
        Ok(())
    }

    fn lift_params(&self, cx: &mut LiftContext<'_>, ty: TypeFuncIndex, src: Source<'_>) -> Result<HostParams> {
        let plans = self.plans.get(cx.types, ty)?;
        let pp = &plans.params;
        let mut p = HostParams::push(pp.slots());
        p.results = &plans.results;
        let f = p.frame();
        let out = f.tape.as_mut_ptr();
        let mut l = Lift { cx, fix: false, arena: &mut f.arena, res: &mut f.res };
        p.len = match src {
            Source::Flat(v) => pp.lift(&mut l, v, usize::MAX, None, out)?,
            Source::Memory(off) => pp.lift(&mut l, &[], 0, Some(off), out)?,
        };
        Ok(p)
    }

    fn run(&self, mut store: StoreContextMut<'_, HostData>, mut p: HostParams) -> Result<HostResults> {
        let len = p.len;
        let f = p.frame();
        if !f.res.is_empty() {
            let owns = &mut f.arena.get_or_insert_with(|| Box::new(Arena::new())).owns;
            store.data_mut().res.finish(&mut f.res, owns)?;
        }
        let (owns, nowns) = f.arena.as_ref().map_or((ptr::null(), 0), |a| (a.owns.as_ptr(), a.owns.len()));
        let mut frame = HostCallFrame { params: f.tape.as_ptr(), nparams: len, results: ptr::null(), owns, nowns };
        let rp = p.results;
        let id = store.data().id;
        let rc = crate::lend_store(&mut store, || unsafe {
            crate::go::host_call(
                &mut frame as *mut HostCallFrame as *mut c_void,
                id,
                self.id | COMPONENT_HOST_FN,
                ptr::null_mut(),
                0,
            )
        });
        drop(p); // pops its frame; nested host calls have popped theirs
        ensure!(rc == 0, "host function failed");
        Ok(HostResults(frame.results, rp))
    }

    fn lower_results(&self, cx: &mut Cx<'_>, _: TypeFuncIndex, r: HostResults, dst: Destination<'_>) -> Result<()> {
        let rp = unsafe { &*r.1 };
        match dst {
            Destination::Flat(v) => rp.lower(cx, r.0, v, usize::MAX, None),
            Destination::Memory(off) => rp.lower(cx, r.0, &mut [], 0, Some(off)),
        }
    }
}
