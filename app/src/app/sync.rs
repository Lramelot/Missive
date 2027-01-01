use std::{
    collections::{HashMap, HashSet},
    time::{Duration, Instant},
};

use gpui_kit::*;
use serde_json::json;

use super::{Link, MissiveApp, Screen};
use crate::{
    model::{E2eeConnectionEvent, Message, Thread},
    notifications::Notification,
};

const REFRESH_EVERY: Duration = Duration::from_secs(10);
const RESYNC_EVERY: Duration = Duration::from_secs(5);
const RELOAD_DELAY: Duration = Duration::from_secs(2);
const E2EE_PATIENCE: Duration = Duration::from_secs(3);
const MISSED_QUIET: Duration = Duration::from_secs(5);
const MISSED_RECENT_QUIET: Duration = Duration::from_secs(1);
const MISSED_RECENT_MS: i64 = 60_000;
const MISSED_LIMIT: Duration = Duration::from_secs(30);
const MISSED_SEPARATELY: usize = 3;

#[derive(Default)]
pub(crate) struct Sync {
    pub(super) requests: ThreadRequests,
    pub(super) failed: HashSet<String>,
    refreshed: HashMap<String, Instant>,
    refresh_pending: HashSet<String>,
    resynced: Option<Instant>,
    missed: Missed,
    e2ee: E2eeLink,
}

#[derive(Default)]
struct Missed {
    messages: Vec<Message>,
    window: Option<(Instant, Instant)>,
    recent: bool,
    announced: HashMap<String, i64>,
}

impl Missed {
    fn collect(&mut self, messages: &[Message], now: Instant) -> bool {
        let before = self.messages.len();
        self.messages
            .extend(messages.iter().filter(|m| !m.is_outgoing).cloned());
        if self.messages.len() == before {
            return false;
        }
        let opened = self.window.is_none();
        let first = self.window.map_or(now, |(first, _)| first);
        self.window = Some((first, now));
        let since = chrono::Utc::now().timestamp_millis() - MISSED_RECENT_MS;
        self.recent = self.messages.iter().all(|m| m.timestamp_ms >= since);
        opened
    }

    fn wait(&self, now: Instant) -> Option<Duration> {
        let (first, last) = self.window?;
        let quiet = if self.recent {
            MISSED_RECENT_QUIET
        } else {
            MISSED_QUIET
        };
        let due = (last + quiet).min(first + MISSED_LIMIT);
        Some(due.saturating_duration_since(now))
    }

    fn take(&mut self) -> Vec<Message> {
        self.window = None;
        std::mem::take(&mut self.messages)
    }

    fn is_news(&self, message: &Message) -> bool {
        self.announced
            .get(&message.thread_id)
            .is_none_or(|at| message.timestamp_ms > *at)
    }

    fn announce(&mut self, message: &Message) {
        let at = self.announced.entry(message.thread_id.clone()).or_default();
        *at = message.timestamp_ms.max(*at);
    }
}

#[derive(Default)]
pub(super) struct ThreadRequests {
    started: u64,
    in_flight: usize,
    events: HashMap<String, (u64, Option<Thread>)>,
}

impl ThreadRequests {
    pub(super) fn begin(&mut self) -> u64 {
        self.started += 1;
        self.in_flight += 1;
        self.started
    }

    pub(super) fn record(&mut self, thread_id: &str, thread: Option<&Thread>) {
        if self.in_flight > 0 {
            self.events
                .insert(thread_id.to_string(), (self.started, thread.cloned()));
        }
    }

    pub(super) fn merge(&self, request: u64, threads: &mut Vec<Thread>) {
        for (thread_id, (stamp, thread)) in &self.events {
            if *stamp < request {
                continue;
            }
            let index = threads.iter().position(|t| t.id == *thread_id);
            match (index, thread) {
                (Some(index), Some(thread)) => threads[index] = thread.clone(),
                (Some(index), None) => {
                    threads.remove(index);
                }
                (None, Some(thread)) => threads.push(thread.clone()),
                (None, None) => {}
            }
        }
    }

    pub(super) fn finish(&mut self) {
        self.in_flight = self.in_flight.saturating_sub(1);
        if self.in_flight == 0 {
            self.events.clear();
        }
    }
}

