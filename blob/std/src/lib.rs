//! A stand-in `std` for wasmtime's compile pipeline, which uses `std` paths
//! (`std::collections::HashMap`, `std::sync::Mutex`, `std::path::Path`, ...)
//! but nothing of the operating system. The blob has no operating system, so
//! the vendored wasmtime, wasmtime-environ and wasmtime-cranelift depend on
//! this crate renamed to `std`:
//!
//! ```toml
//! [dependencies.std]
//! package = "watigo-blob-std"
//! path = "../../std"
//! ```
//!
//! Cargo passes it to rustc as `--extern std=...`, which takes the place of
//! the real `std`, so their source compiles unchanged. In `#![no_std]` crates
//! (wasmtime, wasmtime-environ) that makes `std::` paths resolve here. In a
//! normal crate (wasmtime-cranelift) the `extern crate std` and the prelude
//! that rustc adds come from here too: see [`prelude`].
//!
//! Most of it re-exports `core` and `alloc`, which `std` itself does. The rest
//! stands in for the parts that `std` builds on the operating system:
//! `HashMap` and `HashSet` come from hashbrown, [`sync::Mutex`] spins, and
//! [`path`] treats paths as names. There is no `fs`, `io`, `thread` or `time`:
//! code that uses them has to stay behind wasmtime's `std` feature, which the
//! blob doesn't enable.

#![no_std]

extern crate alloc as alloc_crate;

// `alloc`'s modules extend `core`'s (`alloc::fmt` adds `format`, for
// example); named imports take precedence over the glob.
pub use alloc_crate::{alloc, borrow, boxed, fmt, format, rc, slice, str, string, vec};
pub use core::*;

pub mod collections {
    pub use alloc_crate::collections::*;
    pub use hashbrown::{HashMap, HashSet, hash_map, hash_set};
}

pub mod sync {
    pub use alloc_crate::sync::*;
    pub use core::sync::*;

    use core::cell::UnsafeCell;
    use core::ops::{Deref, DerefMut};
    use core::sync::atomic::{AtomicBool, Ordering};

    /// `std::sync::Mutex`'s shape on a spin lock: the compile pipeline locks
    /// it only briefly, for a push or pop on Cranelift's and Winch's pools
    /// of compiler contexts. `lock` can't fail, as there is no poisoning.
    #[derive(Default)]
    pub struct Mutex<T> {
        locked: AtomicBool,
        data: UnsafeCell<T>,
    }

    // SAFETY: `lock` gives one thread at a time access to `data`.
    unsafe impl<T: Send> Send for Mutex<T> {}
    unsafe impl<T: Send> Sync for Mutex<T> {}

    impl<T> Mutex<T> {
        pub const fn new(value: T) -> Self {
            Mutex {
                locked: AtomicBool::new(false),
                data: UnsafeCell::new(value),
            }
        }

        pub fn lock(&self) -> Result<MutexGuard<'_, T>, core::convert::Infallible> {
            while self
                .locked
                .compare_exchange_weak(false, true, Ordering::Acquire, Ordering::Relaxed)
                .is_err()
            {
                // Wait reading only, until it's free to try again.
                while self.locked.load(Ordering::Relaxed) {
                    core::hint::spin_loop();
                }
            }
            Ok(MutexGuard(self))
        }
    }

    pub struct MutexGuard<'a, T>(&'a Mutex<T>);

    impl<T> Deref for MutexGuard<'_, T> {
        type Target = T;
        fn deref(&self) -> &T {
            // SAFETY: the guard holds the lock.
            unsafe { &*self.0.data.get() }
        }
    }

    impl<T> DerefMut for MutexGuard<'_, T> {
        fn deref_mut(&mut self) -> &mut T {
            // SAFETY: the guard holds the lock.
            unsafe { &mut *self.0.data.get() }
        }
    }

    impl<T> Drop for MutexGuard<'_, T> {
        fn drop(&mut self) {
            self.0.locked.store(false, Ordering::Release);
        }
    }
}

