//! References held for Go: anyref, externref, exnref and funcref values, and
//! their subtypes, kept in a per-store table and passed to Go as handles.
//!
//! A raw GC reference is an unrooted index into the GC heap, which a
//! collection may free or move, and a raw funcref is a pointer into the
//! store, so Go never sees either. A function with references in its type
//! has a `RefSig`. Calling it, Go's handles are
//! turned into raw references (`to_raws`, which checks their types), and
//! the raw references it returns into new handles (`from_raws`). A host
//! function with one does the reverse.
//!
//! A handle is a slot's index + 1, with the slot's generation in the high 32
//! bits, so a stale handle is an error, not some other reference. 0 is null.
//! A handle made during a host call (passed to it, returned by a call it
//! makes, or made by it) is scoped: it is released when the host function
//! returns, unless kept (`Refs::keep`). Others are released by Go, or with
//! the store.

use alloc::boxed::Box;
use alloc::format;
use alloc::sync::Arc;
use alloc::vec::Vec;
use wasmtime::{
    AnyRef, Error, ExnRef, ExternRef, Func, FuncType, HeapTopType, HeapType, OwnedRooted,
    RefType, Result, RootScope, StoreContextMut, Val, ValRaw, ValType, ensure,
};

use crate::HostData;
use crate::platform::Mutex;

#[derive(Clone)]
enum Root {
    Any(OwnedRooted<AnyRef>),
    Extern(OwnedRooted<ExternRef>),
    Exn(OwnedRooted<ExnRef>),
    /// Functions belong to the store, which keeps them until it is freed.
    Func(Func),
}

impl Root {
    fn kind(&self) -> &'static str {
        match self {
            Root::Any(_) => "anyref",
            Root::Extern(_) => "externref",
            Root::Exn(_) => "exnref",
            Root::Func(_) => "funcref",
        }
    }
}

struct Slot {
    generation: u32,
    scoped: bool,
    root: Option<Root>,
}

pub(crate) struct Refs {
    slots: Vec<Slot>,
    free: Vec<u32>,
    /// Handles made during host calls, innermost call's last.
    scoped: Vec<u64>,
    /// Host calls in progress.
    depth: u32,
    /// Go values (`GoValue::id`) whose externrefs have been collected.
    dead: Arc<Mutex<Vec<u64>>>,
}

impl Default for Refs {
    fn default() -> Self {
        Refs {
            slots: Vec::new(),
            free: Vec::new(),
            scoped: Vec::new(),
            depth: 0,
            dead: Arc::new(Mutex::new(Vec::new())),
        }
    }
}

fn bad_handle(h: u64) -> Error {
    Error::msg(format!("Ref {h:#x} is released, or isn't from this store"))
}

impl Refs {
    fn insert(&mut self, root: Root) -> u64 {
        let scoped = self.depth > 0;
        let i = match self.free.pop() {
            Some(i) => i as usize,
            None => {
                self.slots.push(Slot { generation: 1, scoped: false, root: None });
                self.slots.len() - 1
            }
        };
        let slot = &mut self.slots[i];
        slot.root = Some(root);
        slot.scoped = scoped;
        let h = (slot.generation as u64) << 32 | (i as u64 + 1);
        if scoped {
            self.scoped.push(h);
        }
        h
    }

    fn slot(&mut self, h: u64) -> Result<&mut Slot> {
        let i = (h as u32).wrapping_sub(1) as usize;
        match self.slots.get_mut(i) {
            Some(s) if s.generation == (h >> 32) as u32 && s.root.is_some() => Ok(s),
            _ => Err(bad_handle(h)),
        }
    }

    fn get(&mut self, h: u64) -> Result<Root> {
        Ok(self.slot(h)?.root.clone().unwrap())
    }

    pub(crate) fn release(&mut self, h: u64) -> Result<()> {
        if h == 0 {
            return Ok(());
        }
        let s = self.slot(h)?;
        s.root = None;
        s.generation = s.generation.wrapping_add(1).max(1);
        self.free.push((h as u32) - 1);
        Ok(())
    }

    /// Keeps a scoped handle past its host call.
    pub(crate) fn keep(&mut self, h: u64) -> Result<()> {
        if h != 0 {
            self.slot(h)?.scoped = false;
        }
        Ok(())
    }

    /// A host call begins; returns the mark to pass to `exit`.
    pub(crate) fn enter(&mut self) -> usize {
        self.depth += 1;
        self.scoped.len()
    }

    /// A host call ends: releases the handles made in it and not kept.
    pub(crate) fn exit(&mut self, mark: usize) {
        self.depth -= 1;
        while self.scoped.len() > mark {
            let h = self.scoped.pop().unwrap();
            if let Ok(s) = self.slot(h) {
                if s.scoped {
                    let _ = self.release(h);
                }
            }
        }
    }

