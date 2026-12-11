//! Runs the scenarios of `bench/SCENARIOS.md` on stock wasmtime and prints Go
//! benchmark lines, so the numbers can be compared with watigo's. Built with
//! default features it runs `Native`; with `--no-default-features`,
//! `NativeWatigoConfig` (see Cargo.toml).
//!
//! Usage: `native [-count N] [-benchtime 1s|100x] [-bench REGEX]`
//!
//! - `-bench` is a regular expression (the `regex` crate, unanchored) matched
//!   against the name without the `Benchmark` prefix and procs suffix, such
//!   as `Native/add` or `NativeWatigoConfig/http-echo`. Unlike Go it is
//!   matched against the whole name, not level by level, so `Native/add`
//!   does not select `NativeWatigoConfig/add`.
//! - `-benchtime` is a duration (`1s`, `200ms`, `1.5s`, `500us`) or a fixed
//!   iteration count (`100x`). N grows as in Go's `testing` package.
//! - `-count` runs each benchmark that many times in a row, as Go does.
//!
//! Benchmark lines go to stdout, diagnostics to stderr. The exit status is
//! non-zero if any scenario fails its check.
//!
//! Every scenario except `http-echo` uses wasmtime's synchronous API.
//! `http-echo` uses the asynchronous API (wasmtime-wasi-http's `ProxyPre`
//! exports are async) on a current-thread tokio runtime made once, outside
//! the timed loop.

use std::alloc::{GlobalAlloc, Layout, System};
use std::hint::black_box;
use std::process::ExitCode;
use std::sync::atomic::{AtomicU64, Ordering::Relaxed};
use std::time::{Duration, Instant};

use bytes::Bytes;
use http_body_util::{BodyExt, Full};
use wasmtime::component::{Component, HasSelf, Linker, Resource, ResourceTable};
use wasmtime::{Collector, Config, Engine, OptLevel, Result, Store, bail, format_err};
use wasmtime_wasi::p2::bindings::sync::CommandPre;
use wasmtime_wasi::p2::pipe::MemoryOutputPipe;
use wasmtime_wasi::{WasiCtx, WasiCtxView, WasiView};
use wasmtime_wasi_http::p2::bindings::ProxyPre;
use wasmtime_wasi_http::p2::bindings::http::types::Scheme;
use wasmtime_wasi_http::{WasiHttpCtx, WasiHttpCtxView, WasiHttpView};

const TESTDATA: &str = concat!(env!("CARGO_MANIFEST_DIR"), "/../../internal/testdata");

// ---------------------------------------------------------------------------
// Allocation counting

/// Counts heap allocations: `alloc`, `alloc_zeroed` and `realloc` each count
/// as one (Go counts each heap object, and a growing realloc is a new one).
/// The count is process-wide, like Go's `runtime.MemStats.Mallocs`.
struct CountingAlloc;

static ALLOCS: AtomicU64 = AtomicU64::new(0);

unsafe impl GlobalAlloc for CountingAlloc {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        ALLOCS.fetch_add(1, Relaxed);
        unsafe { System.alloc(layout) }
    }
    unsafe fn alloc_zeroed(&self, layout: Layout) -> *mut u8 {
        ALLOCS.fetch_add(1, Relaxed);
        unsafe { System.alloc_zeroed(layout) }
    }
    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        unsafe { System.dealloc(ptr, layout) }
    }
    unsafe fn realloc(&self, ptr: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
        ALLOCS.fetch_add(1, Relaxed);
        unsafe { System.realloc(ptr, layout, new_size) }
    }
}

#[global_allocator]
static GLOBAL: CountingAlloc = CountingAlloc;

/// One measured run of N operations.
struct Sample {
    elapsed: Duration,
    allocs: u64,
}

/// Measures time and allocations from `start` to `stop`.
struct Meter {
    start: Instant,
    allocs: u64,
}

impl Meter {
    fn start() -> Meter {
        let allocs = ALLOCS.load(Relaxed);
        Meter {
            start: Instant::now(),
            allocs,
        }
    }
    fn stop(self) -> Sample {
        let elapsed = self.start.elapsed();
        let allocs = ALLOCS.load(Relaxed) - self.allocs;
        Sample { elapsed, allocs }
    }
}

fn check(ok: bool, msg: impl FnOnce() -> String) -> Result<()> {
    if ok {
        Ok(())
    } else {
        bail!("check failed: {}", msg())
    }
}