#[derive(Clone, Debug, Default, PartialEq)]
enum E2eeLink {
    #[default]
    Unknown,
    Connected,
    Disconnected(Instant),
    Failed,
}

#[derive(Clone, Debug, PartialEq)]
pub(crate) enum E2eeNotice {
    Reconnecting,
    Failed,
}

fn next_e2ee(current: &E2eeLink, state: &str, now: Instant) -> E2eeLink {
    match (state, current) {
        ("connected", _) => E2eeLink::Connected,
        ("error", _) => E2eeLink::Failed,
        ("disconnected", E2eeLink::Failed | E2eeLink::Disconnected(_)) => current.clone(),
        ("disconnected", _) => E2eeLink::Disconnected(now),
        _ => current.clone(),
    }
}

fn e2ee_notice(state: &E2eeLink, link: Link, now: Instant) -> Option<E2eeNotice> {
    if link != Link::Online {
        return None;
    }
    match state {
        E2eeLink::Disconnected(since)
            if now.saturating_duration_since(*since) >= E2EE_PATIENCE =>
        {
            Some(E2eeNotice::Reconnecting)
        }
        E2eeLink::Failed => Some(E2eeNotice::Failed),
        _ => None,
    }
}

fn wait_before(last: Option<Instant>, every: Duration, now: Instant) -> Duration {
    last.map_or(Duration::ZERO, |at| {
        every.saturating_sub(now.saturating_duration_since(at))
    })
}

fn latest_per_thread(messages: Vec<Message>, keep: impl Fn(&Message) -> bool) -> Vec<Message> {
    let mut latest: Vec<Message> = Vec::new();
    for message in messages.into_iter().filter(keep) {
        match latest.iter_mut().find(|m| m.thread_id == message.thread_id) {
            Some(known) if known.timestamp_ms <= message.timestamp_ms => *known = message,
            Some(_) => {}
            None => latest.push(message),
        }
    }
    latest.sort_by_key(|message| message.timestamp_ms);
    latest
}

fn still_missed(message: &Message, thread: &Thread) -> bool {
    !message.is_outgoing
        && !message.deleted
        && (thread.unread_count > 0 || thread.last_read_ms == 0)
        && message.timestamp_ms > thread.last_read_ms
}

fn missed_summary(latest: &[Message]) -> Option<usize> {
    (latest.len() > MISSED_SEPARATELY).then_some(latest.len())
}

impl MissiveApp {
    fn displayed_threads(&self) -> HashSet<String> {
        self.selected
            .iter()
            .chain(self.popout_active.keys())
            .cloned()
            .collect()
    }

    fn is_displayed(&self, thread_id: &str) -> bool {
        self.selected.as_deref() == Some(thread_id) || self.popout_active.contains_key(thread_id)
    }

    pub(crate) fn wake(&self, cx: &mut Context<Self>) {
        if !matches!(self.screen, Screen::Main) {
            return;
        }
        let Some(bridge) = self.bridge() else { return };
        cx.background_spawn(async move {
            if let Err(err) = bridge.request("wake", json!({})).await {
                eprintln!("[app] wake failed: {err}");
            }
        })
        .detach();
    }

    pub(crate) fn resync(&mut self, cx: &mut Context<Self>) {
        if self.link == Link::Error {
            self.connect(true, cx);
            cx.notify();
            return;
        }
        let now = Instant::now();
        if !wait_before(self.sync.resynced, RESYNC_EVERY, now).is_zero() {
            return;
        }
        self.sync.resynced = Some(now);
        let Some(bridge) = self.bridge() else { return };
        cx.spawn(async move |this, cx| {
            if let Err(err) = bridge.request("wake", json!({})).await {
                eprintln!("[app] wake failed: {err}");
            }
            let _ = this.update(cx, |this, cx| this.reload_displayed(cx));
        })
        .detach();
        self.show_toast(t!("app.resync.started"), cx);
    }

    fn reload_displayed(&mut self, cx: &mut Context<Self>) {
        self.load_threads(cx);
        for thread_id in self.displayed_threads() {
            if self.messages.contains_key(&thread_id) {
                self.refresh_messages(thread_id, cx);
            } else {
                self.load_messages(thread_id, cx);
            }
        }
    }