    /// Takes the ids of Go values whose externrefs have been collected.
    pub(crate) fn take_dead(&mut self, buf: &mut [u64]) -> usize {
        let mut dead = self.dead.lock();
        let n = buf.len().min(dead.len());
        let from = dead.len() - n;
        buf[..n].copy_from_slice(&dead[from..]);
        dead.truncate(from);
        n
    }
}

/// An externref's host data: a Go value, by its id in the store's Go table.
struct GoValue {
    id: u64,
    dead: Arc<Mutex<Vec<u64>>>,
}

impl Drop for GoValue {
    fn drop(&mut self) {
        self.dead.lock().push(self.id);
    }
}

/// A new externref for Go value `id`.
pub(crate) fn new_extern(cx: &mut StoreContextMut<'_, HostData>, id: u64) -> Result<u64> {
    let dead = cx.data().refs.dead.clone();
    let root = {
        let mut scope = RootScope::new(&mut *cx);
        let r = ExternRef::new(&mut scope, GoValue { id, dead })?;
        r.to_owned_rooted(&mut scope)?
    };
    Ok(cx.data_mut().refs.insert(Root::Extern(root)))
}

/// The id of the Go value externref `h` holds.
pub(crate) fn extern_value(cx: &mut StoreContextMut<'_, HostData>, h: u64) -> Result<u64> {
    ensure!(h != 0, "Ref is null");
    let root = cx.data_mut().refs.get(h)?;
    let Root::Extern(r) = root else {
        return Err(Error::msg(format!("Ref is an {}, not an externref", root.kind())));
    };
    match r.data(&*cx)?.and_then(|d| d.downcast_ref::<GoValue>()) {
        Some(v) => Ok(v.id),
        None => Err(Error::msg("externref doesn't hold a Go value")),
    }
}

/// Where a function's type has references: (index, type) of each parameter
/// and result that is one.
pub(crate) struct RefSig {
    params: Vec<(usize, RefType)>,
    results: Vec<(usize, RefType)>,
}

fn refs(tys: impl Iterator<Item = ValType>) -> Vec<(usize, RefType)> {
    tys.enumerate()
        .filter_map(|(i, t)| match t {
            ValType::Ref(r) if r.heap_type().top() != HeapTopType::Cont => Some((i, r)),
            _ => None,
        })
        .collect()
}

/// ty's `RefSig`, if it has references.
pub(crate) fn sig(ty: &FuncType) -> Option<Box<RefSig>> {
    let sig = RefSig { params: refs(ty.params()), results: refs(ty.results()) };
    (!sig.params.is_empty() || !sig.results.is_empty()).then(|| Box::new(sig))
}

/// Replaces the handles at `at` in `vals` with raw references, checking
/// their types.
fn to_raws(cx: &mut StoreContextMut<'_, HostData>, vals: &mut [ValRaw], at: &[(usize, RefType)], what: &str) -> Result<()> {
    for (i, ty) in at {
        let h = vals[*i].get_u64();
        let top = ty.heap_type().top();
        vals[*i] = if h == 0 {
            ensure!(ty.is_nullable(), "{what} {i}: null, for type {ty}");
            ValRaw::u64(0)
        } else {
            let root = cx.data_mut().refs.get(h).map_err(|e| Error::msg(format!("{what} {i}: {e}")))?;
            let ok = match (&root, top) {
                (Root::Any(r), HeapTopType::Any) => r.matches_ty(&*cx, ty.heap_type())?,
                (Root::Extern(_), HeapTopType::Extern) => matches!(ty.heap_type(), HeapType::Extern),
                (Root::Exn(r), HeapTopType::Exn) => r.matches_ty(&*cx, ty.heap_type())?,
                (Root::Func(f), HeapTopType::Func) => match ty.heap_type() {
                    HeapType::Func => true,
                    HeapType::ConcreteFunc(ft) => f.matches_ty(&*cx, ft),
                    _ => false,
                },
                _ => false,
            };
            ensure!(ok, "{what} {i}: an {} that isn't a {ty}", root.kind());
            match root {
                Root::Any(r) => ValRaw::anyref(r.to_raw(&mut *cx)?),
                Root::Extern(r) => ValRaw::externref(r.to_raw(&mut *cx)?),
                Root::Exn(r) => ValRaw::exnref(r.to_raw(&mut *cx)?),
                Root::Func(f) => ValRaw::funcref(f.to_raw(&mut *cx)),
            }
        };
    }
    Ok(())
}

