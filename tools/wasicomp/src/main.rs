//! A wasip2 command for testing watigo's WASI: what it does is chosen by
//! its first argument. Most cases go through Rust's std; those std doesn't
//! reach call WASI directly, through the wasip2 crate.
use std::io::{Read, Write};
use std::process::ExitCode;
use std::time::{Instant, SystemTime, UNIX_EPOCH};

use wasip2::filesystem::types::{
    Descriptor, DescriptorFlags, NewTimestamp, OpenFlags, PathFlags,
};
use wasip2::io::streams::StreamError;

fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().collect();
    let cmd = args.get(1).map(String::as_str).unwrap_or("");
    if cmd == "main-fail" {
        // Returns failure from main, rather than calling exit.
        eprintln!("failing");
        return ExitCode::from(3);
    }
    run(cmd, &args);
    ExitCode::SUCCESS
}

fn run(cmd: &str, args: &[String]) {
    match cmd {
        "hello" => println!("hello from wasi"),
        "args" => println!("{}", args[2..].join(",")),
        "env" => {
            let mut vs: Vec<String> = std::env::vars().map(|(k, v)| format!("{k}={v}")).collect();
            vs.sort();
            println!("{}", vs.join(";"));
        }
        "cat" => {
            // stdin to stdout, upper-cased; a line on stderr.
            let mut s = String::new();
            std::io::stdin().read_to_string(&mut s).unwrap();
            print!("{}", s.to_uppercase());
            eprintln!("read {} bytes", s.len());
        }
        "exit" => std::process::exit(args[2].parse().unwrap()),
        "panic" => panic!("guest panic"),
        "clock" => {
            let t = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_secs();
            let a = Instant::now();
            let b = Instant::now();
            println!("{} {}", t, (b >= a) as u8);
        }
        "random" => {
            // HashMap's seed comes from wasi:random.
            let m: std::collections::HashMap<u32, u32> = (0..4).map(|i| (i, i)).collect();
            let mut buf = [0u8; 16];
            getrandom(&mut buf);
            println!("{} {}", m.len(), buf.iter().any(|&b| b != 0) as u8);
        }
        "files" => {
            // In the preopened directory "/data": read in.txt, write out.txt,
            // list the directory, make and remove a directory.
            let s = std::fs::read_to_string("/data/in.txt").unwrap();
            let mut f = std::fs::File::create("/data/out.txt").unwrap();
            f.write_all(s.to_uppercase().as_bytes()).unwrap();
            drop(f);
            std::fs::create_dir("/data/sub").unwrap();
            std::fs::write("/data/sub/x", b"12345").unwrap();
            let md = std::fs::metadata("/data/sub/x").unwrap();
            let mut names: Vec<String> = std::fs::read_dir("/data").unwrap()
                .map(|e| e.unwrap().file_name().into_string().unwrap()).collect();
            names.sort();
            std::fs::remove_file("/data/sub/x").unwrap();
            std::fs::remove_dir("/data/sub").unwrap();
            let missing = std::fs::read("/data/nope").unwrap_err().kind();
            println!("{} {} {:?} {}", names.join(","), md.len(), missing, std::fs::read_dir("/data").unwrap().count());
        }
        "cat-file" => print!("{}", std::fs::read_to_string(&args[2]).unwrap()),
        "write-file" => std::fs::write(&args[2], &args[3]).unwrap(),
        "ls" => match std::fs::read_dir(&args[2]) {
            Ok(es) => {
                let mut names: Vec<String> = es.map(|e| e.unwrap().file_name().into_string().unwrap()).collect();
                names.sort();
                println!("{}", names.join(","));
            }
            Err(e) => {
                eprintln!("{:?}", e.kind());
                std::process::exit(1);
            }
        },
        "escape" => {
            // Paths outside the preopen fail.
            println!("{:?}", std::fs::read("/data/../secret").map_err(|e| e.kind()).err());
        }
        "exit-code" => wasip2::cli::exit::exit_with_code(args[2].parse().unwrap()),
        "cli" => {
            // initial-cwd, and whether each standard stream is a terminal.
            use wasip2::cli::*;
            println!(
                "cwd={:?} terminals={},{},{}",
                environment::initial_cwd(),
                terminal_stdin::get_terminal_stdin().is_some(),
                terminal_stdout::get_terminal_stdout().is_some(),
                terminal_stderr::get_terminal_stderr().is_some(),
            );
        }
        "clocks" => {
            // Resolutions, a wait on each kind of subscription, and the
            // wall clock to the nanosecond.
            use wasip2::clocks::{monotonic_clock as mono, wall_clock as wall};
            let start = mono::now();
            mono::subscribe_duration(1_000_000).block();
            mono::subscribe_instant(mono::now() + 1_000_000).block();
            let waited = mono::now() - start >= 2_000_000;
            let w = wall::now();
            let r = wall::resolution();
            println!("{} {}.{} {} {}", mono::resolution(), r.seconds, r.nanoseconds, waited, w.seconds * 1_000_000_000 + w.nanoseconds as u64);
        }
        "random-raw" => {
            // Each of wasi:random's functions, in hex.
            use wasip2::random::*;
            let hex = |b: Vec<u8>| b.iter().map(|b| format!("{b:02x}")).collect::<String>();
            let (s0, s1) = insecure_seed::insecure_seed();
            println!(
                "{} {:x} {} {:x} {:x} {:x}",
                hex(random::get_random_bytes(3)),
                random::get_random_u64(),
                hex(insecure::get_insecure_random_bytes(2)),
                insecure::get_insecure_random_u64(),
                s0,
                s1,
            );
        }
        "random-bytes" => {
            let n: u64 = args[2].parse().unwrap();
            println!("{}", wasip2::random::random::get_random_bytes(n).len());
        }
        "splice" => {
            // Skips the first bytes of stdin, then splices the rest to
            // stdout, then writes zeroes.
            let n: u64 = args[2].parse().unwrap();
            let stdin = wasip2::cli::stdin::get_stdin();
            let stdout = wasip2::cli::stdout::get_stdout();
            let mut skipped = 0;
            while skipped < n {
                skipped += stdin.blocking_skip(n - skipped).unwrap();
            }
            loop {
                match stdout.blocking_splice(&stdin, 4096) {
                    Ok(_) => {}
                    Err(StreamError::Closed) => break,
                    Err(e) => panic!("splice: {e:?}"),
                }
            }
            stdout.blocking_write_zeroes_and_flush(2).unwrap();
            stdout.write_zeroes(1).unwrap();
            stdout.blocking_flush().unwrap();
        }
        "fsops" => fsops(),
        "stream-error" => {
            // Reads a file through a stream until it fails, and reports
            // the error.
            let dir = preopen("/data");
            let f = dir.open_at(PathFlags::empty(), &args[2], OpenFlags::empty(), DescriptorFlags::READ).unwrap();
            let s = f.read_via_stream(0).unwrap();
            loop {
                match s.blocking_read(100) {
                    Ok(_) => {}
                    Err(StreamError::Closed) => {
                        println!("closed");
                        break;
                    }
                    Err(StreamError::LastOperationFailed(e)) => {
                        let code = wasip2::filesystem::types::filesystem_error_code(&e);
                        println!("{:?} {}", code.map(|c| c.name()), e.to_debug_string());
                        break;
                    }
                }
            }
        }
        _ => {
            eprintln!("unknown command {cmd:?}");
            std::process::exit(2);
        }
    }
}