// ---------------------------------------------------------------------------
// Bindings and host functions

mod guest {
    wasmtime::component::bindgen!({
        world: "guest",
        path: "../../tools/testcomp/wit",
        additional_derives: [PartialEq],
    });
}

mod res {
    /// The host's `watigo:res/host.counter`.
    pub struct Counter(pub u32);

    wasmtime::component::bindgen!({
        world: "res",
        path: "../../tools/rescomp/wit",
        with: { "watigo:res/host.counter": Counter },
    });
}

use guest::watigo::test::host::{Everything, Mixed, Point, Wide};
use res::Counter;

/// Store data for `guest.wasm`: `watigo:test/host`.
struct GuestHost;

impl guest::watigo::test::host::Host for GuestHost {
    fn log(&mut self, _msg: String) {}
    fn scale(&mut self, p: Point, k: i32) -> Point {
        Point {
            x: p.x * k,
            y: p.y * k,
        }
    }
    fn add_one(&mut self, x: u32) -> u32 {
        x + 1
    }
    fn echo(&mut self, v: Everything) -> Everything {
        v
    }
    fn echo_mixed(&mut self, m: Mixed, n: Option<f32>) -> (Mixed, Option<f32>) {
        (m, n)
    }
    fn echo_scalars(
        &mut self,
        a: bool,
        b: i8,
        c: u16,
        d: i64,
        e: f32,
        f: f64,
        g: char,
    ) -> (bool, i8, u16, i64, f32, f64, char) {
        (a, b, c, d, e, f, g)
    }
    fn take_strings(&mut self, s: Vec<String>) -> u64 {
        s.iter().map(|s| s.len() as u64).sum()
    }
}

/// Store data for `resguest.wasm`: `watigo:res/host`, counters in a table.
struct ResHost {
    table: ResourceTable,
}

impl res::watigo::res::host::HostCounter for ResHost {
    fn new(&mut self, start: u32) -> Resource<Counter> {
        self.table.push(Counter(start)).expect("counter table full")
    }
    fn add(&mut self, c: Resource<Counter>, n: u32) -> u32 {
        let c = self.table.get_mut(&c).expect("bad counter");
        c.0 = c.0.wrapping_add(n);
        c.0
    }
    fn get(&mut self, c: Resource<Counter>) -> u32 {
        self.table.get(&c).expect("bad counter").0
    }
    fn drop(&mut self, c: Resource<Counter>) -> Result<()> {
        // Dropping does nothing beyond freeing the table slot.
        self.table.delete(c)?;
        Ok(())
    }
}

impl res::watigo::res::host::Host for ResHost {
    fn make_counter(&mut self, start: u32) -> Resource<Counter> {
        res::watigo::res::host::HostCounter::new(self, start)
    }
    fn parse(&mut self, s: String) -> Result<u32, String> {
        s.parse().map_err(|_| s)
    }
    fn check(&mut self, ok: bool) -> Result<(), ()> {
        if ok { Ok(()) } else { Err(()) }
    }
}

/// Store data for `httpproxy.wasm`.
struct HttpState {
    wasi: WasiCtx,
    http: WasiHttpCtx,
    table: ResourceTable,
}

impl WasiView for HttpState {
    fn ctx(&mut self) -> WasiCtxView<'_> {
        WasiCtxView {
            ctx: &mut self.wasi,
            table: &mut self.table,
        }
    }
}

impl WasiHttpView for HttpState {
    fn http(&mut self) -> WasiHttpCtxView<'_> {
        WasiHttpCtxView {
            ctx: &mut self.http,
            table: &mut self.table,
            hooks: Default::default(),
        }
    }
}

/// Store data for `wasicmd.wasm`.
struct CmdState {
    wasi: WasiCtx,
    table: ResourceTable,
}

impl WasiView for CmdState {
    fn ctx(&mut self) -> WasiCtxView<'_> {
        WasiCtxView {
            ctx: &mut self.wasi,
            table: &mut self.table,
        }
    }
}

// ---------------------------------------------------------------------------
// Engines

#[derive(Clone, Copy)]
enum Runtime {
    /// wasmtime's default features and `Config::new()` defaults.
    Native,
    /// watigo's features and engine configuration.
    NativeWatigoConfig,
}

