//! A wasi:filesystem 0.3 command for wazy's tests, through Rust's std and,
//! for what std does not reach, the wasip3 crate. `fs3 ro` probes a
//! read-only mount at / holding greeting.txt and sub/{a,b}.txt; `fs3 rw`
//! works in an empty writable one. Each line reports one operation.
use std::fs;
use std::io::{Read, Seek, SeekFrom, Write};
use std::time::{Duration, UNIX_EPOCH};

use wasip3::filesystem::preopens;
use wasip3::filesystem::types::{Advice, DescriptorFlags, OpenFlags, PathFlags};

fn show<T: std::fmt::Debug>(r: std::io::Result<T>) -> String {
    match r {
        Ok(v) => format!("{v:?}"),
        Err(e) => format!("err:{:?}", e.kind()),
    }
}

fn names(dir: &str) -> std::io::Result<Vec<String>> {
    let mut v: Vec<String> = fs::read_dir(dir)?
        .map(|e| {
            let e = e.unwrap();
            let kind = if e.file_type().unwrap().is_dir() { "/" } else { "" };
            format!("{}{kind}", e.file_name().to_string_lossy())
        })
        .collect();
    v.sort();
    Ok(v)
}

fn main() {
    let mode = std::env::args().nth(1).unwrap_or_default();
    let mut out = Vec::new();
    let mut r = |name: &str, s: String| out.push(format!("{name}={s}"));
    if mode == "ro" {
        r("read", show(fs::read_to_string("/greeting.txt")));
        r("list", show(names("/sub")));
        r("len", show(fs::metadata("/sub/b.txt").map(|m| (m.len(), m.is_file()))));
        r("missing", show(fs::read("/nope")));
        r("write", show(fs::write("/new.txt", "x")));
        r("mkdir", show(fs::create_dir("/d")));
        r("remove", show(fs::remove_file("/greeting.txt")));
        r("escape", show(fs::read("/../etc/passwd")));
        r("offset", show((|| {
            let mut f = fs::File::open("/greeting.txt")?;
            f.seek(SeekFrom::Start(2))?;
            let mut s = String::new();
            f.read_to_string(&mut s)?;
            Ok(s)
        })()));
        r("dir-as-file", show(fs::read("/sub")));
        r("file-as-dir", show(fs::read_dir("/greeting.txt/")));
    } else {
        r("write", show(fs::write("/f.txt", "one")));
        r("append", show((|| {
            let mut f = fs::OpenOptions::new().append(true).open("/f.txt")?;
            f.write_all(b"two")
        })()));
        r("read", show(fs::read_to_string("/f.txt")));
        r("set-len", show((|| {
            let mut f = fs::File::create("/g.txt")?;
            f.write_all(b"0123456789")?;
            f.set_len(4)?;
            f.sync_all()?;
            fs::read_to_string("/g.txt")
        })()));
        r("mkdir", show(fs::create_dir_all("/d/e")));
        r("rename", show(fs::rename("/f.txt", "/d/f.txt").and_then(|_| fs::read_to_string("/d/f.txt"))));
        r("old-gone", show(fs::metadata("/f.txt").map(|_| ())));
        r("link", show(fs::hard_link("/d/f.txt", "/h.txt").and_then(|_| fs::metadata("/h.txt")).map(|m| m.len())));
        let root = || preopens::get_directories().into_iter().next().unwrap().0;
        r("symlink", match wasip3::wit_bindgen::block_on(root().symlink_at("d/f.txt".into(), "s".into())) {
            Ok(()) => show(fs::read_link("/s")),
            Err(e) => format!("err:{e:?}"),
        });
        r("through-link", show(fs::read_to_string("/s")));
        r("is-link", show(fs::symlink_metadata("/s").map(|m| m.file_type().is_symlink())));
        r("set-times", show((|| {
            let f = fs::OpenOptions::new().write(true).open("/g.txt")?;
            f.set_modified(UNIX_EPOCH + Duration::from_secs(1_000_000))?;
            Ok(fs::metadata("/g.txt")?.modified()?.duration_since(UNIX_EPOCH).unwrap().as_secs())
        })()));
        r("exists", show(fs::OpenOptions::new().write(true).create_new(true).open("/g.txt").map(|_| ())));
        r("not-empty", show(fs::remove_dir("/d")));
        r("cleanup", show(fs::remove_file("/h.txt").and_then(|_| fs::remove_file("/s")).and_then(|_| fs::remove_dir_all("/d"))));
        r("list", show(names("/")));

        let (root, path) = preopens::get_directories().into_iter().next().unwrap();
        r("preopen", path);
        wasip3::wit_bindgen::block_on(async {
            let g = root.open_at(PathFlags::empty(), "g.txt".into(), OpenFlags::empty(), DescriptorFlags::READ).await.unwrap();
            let g2 = root.open_at(PathFlags::SYMLINK_FOLLOW, "./g.txt".into(), OpenFlags::empty(), DescriptorFlags::READ | DescriptorFlags::WRITE).await.unwrap();
            out.push(format!("same={} {}", g.is_same_object(&g2).await, g.is_same_object(&root).await));
            let hash = |h: wasip3::filesystem::types::MetadataHashValue| (h.lower, h.upper);
            let (a, b) = (hash(g.metadata_hash().await.unwrap()), hash(g2.metadata_hash().await.unwrap()));
            let c = hash(root.metadata_hash_at(PathFlags::empty(), "g.txt".into()).await.unwrap());
            out.push(format!("hash={} {}", a == b, a == c));
            out.push(format!("flags={:?} {:?} {:?}", g.get_flags().await, g2.get_flags().await, root.get_flags().await));
            out.push(format!("advise={:?} type={:?}", g.advise(0, 4, Advice::Sequential).await, g.get_type().await));
            out.push(format!("read-only-write={:?}", g.set_size(1).await));
            out.push(format!("dir-open-write={:?}", root.open_at(PathFlags::empty(), ".".into(), OpenFlags::DIRECTORY, DescriptorFlags::WRITE).await.err()));
        });
    }
    println!("{}", out.join("\n"));
}