/// preopen is the preopened directory named path.
fn preopen(path: &str) -> Descriptor {
    wasip2::filesystem::preopens::get_directories()
        .into_iter()
        .find(|(_, p)| p == path)
        .map(|(d, _)| d)
        .expect("no such preopen")
}

/// code is r's error code's name, or "ok".
fn code<T>(r: Result<T, wasip2::filesystem::types::ErrorCode>) -> &'static str {
    r.map_or_else(|e| e.name(), |_| "ok")
}

/// fsops does in "/data" what Rust's std doesn't reach, through wasip2, and
/// prints one line per step.
fn fsops() {
    use wasip2::filesystem::types::{Advice, DescriptorType};
    let dir = preopen("/data");
    let rw = DescriptorFlags::READ | DescriptorFlags::WRITE;
    let f = dir.open_at(PathFlags::empty(), "f", OpenFlags::CREATE | OpenFlags::EXCLUSIVE, rw).unwrap();
    f.write(b"hello world", 0).unwrap();
    f.set_size(5).unwrap();
    f.advise(0, 5, Advice::Sequential).unwrap();
    f.sync_data().unwrap();
    f.sync().unwrap();
    println!("file {:?} {:?} {}", f.get_type().unwrap() == DescriptorType::RegularFile, f.get_flags().unwrap() == rw, f.stat().unwrap().size);

    let at = wasip2::clocks::wall_clock::Datetime { seconds: 1_000_000_000, nanoseconds: 0 };
    f.set_times(NewTimestamp::NoChange, NewTimestamp::Timestamp(at)).unwrap();
    dir.set_times_at(PathFlags::empty(), "f", NewTimestamp::Timestamp(at), NewTimestamp::NoChange).unwrap();
    let st = dir.stat_at(PathFlags::empty(), "f").unwrap();
    println!("times {} {}", st.data_modification_timestamp.unwrap().seconds, st.data_access_timestamp.unwrap().seconds);

    dir.create_directory_at("sub").unwrap();
    let sub = dir.open_at(PathFlags::empty(), "sub", OpenFlags::DIRECTORY, DescriptorFlags::READ).unwrap();
    dir.link_at(PathFlags::empty(), "f", &sub, "g").unwrap();
    let g = sub.open_at(PathFlags::empty(), "g", OpenFlags::empty(), DescriptorFlags::READ).unwrap();
    println!(
        "link {} {} {:?}",
        f.is_same_object(&g),
        {
            let (a, b) = (f.metadata_hash().unwrap(), sub.metadata_hash_at(PathFlags::empty(), "g").unwrap());
            (a.lower, a.upper) == (b.lower, b.upper)
        },
        g.read(100, 0).unwrap(),
    );
    sub.rename_at("g", &dir, "h").unwrap();
    println!("rename {} {:?}", code(sub.stat_at(PathFlags::empty(), "g")), dir.stat_at(PathFlags::empty(), "h").map(|s| s.size));

    match dir.symlink_at("f", "l") {
        Ok(()) => println!(
            "symlink {:?} {} {} {}",
            dir.readlink_at("l").unwrap(),
            format!("{:?}", dir.stat_at(PathFlags::empty(), "l").unwrap().type_).replace("DescriptorType::", ""),
            format!("{:?}", dir.stat_at(PathFlags::SYMLINK_FOLLOW, "l").unwrap().type_).replace("DescriptorType::", ""),
            code(dir.open_at(PathFlags::empty(), "l", OpenFlags::empty(), DescriptorFlags::READ)),
        ),
        Err(e) => println!("symlink {}", e.name()),
    }

    // Streams: a read that skips, spliced onto another file's end.
    let c = dir.open_at(PathFlags::empty(), "c", OpenFlags::CREATE, rw).unwrap();
    let r = f.read_via_stream(1).unwrap();
    let a = c.append_via_stream().unwrap();
    r.blocking_skip(1).unwrap();
    let mut spliced = 0;
    loop {
        match a.blocking_splice(&r, 2) {
            Ok(n) => spliced += n,
            Err(StreamError::Closed) => break,
            Err(e) => panic!("splice: {e:?}"),
        }
    }
    drop((r, a));
    println!("streams {} {:?}", spliced, String::from_utf8(c.read(100, 0).unwrap().0).unwrap());
    drop(c);

    let mut names = Vec::new();
    let es = dir.read_directory().unwrap();
    while let Some(e) = es.read_directory_entry().unwrap() {
        names.push(format!("{}:{:?}", e.name, e.type_).replace("DescriptorType::", ""));
    }
    names.sort();
    println!("list {}", names.join(","));

    println!(
        "errors {} {} {} {}",
        code(dir.open_at(PathFlags::empty(), "f", OpenFlags::CREATE | OpenFlags::EXCLUSIVE, rw)),
        code(dir.remove_directory_at("f")),
        code(dir.unlink_file_at("sub")),
        code(dir.open_at(PathFlags::empty(), "../x", OpenFlags::empty(), DescriptorFlags::READ)),
    );
    drop((f, g, sub));
    let _ = dir.unlink_file_at("l");
    dir.unlink_file_at("h").unwrap();
    dir.unlink_file_at("f").unwrap();
    dir.unlink_file_at("c").unwrap();
    dir.remove_directory_at("sub").unwrap();
    let es = dir.read_directory().unwrap();
    println!("left {}", es.read_directory_entry().unwrap().is_none());
}

/// Random bytes through the std HashMap's source isn't exposed; use the
/// RandomState hasher to touch wasi:random, and fill buf from it.
fn getrandom(buf: &mut [u8]) {
    use std::hash::{BuildHasher, Hasher};
    for (i, chunk) in buf.chunks_mut(8).enumerate() {
        let mut h = std::collections::hash_map::RandomState::new().build_hasher();
        h.write_usize(i);
        let v = h.finish().to_le_bytes();
        chunk.copy_from_slice(&v[..chunk.len()]);
    }
}