impl Runtime {
    fn name(self) -> &'static str {
        match self {
            Runtime::Native => "Native",
            Runtime::NativeWatigoConfig => "NativeWatigoConfig",
        }
    }

    fn env(self) -> Result<Env> {
        let mut config = Config::new();
        // Wasmtime 51 always supports async (`Config::async_support` is a
        // no-op), so WASI needs nothing more here.
        let epochs = match self {
            Runtime::Native => false,
            Runtime::NativeWatigoConfig => {
                // As blob/src/lib.rs's wg_engine_new sets up a default
                // engine: signals-based traps, Cranelift, host CPU features.
                config
                    .signals_based_traps(true)
                    .memory_reservation(1 << 32)
                    .memory_guard_size(32 << 20)
                    .memory_reservation_for_growth(0)
                    .memory_may_move(false)
                    .memory_init_cow(false)
                    .epoch_interruption(true)
                    .wasm_gc(true)
                    .wasm_exceptions(true)
                    .collector(Collector::DeferredReferenceCounting)
                    .wasm_stack_switching(false)
                    .cranelift_opt_level(OptLevel::Speed);
                true
            }
        };
        Ok(Env {
            engine: Engine::new(&config)?,
            epochs,
        })
    }
}

/// An engine and how its stores are set up.
#[derive(Clone)]
struct Env {
    engine: Engine,
    epochs: bool,
}

impl Env {
    fn store<T: 'static>(&self, data: T) -> Store<T> {
        let mut store = Store::new(&self.engine, data);
        if self.epochs {
            // Far away: the epoch is never incremented.
            store.set_epoch_deadline(1 << 62);
        }
        store
    }
}

/// The guests, compiled once per engine.
struct Guests {
    guest: Component,
    resguest: Component,
    httpproxy: Component,
    wasicmd: Component,
}

impl Guests {
    fn compile(env: &Env) -> Result<Guests> {
        let load = |name: &str| {
            let path = format!("{TESTDATA}/{name}");
            Component::from_file(&env.engine, &path).map_err(|e| e.context(path))
        };
        Ok(Guests {
            guest: load("guest.wasm")?,
            resguest: load("resguest.wasm")?,
            httpproxy: load("httpproxy.wasm")?,
            wasicmd: load("wasicmd.wasm")?,
        })
    }
}

// ---------------------------------------------------------------------------
// Scenarios

const SCENARIOS: &[&str] = &[
    "add",
    "greet",
    "transform",
    "host-call",
    "sum-list",
    "echo-bytes",
    "echo",
    "bump",
    "acc-push",
    "acc-lifecycle",
    "http-echo",
    "command",
];

/// Host calls per `host-call` operation.
const HOST_CALLS: u32 = 100;

/// Runs N operations (plus untimed setup and checks) and returns the timed
/// part.
type Runner = Box<dyn FnMut(u64) -> Result<Sample>>;

fn guest_instance(env: &Env, comp: &Component) -> Result<(Store<GuestHost>, guest::Guest)> {
    let mut linker = Linker::new(&env.engine);
    guest::Guest::add_to_linker::<_, HasSelf<_>>(&mut linker, |s| s)?;
    let mut store = env.store(GuestHost);
    let inst = guest::Guest::instantiate(&mut store, comp, &linker)?;
    Ok((store, inst))
}

fn res_instance(env: &Env, comp: &Component) -> Result<(Store<ResHost>, res::Res)> {
    let mut linker = Linker::new(&env.engine);
    res::Res::add_to_linker::<_, HasSelf<_>>(&mut linker, |s| s)?;
    let mut store = env.store(ResHost {
        table: ResourceTable::new(),
    });
    let inst = res::Res::instantiate(&mut store, comp, &linker)?;
    Ok((store, inst))
}

/// The `echo` scenario's value.
fn everything() -> Everything {
    Everything {
        a: true,
        b: -8,
        c: 200,
        d: -1600,
        e: 60000,
        f: -320000,
        g: 4000000000,
        h: -(1 << 40),
        i: 1 << 63,
        j: 1.5,
        k: -2.25,
        l: 'é',
        m: "everything".into(),
        n: vec![Point { x: 1, y: 2 }, Point { x: -3, y: 4 }],
        o: vec!["x".into(), "".into(), "zz".into()],
        p: Some(Point { x: 5, y: 6 }),
        q: Err("bad".into()),
        r: Wide::W0 | Wide::W2 | Wide::W31,
        s: (9, "nine".into()),
        t: Mixed::C("payload".into()),
        u: vec![vec![1, -2], vec![], vec![3]],
    }
}

