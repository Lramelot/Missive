use std::path::PathBuf;

fn main() {
    println!("cargo:rerun-if-changed=build.rs");
    println!("cargo:rerun-if-changed=locales");
    if std::env::var("CARGO_CFG_TARGET_OS").as_deref() != Ok("windows") {
        return;
    }
    let manifest_dir = PathBuf::from(std::env::var("CARGO_MANIFEST_DIR").expect("CARGO_MANIFEST_DIR"));
    let icon = manifest_dir.join("..").join("packaging").join("missive.ico");
    println!("cargo:rerun-if-changed={}", icon.display());
    let out_dir = PathBuf::from(std::env::var("OUT_DIR").expect("OUT_DIR"));
    let script = out_dir.join("missive.rc");
    let icon_path = icon.display().to_string().replace('\\', "\\\\");
    let version = std::env::var("CARGO_PKG_VERSION").expect("CARGO_PKG_VERSION");
    let numbers = version.split(['-', '+']).next().unwrap_or_default().replace('.', ",");
    let resources = format!(
        r#"1 ICON "{icon_path}"
1 VERSIONINFO
FILEVERSION {numbers},0
PRODUCTVERSION {numbers},0
BEGIN
  BLOCK "StringFileInfo"
  BEGIN
    BLOCK "040904B0"
    BEGIN
      VALUE "FileDescription", "Pinson"
      VALUE "FileVersion", "{version}"
      VALUE "ProductName", "Pinson"
      VALUE "ProductVersion", "{version}"
    END
  END
  BLOCK "VarFileInfo"
  BEGIN
    VALUE "Translation", 0x0409, 1200
  END
END
"#
    );
    std::fs::write(&script, resources).expect("write missive.rc");
    embed_resource::compile(&script, embed_resource::NONE)
        .manifest_optional()
        .expect("embed the Missive icon");
}
