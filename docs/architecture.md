# How Pinson works

Pinson is two programs. The one you see is written in Rust. It starts a second one, written in Go, which holds the
Messenger session.

```mermaid
flowchart LR
    UI["app/ (Rust, GPUI)<br>window, notifications, settings"]
    BR["bridge/ (Go)<br>session, message cache, encryption"]
    META["Meta's servers"]
    GH["GitHub Releases"]
    UI -- "commands, on stdin" --> BR
    BR -- "answers and events, on stdout" --> UI
    BR <-- "messagix and whatsmeow" --> META
    UI -- "sign-in page, some images" --> META
    UI -- "updates" --> GH
```

They are separate because the libraries that can talk to Messenger, mautrix-meta and whatsmeow, are written in Go.
The split helps elsewhere too: if the bridge crashes, the app restarts it and the window stays open. After
five crashes in five minutes, it stops trying.

They exchange one JSON object per line. [bridge-protocol.md](bridge-protocol.md) is the reference for every command,
event and error, for the files saved on disk, and for what may appear in the logs.

## The life of a message

When you receive one:

1. messagix (or whatsmeow for an encrypted chat) hands it to the bridge.
2. The bridge converts it to its own `Message` type and puts it in the store (`store.go`, `store_merge.go`), which merges
   duplicates.
3. It emits a `message` event on stdout. The cache is written to disk about 1.5 s later, so that several changes share
   one write.
4. The app reads the line in `app/src/bridge.rs` and applies it in `app/src/app.rs` (`apply_event`, then `on_message`).
5. `notify_rules.rs` decides whether to show a notification, the message is added to its chat, and GPUI redraws the
   views.

When you send one, the app shows it at once under a temporary `client_id` and calls `send`, or queues it while offline.
The bridge then emits a `message` event with the same `client_id`, and the app replaces the temporary message with it.
The answer to `send` alone doesn't do that.

## Where things are

### `app/`, the interface

| Path | Contents |
|---|---|
| `src/main.rs` | startup: Velopack hooks, settings, language, single instance, main window |
| `src/app.rs` | `MissiveApp`, the state of the whole app, and bridge events |
| `src/app/` | what the app does, by subject: `sync` (catching up), `compose`, `message_ops`, `thread_ops`, `planner`, `library` (search and media), `export`, `voice` and so on |
| `src/views/` | what the app shows: `sidebar`, `conversation`, `message`, `composer`, `settings`, the dialogs |
| `src/bridge.rs` | starts the bridge, sends requests, handles timeouts and restarts |
| `src/model.rs` | the types received from the bridge |
| `src/settings.rs` | the settings and how they are saved |
| `src/desktop.rs`, `src/notifications.rs` | tray icon, launch at startup, Windows notifications |
| `src/i18n.rs`, `locales/` | the texts, in English and French |

### `bridge/`, the Messenger session

| Path | Contents |
|---|---|
| `main.go`, `dispatcher.go` | startup, and reading and ordering requests |
| `protocol*.go` | the types sent over the wire. A few sit next to their feature, as in `diagnostics.go` |
| `commands*.go` | one handler per command, listed in the `commands` map |
| `backend.go` | the `Backend` interface, implemented twice |
| `meta*.go` | the real backend: session, connection, threads, messages |
| `demo*.go` | the demo backend, with made-up data |
| `tables*.go` | turns what Messenger sends into threads and messages |
| `e2ee*.go` | encrypted chats: sending, receiving, recovering |
| `store*.go` | the in-memory cache and its file |
| `sync.go`, `readstate.go`, `backfill.go`, `history.go` | catching up after an outage, unread counts, older messages |
| `secretfile*.go` | encryption of `cookies.json`, `session.json`, `state.json` and `cache.json` (DPAPI, on Windows only) |
| `logsafe.go` | removes private data from the logs |

`packaging/` builds the installers ([notes in French](../packaging/README.md)), and `site/` is the website, deployed
from `main`.

## Common changes

### Add or change a text

Texts live in `app/locales/*.yml`, with `en` and `fr` side by side. In code, use `t!("file.key")`, or `ts!` when GPUI
wants a `SharedString`. For a count, use `tn!`, which picks the `.one` or `.other` form. French treats 0 as singular and
English doesn't, and `tn!` handles that.

### Add a setting