/// Sets up a scenario (instantiation is here, outside the timed loop) and
/// returns its runner.
fn setup(name: &str, env: &Env, guests: &Guests) -> Result<Runner> {
    Ok(match name {
        // Sync.
        "add" => {
            let (mut store, g) = guest_instance(env, &guests.guest)?;
            Box::new(move |n| {
                let api = g.watigo_test_api();
                let m = Meter::start();
                let mut r = 0;
                for _ in 0..n {
                    r = black_box(api.call_add(&mut store, 1, 2)?);
                }
                let s = m.stop();
                check(r == 3, || format!("add(1, 2) = {r}, want 3"))?;
                Ok(s)
            })
        }
        // Sync.
        "greet" => {
            let (mut store, g) = guest_instance(env, &guests.guest)?;
            Box::new(move |n| {
                let api = g.watigo_test_api();
                let m = Meter::start();
                let mut r = String::new();
                for _ in 0..n {
                    r = black_box(api.call_greet(&mut store, "go")?);
                }
                let s = m.stop();
                check(r == "hello, go!", || format!("greet(\"go\") = {r:?}"))?;
                Ok(s)
            })
        }
        // Sync.
        "transform" => {
            let (mut store, g) = guest_instance(env, &guests.guest)?;
            Box::new(move |n| {
                let api = g.watigo_test_api();
                let m = Meter::start();
                let mut r = Point { x: 0, y: 0 };
                for _ in 0..n {
                    r = black_box(api.call_transform(&mut store, Point { x: 1, y: 2 }, 3)?);
                }
                let s = m.stop();
                check(r == Point { x: 3, y: 6 }, || format!("transform = {r:?}"))?;
                Ok(s)
            })
        }
        // Sync.
        "host-call" => {
            let (mut store, g) = guest_instance(env, &guests.guest)?;
            Box::new(move |n| {
                let api = g.watigo_test_api();
                let m = Meter::start();
                let mut r = 0;
                for _ in 0..n {
                    r = black_box(api.call_call_add_one(&mut store, HOST_CALLS)?);
                }
                let s = m.stop();
                check(r == HOST_CALLS, || {
                    format!("call-add-one = {r}, want {HOST_CALLS}")
                })?;
                Ok(s)
            })
        }
        // Sync.
        "sum-list" => {
            let (mut store, g) = guest_instance(env, &guests.guest)?;
            let xs: Vec<u32> = (0..1000).collect();
            Box::new(move |n| {
                let api = g.watigo_test_api();
                let m = Meter::start();
                let mut r = 0;
                for _ in 0..n {
                    r = black_box(api.call_sum(&mut store, &xs)?);
                }
                let s = m.stop();
                check(r == 499500, || format!("sum = {r}, want 499500"))?;
                Ok(s)
            })
        }
        // Sync.
        "echo-bytes" => {
            let (mut store, g) = guest_instance(env, &guests.guest)?;
            let b: Vec<u8> = (0..4096).map(|i| (i % 251) as u8).collect();
            Box::new(move |n| {
                let api = g.watigo_test_api();
                let m = Meter::start();
                let mut r = Vec::new();
                for _ in 0..n {
                    r = black_box(api.call_echo_bytes(&mut store, &b)?);
                }
                let s = m.stop();
                check(r == b, || {
                    format!("echo-bytes returned {} different bytes", r.len())
                })?;
                Ok(s)
            })
        }
        // Sync.
        "echo" => {
            let (mut store, g) = guest_instance(env, &guests.guest)?;
            let v = everything();
            Box::new(move |n| {
                let api = g.watigo_test_api();
                let m = Meter::start();
                let mut r = None;
                for _ in 0..n {
                    r = Some(black_box(api.call_echo(&mut store, &v)?));
                }
                let s = m.stop();
                check(r.as_ref() == Some(&v), || {
                    format!("echo = {r:?}, want {v:?}")
                })?;
                Ok(s)
            })
        }
        // Sync.
        "bump" => {
            let (mut store, r) = res_instance(env, &guests.resguest)?;
            let c = store.data_mut().table.push(Counter(0))?;
            let rep = c.rep();
            Box::new(move |n| {
                let api = r.watigo_res_api();
                let before = store.data().table.get(&c)?.0;
                let m = Meter::start();
                let mut got = 0;
                for _ in 0..n {
                    got = black_box(api.call_bump(&mut store, Resource::new_borrow(rep), 1)?);
                }
                let s = m.stop();
                let want = before.wrapping_add((2 * n) as u32);
                let now = store.data().table.get(&c)?.0;
                check(got == want && now == want, || {
                    format!("bump: returned {got}, counter {now}, want {want}")
                })?;
                Ok(s)
            })
        }
        // Sync.
        "acc-push" => {
            let (mut store, r) = res_instance(env, &guests.resguest)?;
            Box::new(move |n| {
                let acc = r.watigo_res_api().acc();
                // One acc per run so that its total is this run's N.
                let a = acc.call_constructor(&mut store, 0)?;
                let m = Meter::start();
                for _ in 0..n {
                    acc.call_push(&mut store, a, 1)?;
                }
                let s = m.stop();
                let total = acc.call_total(&mut store, a)?;
                a.resource_drop(&mut store)?;
                check(total == n, || format!("acc total = {total}, want {n}"))?;
                Ok(s)
            })
        }
        // Sync.
        "acc-lifecycle" => {
            let (mut store, r) = res_instance(env, &guests.resguest)?;
            Box::new(move |n| {
                let api = r.watigo_res_api();
                let acc = api.acc();
                let m = Meter::start();
                for _ in 0..n {
                    let a = acc.call_constructor(&mut store, 0)?;
                    black_box(a).resource_drop(&mut store)?;
                }
                let s = m.stop();
                let live = api.call_live(&mut store)?;
                check(live == 0, || format!("live = {live}, want 0"))?;
                Ok(s)
            })
        }
        // Async: a current-thread tokio runtime, made here, outside the
        // timed loop. Each operation is a new store and instance.
        "http-echo" => {
            let mut linker = Linker::new(&env.engine);
            wasmtime_wasi::p2::add_to_linker_async(&mut linker)?;
            wasmtime_wasi_http::p2::add_only_http_to_linker_async(&mut linker)?;
            let pre = ProxyPre::new(linker.instantiate_pre(&guests.httpproxy)?)?;
            let rt = tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()?;
            let env = env.clone();
            Box::new(move |n| {
                rt.block_on(async {
                    let m = Meter::start();
                    let mut r = (0, Bytes::new());
                    for _ in 0..n {
                        r = black_box(http_echo(&env, &pre).await?);
                    }
                    let s = m.stop();
                    let (status, body) = r;
                    check(status == 200 && body == "HELLO", || {
                        format!("http-echo: status {status}, body {body:?}")
                    })?;
                    Ok(s)
                })
            })
        }
        // Sync. Each operation is a new store and instance.
        "command" => {
            let mut linker = Linker::new(&env.engine);
            wasmtime_wasi::p2::add_to_linker_sync(&mut linker)?;
            let pre = CommandPre::new(linker.instantiate_pre(&guests.wasicmd)?)?;
            let env = env.clone();
            Box::new(move |n| {
                let m = Meter::start();
                let mut r = (Ok(()), Bytes::new());
                for _ in 0..n {
                    r = black_box(command(&env, &pre)?);
                }
                let s = m.stop();
                let (exit, stdout) = r;
                check(exit.is_ok() && stdout == "hello from wasi\n", || {
                    format!("command: exit ok {}, stdout {stdout:?}", exit.is_ok())
                })?;
                Ok(s)
            })
        }
        _ => bail!("unknown scenario {name}"),
    })
}

