# Instructions for coding agents

Pinson is an unofficial Facebook Messenger client for Windows (macOS is experimental). `app/` is the interface, in Rust
with GPUI. `bridge/` is a Go child process that holds the Messenger session. They exchange JSON lines over stdin and
stdout.

Read [docs/architecture.md](docs/architecture.md) before changing code, and
[docs/bridge-protocol.md](docs/bridge-protocol.md) before touching anything that crosses the two processes.
[CONTRIBUTING.md](CONTRIBUTING.md) has the rules for people. They apply to you too.

## Commands

Run them from the root of the repository. They work in PowerShell and bash.

```
go -C bridge build -o missive-bridge.exe .
go -C bridge vet ./...
go -C bridge test ./...
cargo clippy --package missive --all-targets -- -D warnings
cargo test --package missive
cargo run -- --demo
```

- On macOS, the bridge is named `missive-bridge`, without `.exe`.
- Test one part with `cargo test --package missive <filter>` or `go -C bridge test -run <Name> ./...`.
- Rebuild the bridge after changing Go code: `cargo` doesn't do it, and the app would start the old one.
- Closing the window leaves the app in the tray, and `cargo run` then only shows that old instance. Stop the process you
  started before you run it again, but never a Pinson you didn't start.
- The first Rust build is long. Don't run two cargo commands at once: the second waits for the first.
- Before you finish, run clippy and the tests for each side you changed.

## Never do this

- Never start the app without `--demo`, and never start the bridge without `--demo` or on the user's data folder. It
  would use a real Messenger account, and Meta may suspend it.
- In demo mode, never turn on "launch at startup" and never sign out. Both reach outside the demo: the first changes the
  startup entry of the installed app, the second clears its sign-in browser data and leads to the real messenger.com.
- Never read, copy or delete `%APPDATA%\Missive`, `%LOCALAPPDATA%\Missive`, `~/Library/Application Support/Missive` or
  `~/Library/Caches/Missive`. They hold a person's session, messages and encryption keys. The only exception is what demo
  mode writes there, always with `demo` in its name, such as `%LOCALAPPDATA%\Missive\logs\missive-demo.log`.
- Never write a test that needs the network or an account.
- Never log or print message text, names, cookies, tokens or URLs that carry them. Nothing filters `eprintln!`, and the Go
  filter can't recognise a name inside `Msg(...)`.
- Never rename the remaining "missive" identifiers: executables, data folders, `Missive.Desktop`, `app.missive.desktop`, the
  `Missive` startup entry, `MISSIVE_*`. Never change the values of `secretMagic` and `secretEntropy` in
  `bridge/secretfile.go`. People would lose their session or their settings.
- Never weaken production code to make a test pass.
- Don't push tags or change the version. A `v*` tag publishes a release to every user.

## Conventions

- Make the smallest change that solves the problem, and follow what nearby code does.
- The code has almost no comments. Prefer clear names, and explain your reasons in the pull request.
- Don't run `cargo fmt` on the project: the Rust code isn't formatted with it. Go code follows `gofmt`.
- Git stores text files with LF, but on Windows your copy may have CRLF. Keep the endings you find in each file, and avoid
  `sed -i` and `perl -i`, which can corrupt them.
- Every visible text goes in `app/locales/*.yml`, in both `en` and `fr`, and is read with `t!`, `ts!` or `tn!`. French
  uses "vous".
- Visible changes get a line under "Unreleased" in `CHANGELOG.md` and under "Non publié" in `CHANGELOG.fr.md`.
- A new bridge command needs both backends, `MetaBackend` and `DemoBackend`, and an entry in `docs/bridge-protocol.md`.
- The bridge writes only protocol lines to stdout.
- New fields in settings or cache files need a default, since older files don't have them.

## Tests

- Rust tests sit at the bottom of the file they test. When a test module has `use super::*` and the file
  imports `gpui_kit::*`, write `#[::core::prelude::v1::test]`: GPUI's own `test` attribute hides the standard one.
- Tests that read texts call `crate::i18n::scoped("en")` or `scoped("fr")` and keep the returned guard, because the
  language is global.
- Go tests are in `bridge/*_test.go`. Use `t.TempDir()` for files.
- A test for a bug must fail before the fix. Check it.
