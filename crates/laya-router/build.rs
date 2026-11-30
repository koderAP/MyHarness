fn main() {
    // On macOS, static linking ort-sys (which references Apple CoreML availability checks)
    // requires clang_rt.osx for `___isPlatformVersionAtLeast` because rustc passes -nodefaultlibs.
    #[cfg(target_os = "macos")]
    {
        if let Ok(out) = std::process::Command::new("clang")
            .arg("--print-resource-dir")
            .output()
        {
            let dir = String::from_utf8_lossy(&out.stdout).trim().to_string();
            if !dir.is_empty() {
                println!("cargo:rustc-link-search=native={}/lib/darwin", dir);
                println!("cargo:rustc-link-lib=static=clang_rt.osx");
            }
        }
    }
}