/// One `http-echo` operation: returns the status and the whole body.
async fn http_echo(env: &Env, pre: &ProxyPre<HttpState>) -> Result<(u16, Bytes)> {
    let mut store = env.store(HttpState {
        wasi: WasiCtx::builder().build(),
        http: WasiHttpCtx::new(),
        table: ResourceTable::new(),
    });
    let req = hyper::Request::builder()
        .method(hyper::Method::POST)
        .uri("http://localhost/echo")
        .header("x-in", "v")
        .body(Full::new(Bytes::from_static(b"hello")))?;
    let req = store
        .data_mut()
        .http()
        .new_incoming_request(Scheme::Http, req)?;
    let (tx, rx) = tokio::sync::oneshot::channel();
    let out = store.data_mut().http().new_response_outparam(tx)?;
    let proxy = pre.instantiate_async(&mut store).await?;
    let handle = proxy
        .wasi_http_incoming_handler()
        .call_handle(&mut store, req, out);
    let response = async {
        let resp = rx
            .await
            .map_err(|_| format_err!("guest did not set a response"))?
            .map_err(|e| format_err!("guest responded with an error: {e:?}"))?;
        let status = resp.status().as_u16();
        let body = resp
            .into_body()
            .collect()
            .await
            .map_err(|e| format_err!("reading the response body: {e:?}"))?
            .to_bytes();
        Ok((status, body))
    };
    // Drive the guest and read the response together, as a server would.
    let ((), r) = tokio::try_join!(handle, response)?;
    Ok(r)
}