1. Add a field to `Settings` in `app/src/settings.rs`, and its value in `Default`. Old settings files don't have the
   field, so the default is what existing users will get.
2. Show it in `app/src/views/settings.rs`.
3. Add its texts to `app/locales/settings.yml`.

### Add a command to the bridge

1. Describe it in [bridge-protocol.md](bridge-protocol.md), as a row in the last "Commands added in v1.x" table, with its
   parameters, result and errors. Those numbers aren't app versions.
2. Add its parameters and result to `protocol.go`.
3. Add a method to `Backend` in `backend.go`, and implement it for both `MetaBackend` and `DemoBackend`. Both use the same
   `Store`, so anything that reads the cache goes in `store*.go`. Call `requireLogin()` first in each one; the demo
   backend does it while holding `d.mu`. The demo version lets people test the feature without an account.
4. Write the handler and add it to the `commands` map in `commands.go`. A command without parameters calls
   `noParams(raw)`.
5. Test it in `bridge/*_test.go`. `newDemoHarness` sends JSON lines to the demo backend, and `loggedInBackend` gives you a
   `MetaBackend` that needs no network. If the command needs a session, add it to the list in
   `TestCacheIsKeptButHiddenWhileLoggedOut`.
6. Call it from `app/src/app/` with `bridge.request(...)`, or `bridge.call::<T>(...)` to get a typed result.
7. A command has 60 seconds to answer. If it can take longer, add it to `LONG_COMMANDS` in `app/src/bridge.rs`, and to the
   list in the test `long_commands_get_the_long_timeout`.

To try a command by hand, in bash:

```
(echo '{"id":1,"cmd":"threads"}'; sleep 1) | ./bridge/missive-bridge.exe --demo --data-dir /tmp/pinson-demo
```

## Rules the code relies on

- The bridge writes only protocol lines to stdout. A stray `fmt.Println` breaks the app. Logs go to stderr.
- Logs never contain message text, names, cookies or tokens, because people paste them into public issues.
  `logsafe.go` hides sensitive fields in the Go logs, but it can't recognise a name written inside `Msg(...)`. Nothing
  filters `eprintln!` in the Rust code: what you print is what ends up in the log.
- `state.json`, which records how far the bridge has read Meta's queue, is written only after `cache.json`. The other
  way round, a crash could lose messages.
- `whatsmeow.db` holds the encryption keys. If they are lost, so is access to some messages. The bridge never deletes the
  file. It removes the device inside only when you sign out, when you sign in with another account, or when Meta rejects
  the device and a new one has to be registered.
- Settings and cache files are read by newer and older versions. Give new fields a default, and don't change the meaning
  of existing ones.

## Useful variables

| Variable | Effect |
|---|---|
| `MISSIVE_BRIDGE` | path of the bridge to start, instead of looking next to the app and in `bridge/` |
| `MISSIVE_DEMO=1` | same as `--demo` |
| `MISSIVE_LOG_LEVEL` | log level of the bridge started by the app: `trace`, `debug`, `info`, `warn` or `error`. If you start the bridge yourself, use `--log-level` |
| `MISSIVE_UPDATE_URL` | set at build time: where the app looks for updates. A build without it doesn't update itself |

On Windows, the logs are in `%LOCALAPPDATA%\Missive\logs` (`missive-demo.log` in demo mode).

## Learn more

About the interface:

- [GPUI](https://www.gpui.rs) and its [API documentation](https://docs.rs/gpui)
- [gpui-kit](https://github.com/longbridge/gpui-kit), the components Pinson uses
- [rust-i18n](https://docs.rs/rust-i18n), for translations

About Messenger:

- [mautrix-meta](https://github.com/mautrix/meta) and its
  [messagix](https://github.com/mautrix/meta/tree/main/pkg/messagix) package, which speaks Messenger's protocol
- [mautrix-meta's guide to signing in](https://docs.mau.fi/bridges/go/meta/authentication.html), which also covers
  account blocks
- [whatsmeow](https://github.com/tulir/whatsmeow), used for encrypted chats
- [Meta's overview of end-to-end encryption in Messenger](https://engineering.fb.com/wp-content/uploads/2023/12/MessengerEnd-to-EndEncryptionOverview_12-6-2023.pdf) (PDF)
- [Signal's specifications](https://signal.org/docs/), on which that encryption is based

About distribution:

- [Velopack](https://docs.velopack.io), for the installer and updates