/// Paths as names only, `/`-separated, with no file system behind them: the
/// compile pipeline uses them to name modules in debug info.
pub mod path {
    use alloc_crate::borrow::{Cow, ToOwned};
    use alloc_crate::string::String;
    use core::borrow::Borrow;
    use core::fmt;
    use core::ops::Deref;

    #[derive(PartialEq, Eq, PartialOrd, Ord, Hash)]
    #[repr(transparent)]
    pub struct Path(str);

    impl Path {
        pub fn new<S: AsRef<str> + ?Sized>(s: &S) -> &Path {
            // SAFETY: `Path` is a `repr(transparent)` `str`.
            unsafe { &*(s.as_ref() as *const str as *const Path) }
        }

        pub fn to_str(&self) -> Option<&str> {
            Some(&self.0)
        }

        pub fn to_path_buf(&self) -> PathBuf {
            PathBuf(self.0.into())
        }

        /// The path without its last component, as `std`'s: `None` for `/`
        /// and the empty path, and the empty path for a bare name.
        pub fn parent(&self) -> Option<&Path> {
            let s = self.0.trim_end_matches('/');
            if s.is_empty() {
                return None;
            }
            Some(Path::new(match s.rfind('/') {
                Some(0) => "/",
                Some(i) => s[..i].trim_end_matches('/'),
                None => "",
            }))
        }

        /// The last component, unless it is `..` (`std` returns an `OsStr`;
        /// both have `to_str`).
        pub fn file_name(&self) -> Option<&Path> {
            match self.0.trim_end_matches('/').rsplit('/').next() {
                None | Some("" | "." | "..") => None,
                Some(name) => Some(Path::new(name)),
            }
        }
    }

    impl fmt::Debug for Path {
        fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
            fmt::Debug::fmt(&self.0, f)
        }
    }

    impl AsRef<Path> for Path {
        fn as_ref(&self) -> &Path {
            self
        }
    }

    impl AsRef<Path> for str {
        fn as_ref(&self) -> &Path {
            Path::new(self)
        }
    }

    impl AsRef<Path> for String {
        fn as_ref(&self) -> &Path {
            Path::new(self)
        }
    }

    impl ToOwned for Path {
        type Owned = PathBuf;
        fn to_owned(&self) -> PathBuf {
            self.to_path_buf()
        }
    }

    impl<'a> From<&'a Path> for Cow<'a, Path> {
        fn from(path: &'a Path) -> Self {
            Cow::Borrowed(path)
        }
    }

    #[derive(Clone, Default, PartialEq, Eq, PartialOrd, Ord, Hash)]
    pub struct PathBuf(String);

    impl PathBuf {
        pub fn as_path(&self) -> &Path {
            Path::new(&self.0)
        }
    }

    impl Deref for PathBuf {
        type Target = Path;
        fn deref(&self) -> &Path {
            self.as_path()
        }
    }

    impl Borrow<Path> for PathBuf {
        fn borrow(&self) -> &Path {
            self.as_path()
        }
    }

    impl AsRef<Path> for PathBuf {
        fn as_ref(&self) -> &Path {
            self.as_path()
        }
    }

    impl From<String> for PathBuf {
        fn from(s: String) -> Self {
            PathBuf(s)
        }
    }

    impl From<&str> for PathBuf {
        fn from(s: &str) -> Self {
            PathBuf(s.into())
        }
    }

    impl fmt::Debug for PathBuf {
        fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
            fmt::Debug::fmt(&self.0, f)
        }
    }
}

/// The prelude rustc adds to a crate that isn't `#![no_std]`: `core`'s, plus
/// the `alloc` types and macros that `std`'s adds.
pub mod prelude {
    pub mod rust_2024 {
        pub use alloc_crate::borrow::ToOwned;
        pub use alloc_crate::boxed::Box;
        pub use alloc_crate::string::{String, ToString};
        pub use alloc_crate::vec::Vec;
        pub use alloc_crate::{format, vec};
        pub use core::prelude::rust_2024::*;
    }
}