/// One `command` operation: returns the run's result and stdout.
fn command(env: &Env, pre: &CommandPre<CmdState>) -> Result<(Result<(), ()>, Bytes)> {
    let stdout = MemoryOutputPipe::new(4096);
    let wasi = WasiCtx::builder()
        .args(&["wasicmd", "hello"])
        .stdout(stdout.clone())
        .build();
    let mut store = env.store(CmdState {
        wasi,
        table: ResourceTable::new(),
    });
    let cmd = pre.instantiate(&mut store)?;
    let exit = cmd.wasi_cli_run().call_run(&mut store)?;
    drop(store);
    Ok((exit, stdout.contents()))
}

// ---------------------------------------------------------------------------
// Go's benchmark loop and output

#[derive(Clone, Copy)]
enum BenchTime {
    Duration(Duration),
    Iterations(u64),
}

/// Go's `predictN`: aim for the goal with 20% headroom, growing at most 100x
/// and at least by one, capped at 1e9.
fn predict_n(goal_ns: u128, prev_iters: u64, prev_ns: u128, last: u64) -> u64 {
    let prev_ns = prev_ns.max(1);
    let mut n = (goal_ns * prev_iters as u128 / prev_ns) as u64;
    n += n / 5;
    n = n.min(100 * last);
    n = n.max(last + 1);
    n.min(1_000_000_000)
}

/// Runs a benchmark as Go's `B.launch` does and returns N and the last run.
fn launch(run: &mut Runner, bt: BenchTime) -> Result<(u64, Sample)> {
    let mut n = 1;
    let mut sample = run(n)?;
    match bt {
        BenchTime::Iterations(want) => {
            if want > 1 {
                n = want;
                sample = run(n)?;
            }
        }
        BenchTime::Duration(d) => {
            while sample.elapsed < d && n < 1_000_000_000 {
                let last = n;
                n = predict_n(d.as_nanos(), n, sample.elapsed.as_nanos(), last);
                sample = run(n)?;
            }
        }
    }
    Ok((n, sample))
}

/// Go's `prettyPrint`.
fn pretty(x: f64, unit: &str) -> String {
    let y = x.abs();
    if y == 0.0 || y >= 999.95 {
        format!("{x:10.0} {unit}")
    } else if y >= 99.995 {
        format!("{x:12.1} {unit}")
    } else if y >= 9.9995 {
        format!("{x:13.2} {unit}")
    } else if y >= 0.99995 {
        format!("{x:14.3} {unit}")
    } else if y >= 0.099995 {
        format!("{x:15.4} {unit}")
    } else if y >= 0.0099995 {
        format!("{x:16.5} {unit}")
    } else if y >= 0.00099995 {
        format!("{x:17.6} {unit}")
    } else {
        format!("{x:18.7} {unit}")
    }
}

struct Args {
    count: u32,
    benchtime: BenchTime,
    bench: regex::Regex,
}

fn parse_duration(s: &str) -> Option<Duration> {
    let units: &[(&str, f64)] = &[
        ("ns", 1e-9),
        ("us", 1e-6),
        ("µs", 1e-6),
        ("ms", 1e-3),
        ("s", 1.0),
        ("m", 60.0),
        ("h", 3600.0),
    ];
    for (suffix, scale) in units {
        if let Some(num) = s.strip_suffix(suffix) {
            if let Ok(v) = num.parse::<f64>() {
                if v.is_finite() && v >= 0.0 {
                    return Some(Duration::from_secs_f64(v * scale));
                }
            }
        }
    }
    None
}