    pub(super) fn catch_up_displayed(&mut self, cx: &mut Context<Self>) {
        for thread_id in self.displayed_threads() {
            self.catch_up_thread(&thread_id, true, cx);
        }
    }

    pub(crate) fn catch_up_thread(
        &mut self,
        thread_id: &str,
        reload_failed: bool,
        cx: &mut Context<Self>,
    ) {
        if !self.messages.contains_key(thread_id) {
            if reload_failed || !self.sync.failed.contains(thread_id) {
                self.load_messages(thread_id.to_string(), cx);
            }
            return;
        }
        self.sync.failed.remove(thread_id);
        let wait = wait_before(
            self.sync.refreshed.get(thread_id).copied(),
            REFRESH_EVERY,
            Instant::now(),
        );
        if wait.is_zero() {
            self.refresh_messages(thread_id.to_string(), cx);
            return;
        }
        if !self.sync.refresh_pending.insert(thread_id.to_string()) {
            return;
        }
        let thread_id = thread_id.to_string();
        cx.spawn(async move |this, cx| {
            cx.background_executor().timer(wait).await;
            let _ = this.update(cx, |this, cx| {
                if this.sync.refresh_pending.remove(&thread_id) && this.is_displayed(&thread_id) {
                    this.catch_up_thread(&thread_id, false, cx);
                }
            });
        })
        .detach();
    }

    pub(super) fn note_refresh(&mut self, thread_id: &str) {
        self.sync
            .refreshed
            .insert(thread_id.to_string(), Instant::now());
    }

    pub(super) fn reload_later(&mut self, thread_id: &str, cx: &mut Context<Self>) -> bool {
        if !self.is_displayed(thread_id) || !self.sync.failed.insert(thread_id.to_string()) {
            return false;
        }
        let thread_id = thread_id.to_string();
        cx.spawn(async move |this, cx| {
            cx.background_executor().timer(RELOAD_DELAY).await;
            let _ = this.update(cx, |this, cx| {
                if this.is_displayed(&thread_id) {
                    this.catch_up_thread(&thread_id, true, cx);
                }
            });
        })
        .detach();
        true
    }

    pub(super) fn on_e2ee_connection(
        &mut self,
        event: E2eeConnectionEvent,
        cx: &mut Context<Self>,
    ) {
        if let Some(detail) = &event.detail {
            eprintln!("[app] encrypted chats {}: {detail}", event.state);
        }
        let next = next_e2ee(&self.sync.e2ee, &event.state, Instant::now());
        if next == self.sync.e2ee {
            return;
        }
        if matches!(next, E2eeLink::Disconnected(_)) {
            cx.spawn(async move |this, cx| {
                cx.background_executor().timer(E2EE_PATIENCE).await;
                let _ = this.update(cx, |_, cx| cx.notify());
            })
            .detach();
        }
        self.sync.e2ee = next;
    }

    pub(super) fn forget_e2ee_link(&mut self) {
        self.sync.e2ee = E2eeLink::Unknown;
    }

    pub(crate) fn e2ee_notice(&self) -> Option<E2eeNotice> {
        e2ee_notice(&self.sync.e2ee, self.link, Instant::now())
    }

    pub(super) fn collect_missed(&mut self, messages: &[Message], cx: &mut Context<Self>) {
        if !self.sync.missed.collect(messages, Instant::now()) {
            return;
        }
        cx.spawn(async move |this, cx| {
            while let Ok(Some(wait)) =
                this.update(cx, |this, _| this.sync.missed.wait(Instant::now()))
            {
                if wait.is_zero() {
                    let _ = this.update(cx, |this, cx| this.notify_missed(cx));
                    break;
                }
                cx.background_executor().timer(wait).await;
            }
        })
        .detach();
    }

    pub(super) fn note_announced(&mut self, message: &Message) {
        self.sync.missed.announce(message);
    }

