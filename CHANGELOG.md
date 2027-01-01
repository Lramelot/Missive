# Changelog

[Français](CHANGELOG.fr.md)

All notable changes to Pinson are listed here. Versions follow [Semantic Versioning](https://semver.org);
the format is based on [Keep a Changelog](https://keepachangelog.com).

## [Unreleased]

## [0.4.2] - 2027-01-01

### Fixed

- On Windows, the menu of the icon near the clock no longer opens partly behind the taskbar.
- Messages arrive faster in the conversations where Meta only announces that something changed, without sending
  the message. They could take up to 15 minutes to appear.
- When Meta closes the live stream of messages while the connection stays up, Pinson reopens it at once.

## [0.4.1] - 2026-12-28

### Changed

- The demo (`--demo`) follows the app language: its made-up chats are now available in English too.
- App wording has been reviewed in both languages, and the English schedule menu now shows AM/PM
  times.

### Fixed

- Messages could stay missing at the end of a group chat. Pinson only looked at the top of the chat
  list to find out what it had missed; it now reads the list back to its last visit.
- Opening a chat, or using "Resync", now asks Messenger for its latest messages, even when nothing
  announced new ones. If a request gets no answer, Pinson asks in another way, then tries again.
- When the connection looks fine but no longer delivers messages, Pinson notices and reconnects.
- A message that could not be decrypted at first is looked for again for a week, and a message is no
  longer dropped because one of its reactions could not be read.
- Text written next to a link was sometimes hidden by the link preview.
- A message being sent, or that failed to send, no longer disappears when its chat reloads.
- The line announcing a new poll option is shown again.

## [0.4.0] - 2026-12-28

### Changed

- Missive is now called Pinson, with a new logo. Your session, settings and messages are kept. An icon
  pinned to the taskbar keeps the old name until you pin it again.
- The installer is now called `Pinson-win-Setup.exe`. If you already have Missive, don't run it: the
  automatic update is enough.

### Added

- Settings > Diagnostics: "Report a problem" copies the diagnostics and opens a prefilled GitHub form,
  "Suggest an idea" opens another one. Nothing is sent unless you submit it.

## [0.3.5] - 2026-12-27

### Added

- A notification reports the messages received while the computer was asleep or offline. With more than three
  conversations, a single notification sums them up.
- A "Resync" button in Settings > Diagnostics reads the list and the displayed conversations again.
  A "Retry" button appears at the top of the window when the connection fails.
- An outage that only affects encrypted chats is shown at the top of the window.

### Fixed

- When the computer wakes up or the network comes back, Missive reconnects and fetches messages much
  faster. A stuck connection is replaced instead of staying silent.
- Conversations no longer have gaps after a long outage, even when many messages were missed or the
  recovery was interrupted.
- Encrypted conversations also recover the edits, deletions and reactions made in the meantime. A
  message that could not be read at first is recovered shortly after.
- When a conversation becomes encrypted, its older messages stay visible.
- A message you deleted for yourself no longer comes back.
- Unread counts better match the messages you have not read, including after reading or answering on
  another device.
- An open conversation is no longer marked as read while the window is hidden or in the background.
- The preview in the list follows the edit or deletion of the last message.
- An archived conversation that receives a message goes back to the main list.
- Sent messages keep their place in the conversation. A message that failed to send no longer hides
  who has seen the last one.
- A conversation that fails to load is loaded again on its own.
- Quitting Missive no longer loses the latest messages received, and installing an update keeps your
  drafts.

## [0.3.4] - 2026-12-12

### Fixed

- Messages received while Missive was closed or offline no longer go missing:
  - opening a conversation now fetches its missing messages, even when it was already loaded by
    hovering over it in the list;
  - when more than one page of messages was missed, Missive keeps fetching back until it reaches the
    messages it already had, instead of leaving a gap in the conversation;
  - when the saved session has expired, Missive reconnects with a fresh one instead of silently
    failing to load the history of encrypted chats.

## [0.3.3] - 2026-11-29

### Fixed

- Message text can be selected with the mouse and copied with Ctrl+C (Cmd+C on macOS), including in
  conversations opened in their own window. A copied link keeps its full address, even when it is
  displayed in shortened form.

## [0.3.2] - 2026-11-20

### Added

- Voice messages can play at 1.25×, 1.5× or 2× without the voice sounding higher. The speed button
  appears on the message being played, and the chosen speed is remembered.
- Videos play in a Missive window, with sound, seeking and full screen, instead of opening in another
  app. A video Missive cannot decode still opens in the default player. Escape closes the window.

## [0.3.1] - 2026-11-20

### Fixed

- Voice messages in end-to-end encrypted conversations play in Missive. They use the Opus format,
  which the built-in player could not decode: Missive now converts them when they are downloaded.
- Videos and files larger than 64 MB now open, up to 1 GB. Previously, the download was refused.
- Videos in encrypted conversations show their thumbnail instead of a black frame.

## [0.3.0] - 2026-11-19

### Added

- A message deleted by its sender stays readable, with "This message was deleted" above it. A message
  that arrives already deleted still shows "Message removed". Exports follow the same rule.
- If the bridge stops unexpectedly, Missive restarts it on its own. After repeated failures, an
  error screen offers a Retry button and shows the end of the technical log.

### Fixed

- In end-to-end encrypted one-to-one conversations, a message deleted or edited by the other person
  is now actually deleted or edited. Previously, the change was ignored.
- A bridge that stopped answering no longer blocks the app: every request now has a time limit, and
  images and avatars keep loading after an incident.
- After a long network outage, Missive keeps trying to reconnect (up to every 5 minutes) instead of
  giving up after 10 attempts. Encrypted conversations also keep retrying.
- An unknown value in the settings file (after going back to an older version, for example) no
  longer resets every setting: valid settings are kept, and a copy of the file is saved.
- Messages sent in the same millisecond are no longer lost when loading older history.
- The "typing…" indicator disappears on its own if the end event gets lost.
- Detached conversation windows update after an edit, a reaction or a poll vote.

### Changed

- Downloaded media, thumbnails and profile pictures move to a local cache
  (`%LOCALAPPDATA%\Missive\cache`), outside the roaming profile. Thumbnails and avatars are capped at
  500 MB.
- Dates and times follow the interface language. The search shortcut shows ⌘K on macOS.
- Consecutive messages from the same person are grouped when they are less than 5 minutes apart.
- The pinned message bar shows a preview of the pinned message.
- Less disk and CPU work: settings and drafts are written only when they change and never on the
  interface thread; conversations you have not opened in a while release their old messages from
  memory.

## [0.2.0] - 2026-11-18

### Added

- The interface is available in English and French. It follows the system language, and a
  Language setting changes it without a restart.
- Search accepts English keywords (`from:`, `in:`, `has:`, `before:`, `after:`) alongside the
  French ones, in both languages.
- Conversation exports and bridge error messages follow the app's language.

### Fixed

- Messages received while the computer was asleep now appear in the open conversation, not only in
  the sidebar preview.
- After waking up or reconnecting, recent conversations whose last activity is newer than their
  latest known message fetch the missing messages.
- Opening a conversation fetches messages newer than the local cache.
- The sidebar preview follows the newest stored message, even when Meta bumps a conversation's
  activity without sending the message.
- The media gallery no longer fails with "invalid type: null" on some conversations.

### Changed

- The macOS release builds on Intel runners and can be rerun on its own for an existing tag.
- Continuous integration no longer builds tags, which the release workflow already covers.

## [0.1.18] - 2026-11-17

First public release.

### Added

- Native Messenger client for Windows and macOS: Rust interface (GPUI) and a Go bridge based on
  mautrix-meta.
- End-to-end encrypted conversations, with history restored from your Messenger PIN.
- Replies, reactions, mentions, edits and unsends, forwarding, polls, pinned messages, link
  previews, photos, videos, files, locations, voice messages and emoji.
- Scheduled sending, reminders, advanced search, favourites, folders, quick replies, quiet hours,
  priority conversations, discreet reading, export and offline sending.
- Windows notifications with inline reply, unread badge, detachable window, launch at startup,
  automatic updates, light and dark themes.
- GIFs play inline in the conversation. Videos show a thumbnail with their duration and open in the
  system player.
- Clicking the avatar of a one-to-one conversation opens the person's Facebook profile in the
  default browser.
- The Missive icon is embedded in the executable (taskbar, shortcuts).
- After an unexpected error, Missive restarts on its own, at most once a minute.

### Fixed

- Logging back in after a logout no longer crashes. The first login attempt no longer fails.
- The login window is wider, so Meta's cookie banners fit.
- The Messenger PIN field accepts at most 6 digits.
- Scrolling over Settings, the PIN dialog, the gallery or the image viewer no longer scrolls the
  conversation behind them.
- The scrollbar is always visible. Settings keep their close button at the top while their content
  scrolls.
- Opening the detached window no longer crashes the app.

[Unreleased]: https://github.com/Lramelot/Pinson/compare/v0.4.2...HEAD
[0.4.2]: https://github.com/Lramelot/Pinson/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/Lramelot/Pinson/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/Lramelot/Pinson/compare/v0.3.5...v0.4.0
[0.3.5]: https://github.com/Lramelot/Pinson/compare/v0.3.4...v0.3.5
[0.3.4]: https://github.com/Lramelot/Pinson/compare/v0.3.3...v0.3.4
[0.3.3]: https://github.com/Lramelot/Pinson/compare/v0.3.2...v0.3.3
[0.3.2]: https://github.com/Lramelot/Pinson/compare/v0.3.1...v0.3.2
[0.3.1]: https://github.com/Lramelot/Pinson/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/Lramelot/Pinson/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/Lramelot/Pinson/compare/v0.1.18...v0.2.0
[0.1.18]: https://github.com/Lramelot/Pinson/releases/tag/v0.1.18
