//! A wasip2 command for testing watigo's WASI: what it does is chosen by
//! its first argument.
use std::io::{Read, Write};
use std::time::{Instant, SystemTime, UNIX_EPOCH};

fn main() {
    let args: Vec<String> = std::env::args().collect();
    let cmd = args.get(1).map(String::as_str).unwrap_or("");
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
        _ => {
            eprintln!("unknown command {cmd:?}");
            std::process::exit(2);
        }
    }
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