    fn notify_missed(&mut self, cx: &mut Context<Self>) {
        let missed = self.sync.missed.take();
        if !self.settings.notifications {
            return;
        }
        let latest = latest_per_thread(missed, |message| {
            let is_selected = self.selected.as_deref() == Some(message.thread_id.as_str());
            let thread = self.threads.iter().find(|t| t.id == message.thread_id);
            thread.is_some_and(|thread| still_missed(message, thread))
                && self.sync.missed.is_news(message)
                && !self.is_thread_in_view(&message.thread_id, is_selected)
                && self.should_notify(message, thread)
        });
        for message in &latest {
            self.note_announced(message);
        }
        if let Some(count) = missed_summary(&latest) {
            self.show_notification(
                Notification {
                    title: t!("app.notification.missed_title").to_string(),
                    body: t!("app.notification.missed_body", count = count).to_string(),
                    thread_id: String::new(),
                },
                cx,
            );
            return;
        }
        for message in &latest {
            self.show_notification(self.message_notification(message), cx);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn thread(id: &str, snippet: &str) -> Thread {
        serde_json::from_value(json!({
            "id": id, "name": id, "snippet": snippet, "last_activity_ms": 1,
        }))
        .unwrap()
    }

    fn message(id: &str, thread_id: &str, timestamp_ms: i64) -> Message {
        Message {
            id: id.into(),
            thread_id: thread_id.into(),
            timestamp_ms,
            ..Message::default()
        }
    }

    #[::core::prelude::v1::test]
    fn threads_received_during_the_request_survive_the_answer() {
        let mut requests = ThreadRequests::default();
        requests.record("ignored", Some(&thread("ignored", "")));
        let request = requests.begin();
        requests.record("a", Some(&thread("a", "live")));
        requests.record("new", Some(&thread("new", "live")));
        requests.record("gone", None);
        let mut answer = vec![thread("a", "old"), thread("b", "old"), thread("gone", "old")];
        requests.merge(request, &mut answer);
        let mut merged: Vec<(String, String)> =
            answer.into_iter().map(|t| (t.id, t.snippet)).collect();
        merged.sort();
        let expected = [("a", "live"), ("b", "old"), ("new", "live")]
            .map(|(id, snippet)| (id.to_string(), snippet.to_string()));
        assert_eq!(merged, expected);
    }

    #[::core::prelude::v1::test]
    fn an_event_older_than_the_request_does_not_override_its_answer() {
        let mut requests = ThreadRequests::default();
        let first = requests.begin();
        requests.record("a", Some(&thread("a", "live")));
        let second = requests.begin();
        requests.finish();
        let mut answer = vec![thread("a", "fresh")];
        requests.merge(second, &mut answer);
        assert_eq!(answer[0].snippet, "fresh");
        requests.merge(first, &mut answer);
        assert_eq!(answer[0].snippet, "live");
        requests.finish();
        assert!(requests.events.is_empty());
    }

    #[::core::prelude::v1::test]
    fn refreshes_are_spaced_out() {
        let now = Instant::now();
        assert_eq!(wait_before(None, REFRESH_EVERY, now), Duration::ZERO);
        assert_eq!(
            wait_before(Some(now), REFRESH_EVERY, now + Duration::from_secs(4)),
            Duration::from_secs(6)
        );
        assert_eq!(
            wait_before(Some(now), REFRESH_EVERY, now + Duration::from_secs(10)),
            Duration::ZERO
        );
    }

    #[::core::prelude::v1::test]
    fn an_encrypted_outage_shows_after_three_seconds_while_messenger_is_online() {
        let now = Instant::now();
        let down = next_e2ee(&E2eeLink::Connected, "disconnected", now);
        let later = now + Duration::from_secs(2);
        assert_eq!(e2ee_notice(&down, Link::Online, later), None);
        let down = next_e2ee(&down, "disconnected", later);
        let shown = now + Duration::from_secs(3);
        assert_eq!(
            e2ee_notice(&down, Link::Online, shown),
            Some(E2eeNotice::Reconnecting)
        );
        assert_eq!(e2ee_notice(&down, Link::Reconnecting, shown), None);
        assert_eq!(e2ee_notice(&E2eeLink::Unknown, Link::Online, shown), None);
        let up = next_e2ee(&down, "connected", shown);
        assert_eq!(e2ee_notice(&up, Link::Online, shown), None);
    }

    #[::core::prelude::v1::test]
    fn an_encrypted_failure_stays_until_the_next_connection() {
        let now = Instant::now();
        let failed = next_e2ee(&E2eeLink::Connected, "error", now);
        let still = next_e2ee(&failed, "disconnected", now);
        let still = next_e2ee(&still, "unknown", now);
        assert_eq!(
            e2ee_notice(&still, Link::Online, now),
            Some(E2eeNotice::Failed)
        );
        assert_eq!(next_e2ee(&still, "connected", now), E2eeLink::Connected);
    }

    #[::core::prelude::v1::test]
    fn missed_messages_wait_for_a_quiet_moment_but_not_forever() {
        let start = Instant::now();
        let at = |seconds: u64| start + Duration::from_secs(seconds);
        let mut missed = Missed::default();
        let sent = Message {
            is_outgoing: true,
            ..message("sent", "a", 1)
        };
        assert!(!missed.collect(&[sent], start));
        assert_eq!(missed.wait(start), None);
        assert!(missed.collect(&[message("a1", "a", 1)], start));
        assert_eq!(missed.wait(at(1)), Some(Duration::from_secs(4)));
        for second in (4..=28).step_by(4) {
            assert!(!missed.collect(&[message("b1", "b", 2)], at(second)));
        }
        assert_eq!(missed.wait(at(28)), Some(Duration::from_secs(2)));
        assert_eq!(missed.wait(at(30)), Some(Duration::ZERO));
        assert_eq!(missed.take().len(), 8);
        assert_eq!(missed.wait(at(30)), None);
        assert!(missed.collect(&[message("c1", "c", 3)], at(31)));
        assert_eq!(missed.wait(at(36)), Some(Duration::ZERO));
    }

    #[::core::prelude::v1::test]
    fn a_message_just_sent_is_announced_sooner() {
        let start = Instant::now();
        let sent = chrono::Utc::now().timestamp_millis();
        let mut missed = Missed::default();
        assert!(missed.collect(&[message("a1", "a", sent)], start));
        assert_eq!(missed.wait(start), Some(Duration::from_secs(1)));
        assert!(!missed.collect(&[message("b1", "b", 1)], start));
        assert_eq!(missed.wait(start), Some(Duration::from_secs(5)));
    }

    #[::core::prelude::v1::test]
    fn a_thread_is_never_announced_for_an_older_message() {
        let mut missed = Missed::default();
        assert!(missed.is_news(&message("a1", "a", 10)));
        missed.announce(&message("a1", "a", 10));
        missed.announce(&message("a0", "a", 5));
        assert!(!missed.is_news(&message("a2", "a", 9)));
        assert!(!missed.is_news(&message("a1", "a", 10)));
        assert!(missed.is_news(&message("a3", "a", 11)));
        assert!(missed.is_news(&message("b1", "b", 1)));
    }

    #[::core::prelude::v1::test]
    fn more_than_three_threads_give_a_single_notification() {
        let latest: Vec<Message> = ["a", "b", "c", "d"].map(|id| message(id, id, 1)).into();
        assert_eq!(missed_summary(&latest[..3]), None);
        assert_eq!(missed_summary(&latest), Some(4));
    }

    #[::core::prelude::v1::test]
    fn missed_messages_give_one_notification_per_thread() {
        let latest = latest_per_thread(
            vec![
                message("a2", "a", 20),
                message("a1", "a", 10),
                message("b1", "b", 5),
                message("b2", "b", 30),
                message("c1", "c", 40),
            ],
            |m| m.id != "b2",
        );
        let ids: Vec<&str> = latest.iter().map(|m| m.id.as_str()).collect();
        assert_eq!(ids, ["b1", "a2", "c1"]);
    }

    #[::core::prelude::v1::test]
    fn a_missed_message_read_elsewhere_is_not_announced() {
        let message = Message {
            timestamp_ms: 10,
            ..Message::default()
        };
        let unread = Thread {
            unread_count: 1,
            ..thread("a", "")
        };
        assert!(still_missed(&message, &unread));
        assert!(still_missed(&message, &thread("a", "")));
        assert!(!still_missed(
            &message,
            &Thread {
                last_read_ms: 5,
                ..thread("a", "")
            }
        ));
        assert!(!still_missed(
            &message,
            &Thread {
                last_read_ms: 10,
                ..unread.clone()
            }
        ));
        assert!(!still_missed(
            &Message {
                is_outgoing: true,
                ..message.clone()
            },
            &unread
        ));
        assert!(!still_missed(
            &Message {
                deleted: true,
                ..message
            },
            &unread
        ));
    }
}
