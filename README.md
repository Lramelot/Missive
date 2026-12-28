<div align="center">

<img src="site/logo.svg" width="88" alt="">

# Pinson

Facebook Messenger in a real Windows app. Free, open source and unofficial.

[**Download for Windows**](https://github.com/Lramelot/Pinson/releases/latest/download/Pinson-win-Setup.exe) · [Website](https://lramelot.github.io/Pinson/en/) · [Changelog](CHANGELOG.md) · [Français](README.fr.md)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/dark.png">
  <img src="docs/images/light.png" width="860" alt="Pinson's main window: the chat list on the left, a group chat on the right">
</picture>

<sub>Demo mode: the people and messages are made up.</sub>

</div>

Pinson shows your Messenger chats, encrypted ones included, in a window of their own. The interface is
written in Rust with [GPUI](https://www.gpui.rs), the toolkit behind the Zed editor. A small Go
program based on [mautrix-meta](https://github.com/mautrix/meta) does the talking with Meta.

Meta [shut down its own Messenger apps](https://techcrunch.com/2025/12/15/facebook-messengers-desktop-app-is-no-more/)
for Windows and Mac in December 2025.

> [!WARNING]
> Meta neither makes nor approves Pinson. Using an unofficial client breaks Messenger's terms of
> service, and Meta may ask you to verify your account or suspend it. If losing that account would
> hurt, don't use Pinson with it.

## What it adds to Messenger

<img align="right" width="270" src="docs/images/search-en.png" alt="Search results for from:Ryan, grouped by chat">

- Schedule a message for tonight, or for a date in the coming year (Pinson has to be running then).
- Search with `from:Ryan`, `in:Roommates`, `has:photo` or `before:march 2025`.
- Read a message without sending the "seen" receipt, and type without showing "typing…".
- Set quiet hours, and let a few people or words through anyway.
- Get a reminder about a message, or star it privately.
- Sort chats into your own folders, and save replies you can call up with `/`.
- Export a chat to HTML, Markdown or JSON, with all its photos and files.
- Write while offline: your messages leave when the network comes back.

<br clear="all"><br>

<img src="docs/images/schedule-en.png" width="860" alt="The schedule menu: tonight, tomorrow, Monday, or pick a date">

The rest works as you'd expect: groups, replies, reactions, mentions, edits, polls, pinned messages,
voice messages, photos, videos and files. Windows notifications let you answer without opening the
app, and there is a dark theme. The interface comes in English and French.

Pinson can't make audio or video calls. For those, you still need Messenger.

## Install

Download [`Pinson-win-Setup.exe`](https://github.com/Lramelot/Pinson/releases/latest/download/Pinson-win-Setup.exe)
and run it. It installs for your Windows account only, asks for no administrator rights, and then
updates itself.

The installer isn't signed yet, so Windows may say it "protected your PC". Choose "More info", then
"Run anyway". GitHub builds every release in public from this repository, and you can
[read the build](.github/workflows/release.yml) or do it yourself.

On first launch you sign in on Messenger's own page, in a built-in window. If you have encrypted
chats, Pinson then asks for your Messenger PIN to restore their history. Turn on two-factor
authentication on your account beforehand: mautrix-meta recommends it.

There is also an experimental Mac package. It isn't signed, so macOS blocks it by default, and it
gets much less testing than the Windows version.

## Privacy

There is no Pinson server and no telemetry. The app talks to Meta for your messages and to GitHub for
its updates.

Pinson never sees your password. It keeps the session cookies, and Windows encrypts them on your
disk (DPAPI) along with the message cache. The keys for end-to-end encryption and the photos and
files you download are not encrypted by Pinson: only your Windows account protects them.

The app used to be called Missive, and its folders still carry that name:

| Folder | Contents |
|---|---|
| `%APPDATA%\Missive` | session, settings, message cache, encryption keys |
| `%LOCALAPPDATA%\Missive\cache` | downloaded media, thumbnails, profile pictures |
| `%LOCALAPPDATA%\Missive\logs` | technical logs, without message text, names or cookies |

## Bugs and ideas

In the app, open Settings and choose "Report a problem". It copies the diagnostics and opens a form
here on GitHub. You can also [open the form directly](https://github.com/Lramelot/Pinson/issues/new/choose).
Issues are public, so leave private messages and names out of them.

## Build it yourself

You need stable Rust (with MSVC on Windows, or Xcode on macOS) and Go 1.27 or later.

```
go -C bridge build -o missive-bridge.exe .
cargo run -- --demo
```

On macOS, name the first output `missive-bridge`, without `.exe`. `--demo` starts the app with made-up chats, which is
handy for trying it without an account.
For a real build, use `cargo build --release`. The app looks for `missive-bridge(.exe)` next to its
executable, then in `bridge/`, or wherever the `MISSIVE_BRIDGE` variable points.

| Folder | Contents |
|---|---|
| `app/` | the interface, in Rust |
| `bridge/` | the Go process that talks to Meta, through mautrix-meta and whatsmeow |
| `docs/bridge-protocol.md` | the JSON protocol between the two, over stdin and stdout |
| `packaging/` | the Windows installer and the macOS package ([notes in French](packaging/README.md)) |

## Contributing

Bug reports, ideas, translations and code are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) covers the setup, the
tests and pull requests, and [docs/architecture.md](docs/architecture.md) explains how the code fits together. If
you work with an AI agent, [AGENTS.md](AGENTS.md) is for it.

## License

[AGPL-3.0-or-later](LICENSE), like mautrix-meta. The Figtree font is under the
[SIL Open Font License](app/assets/fonts/Figtree-OFL.txt). Messenger and Facebook are trademarks of
Meta.