fn parse_args() -> Result<Args> {
    let mut args = Args {
        count: 1,
        benchtime: BenchTime::Duration(Duration::from_secs(1)),
        bench: regex::Regex::new("")?,
    };
    let mut it = std::env::args().skip(1);
    while let Some(arg) = it.next() {
        let flag = arg.trim_start_matches('-');
        if flag == arg {
            bail!("unexpected argument {arg:?}");
        }
        let (flag, value) = match flag.split_once('=') {
            Some((f, v)) => (f.to_string(), v.to_string()),
            None => {
                let v = it
                    .next()
                    .ok_or_else(|| format_err!("flag -{flag} needs a value"))?;
                (flag.to_string(), v)
            }
        };
        match flag.as_str() {
            "count" => {
                args.count = value
                    .parse()
                    .map_err(|_| format_err!("bad -count {value:?}"))?
            }
            "benchtime" => {
                args.benchtime = if let Some(n) = value.strip_suffix('x') {
                    BenchTime::Iterations(
                        n.parse()
                            .map_err(|_| format_err!("bad -benchtime {value:?}"))?,
                    )
                } else {
                    BenchTime::Duration(
                        parse_duration(&value)
                            .ok_or_else(|| format_err!("bad -benchtime {value:?}"))?,
                    )
                }
            }
            "bench" => args.bench = regex::Regex::new(&value)?,
            _ => bail!(
                "unknown flag -{flag}; usage: native [-count N] [-benchtime 1s|100x] [-bench REGEX]"
            ),
        }
    }
    Ok(args)
}

fn main() -> ExitCode {
    let args = match parse_args() {
        Ok(a) => a,
        Err(e) => {
            eprintln!("native: {e}");
            return ExitCode::from(2);
        }
    };
    let procs = std::thread::available_parallelism()
        .map(|n| n.get())
        .unwrap_or(1);
    let suffix = if procs > 1 {
        format!("-{procs}")
    } else {
        String::new()
    };

    // The cargo features decide the runtime (Cargo.toml): stock wasmtime is
    // Native; watigo's feature set is NativeWatigoConfig.
    let runtimes = if cfg!(feature = "stock") {
        [Runtime::Native]
    } else {
        [Runtime::NativeWatigoConfig]
    };
    let selected: Vec<(Runtime, &str)> = runtimes
        .iter()
        .flat_map(|&rt| SCENARIOS.iter().map(move |&s| (rt, s)))
        .filter(|(rt, s)| args.bench.is_match(&format!("{}/{s}", rt.name())))
        .collect();
    let width = selected
        .iter()
        .map(|(rt, s)| format!("Benchmark{}/{s}{suffix}", rt.name()).len())
        .max()
        .unwrap_or(0);

    let mut failed = false;
    for rt in runtimes {
        let scenarios: Vec<&str> = selected
            .iter()
            .filter(|(r, _)| r.name() == rt.name())
            .map(|(_, s)| *s)
            .collect();
        if scenarios.is_empty() {
            continue;
        }
        let compiled = rt
            .env()
            .and_then(|env| Guests::compile(&env).map(|g| (env, g)));
        let (env, guests) = match compiled {
            Ok(v) => v,
            Err(e) => {
                eprintln!("{}: setup failed: {e:?}", rt.name());
                failed = true;
                continue;
            }
        };
        for name in scenarios {
            let full = format!("Benchmark{}/{name}{suffix}", rt.name());
            let mut runner = match setup(name, &env, &guests) {
                Ok(r) => r,
                Err(e) => {
                    eprintln!("{full}: setup failed: {e:?}");
                    failed = true;
                    continue;
                }
            };
            for _ in 0..args.count {
                match launch(&mut runner, args.benchtime) {
                    Ok((n, s)) => {
                        let ns_op = s.elapsed.as_nanos() as f64 / n as f64;
                        let mut line = format!("{full:<width$}\t{n:8}\t{}", pretty(ns_op, "ns/op"));
                        if name == "host-call" {
                            line +=
                                &format!("\t{}", pretty(ns_op / HOST_CALLS as f64, "ns/hostcall"));
                        }
                        line += &format!("\t{:8} allocs/op", s.allocs / n);
                        println!("{line}");
                    }
                    Err(e) => {
                        eprintln!("{full}: {e:?}");
                        failed = true;
                        break;
                    }
                }
            }
        }
    }
    if failed {
        ExitCode::FAILURE
    } else {
        ExitCode::SUCCESS
    }
}