/// Replaces the raw references at `at` in `vals` with new handles.
fn from_raws(cx: &mut StoreContextMut<'_, HostData>, vals: &mut [ValRaw], at: &[(usize, RefType)]) -> Result<()> {
    let mut roots = Vec::with_capacity(at.len());
    {
        let mut scope = RootScope::new(&mut *cx);
        for (i, ty) in at {
            let v = vals[*i];
            let root = match ty.heap_type().top() {
                HeapTopType::Any => match AnyRef::from_raw(&mut scope, v.get_anyref()) {
                    Some(r) => Some(Root::Any(r.to_owned_rooted(&mut scope)?)),
                    None => None,
                },
                HeapTopType::Extern => match ExternRef::from_raw(&mut scope, v.get_externref()) {
                    Some(r) => Some(Root::Extern(r.to_owned_rooted(&mut scope)?)),
                    None => None,
                },
                // A raw funcref from wasm is a function of this store.
                HeapTopType::Func => unsafe { Func::from_raw(&mut scope, v.get_funcref()) }.map(Root::Func),
                _ => match ExnRef::from_raw(&mut scope, v.get_exnref()) {
                    Some(r) => Some(Root::Exn(r.to_owned_rooted(&mut scope)?)),
                    None => None,
                },
            };
            roots.push((*i, root));
        }
    }
    let refs = &mut cx.data_mut().refs;
    for (i, root) in roots {
        vals[i] = ValRaw::u64(root.map_or(0, |r| refs.insert(r)));
    }
    Ok(())
}

/// Calls `f`, which has references in its type, with Go's handles.
pub(crate) fn call(cx: &mut StoreContextMut<'_, HostData>, f: &Func, sig: &RefSig, vals: &mut [ValRaw]) -> Result<()> {
    to_raws(cx, vals, &sig.params, "argument")?;
    unsafe { f.call_unchecked(&mut *cx, vals as *mut [ValRaw])? };
    from_raws(cx, vals, &sig.results)
}

/// Runs a host function with references in its type: `go` runs it with
/// handles. Inside the host call (`lend_store`).
pub(crate) fn host(cx: &mut StoreContextMut<'_, HostData>, sig: &RefSig, vals: &mut [ValRaw], go: impl FnOnce(&mut [ValRaw]) -> Result<()>) -> Result<()> {
    from_raws(cx, vals, &sig.params)?;
    go(vals)?;
    to_raws(cx, vals, &sig.results, "result")
}

/// `v` as Go's raw 64-bit value, as `Func.Call` passes it: integers
/// zero-extended, floats as their bits, references as new handles.
pub(crate) fn val_to_raw(cx: &mut StoreContextMut<'_, HostData>, v: Val) -> Result<u64> {
    let root = match v {
        Val::I32(x) => return Ok(x as u32 as u64),
        Val::I64(x) => return Ok(x as u64),
        Val::F32(b) => return Ok(b as u64),
        Val::F64(b) => return Ok(b),
        Val::V128(_) => return Err(Error::msg("a v128 value takes two 64-bit words")),
        Val::FuncRef(f) => f.map(Root::Func),
        Val::AnyRef(r) => r.map(|r| r.to_owned_rooted(&mut *cx).map(Root::Any)).transpose()?,
        Val::ExternRef(r) => r.map(|r| r.to_owned_rooted(&mut *cx).map(Root::Extern)).transpose()?,
        Val::ExnRef(r) => r.map(|r| r.to_owned_rooted(&mut *cx).map(Root::Exn)).transpose()?,
        v => return Err(Error::msg(format!("a {:?} value can't be passed to Go", v.ty(&*cx)?))),
    };
    Ok(root.map_or(0, |r| cx.data_mut().refs.insert(r)))
}

/// Go's raw value `raw` as a value of type `ty`: the reverse of
/// `val_to_raw`. GC references are rooted in the current scope.
pub(crate) fn raw_to_val(cx: &mut StoreContextMut<'_, HostData>, raw: u64, ty: &ValType) -> Result<Val> {
    let r = match ty {
        ValType::I32 => return Ok(Val::I32(raw as i32)),
        ValType::I64 => return Ok(Val::I64(raw as i64)),
        ValType::F32 => return Ok(Val::F32(raw as u32)),
        ValType::F64 => return Ok(Val::F64(raw)),
        ValType::V128 => return Err(Error::msg("a v128 value takes two 64-bit words")),
        ValType::Ref(r) => r,
    };
    let top = r.heap_type().top();
    if raw == 0 {
        return Ok(Val::null_ref(r.heap_type()));
    }
    let root = cx.data_mut().refs.get(raw)?;
    Ok(match (root, top) {
        (Root::Any(o), HeapTopType::Any) => Val::AnyRef(Some(o.to_rooted(&mut *cx))),
        (Root::Extern(o), HeapTopType::Extern) => Val::ExternRef(Some(o.to_rooted(&mut *cx))),
        (Root::Exn(o), HeapTopType::Exn) => Val::ExnRef(Some(o.to_rooted(&mut *cx))),
        (Root::Func(f), HeapTopType::Func) => Val::FuncRef(Some(f)),
        (root, _) => return Err(Error::msg(format!("an {} isn't a {r}", root.kind()))),
    })
}
