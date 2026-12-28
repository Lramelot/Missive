# Contributing to Pinson

[Français](CONTRIBUTING.fr.md)

Bug reports, ideas, translations and code are all welcome, in English or French.

For a bug or an idea, [open an issue](https://github.com/Lramelot/Pinson/issues/new/choose). For code, a small
fix can go straight to a pull request. Open an issue before a larger change, so you don't spend a weekend on
something that won't fit.

Issues and pull requests are public. Leave out private messages, names, cookies and your PIN.

## Set up

You need:

- [Rust](https://rustup.rs), stable;
- [Go](https://go.dev/dl/) 1.27 or later;
- on Windows, the [Visual Studio Build Tools](https://visualstudio.microsoft.com/visual-cpp-build-tools/) with
  "Desktop development with C++";
- on macOS, Xcode.

Pinson is developed on Windows. The Mac build passes the same tests but gets much less use. Linux isn't
supported.

Then build the Go process and start the app in demo mode. These commands work in PowerShell and in bash:

```
git clone https://github.com/Lramelot/Pinson.git
cd Pinson
go -C bridge build -o missive-bridge.exe .
cargo run -- --demo
```

On macOS, name the first output `missive-bridge`, without `.exe`. The first Rust build compiles several hundred
crates and takes a while. After that, only the app itself is rebuilt.

## Demo mode or your own account

`--demo` runs on made-up chats, with its own session, settings, drafts and cache. You need no Messenger account.
Almost everything can be developed this way.

Leave two things alone in demo mode, because they reach outside it:

- "Launch at startup" changes the same Windows entry as an installed Pinson, and would start your build without
  `--demo`.
- Signing out clears the installed app's sign-in browser data, and the sign-in button then opens the real
  messenger.com.

Closing the window leaves the app in the tray. Quit it from the tray icon before you run it again. Otherwise
`cargo run` only brings back the old window, with the old code.

> [!CAUTION]
> Without `--demo`, a development build uses the same session, settings and message cache as an installed
> Pinson. Quit the installed app from its tray icon first: while it runs, your build exits at once and shows the
> installed window instead. And remember that Meta can suspend an account used with an unofficial client.

## Run the tests

These are the checks that run on every push:

```
cargo clippy --package missive --all-targets -- -D warnings
cargo test --package missive
go -C bridge vet ./...
go -C bridge test ./...
```

The tests need no account and no network. To run only some of them:

```
cargo test --package missive planner
go -C bridge test -run TestDispatcher ./...
```

CI also runs the Go tests with `-race` on Linux. To do that on Windows, you need GCC (MinGW-w64) in your PATH: Go
can't use the Visual Studio compiler.

## Find your way around

[docs/architecture.md](docs/architecture.md) explains how the two processes work together, which file does
what, and how to add a setting, a text or a command. The messages they exchange are described in
[docs/bridge-protocol.md](docs/bridge-protocol.md).

## Make a change

- Keep a pull request to one subject, and look at how nearby code solves the same problem first.
- Add a test when you fix a bug or change behaviour. Check that it fails without your change.
- Every text shown in the app exists in English and French, in `app/locales/`. A test fails if one is missing.
  If you only speak one of them, say so in the pull request.
- Don't run `cargo fmt` on the whole project: the Rust code isn't formatted with it, and your change would
  disappear in the noise. Go code does follow `gofmt`.
- If users will notice the change, add a line under "Unreleased" in `CHANGELOG.md` and under "Non publié" in
  `CHANGELOG.fr.md`.
- For a visual change, add a screenshot taken in demo mode.
- Commit messages can be in English or French.

### Names that must stay "missive"

The app was called Missive until version 0.3.5. The executables, the data folders, the `Missive.Desktop` Windows
identifier, the `MISSIVE_*` variables and the constants used for encryption still carry that name. Renaming them
would sign people out or lose their data, so please leave them alone.

## Working with an AI agent

You can use one. [AGENTS.md](AGENTS.md) gives it the commands, the layout and the rules of the project. Many
agents read that file on their own, and `CLAUDE.md` points Claude Code to it.

You answer for what you send: read the change, run the tests, try it in demo mode, and be ready to discuss it.
Never give an agent your Messenger cookies, your PIN or your `%APPDATA%\Missive` folder.

## Security problems

If you find a way to read someone's messages, session or keys, don't describe it in a public issue. Open one that
only says you'd like to report a security problem, and we'll find a private way to talk.

## License

Pinson is under the [AGPL-3.0-or-later](LICENSE). By sending a contribution, you agree to publish it under that
license.
