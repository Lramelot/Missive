use std::{
    collections::{HashMap, HashSet},
    ops::{Deref, Range},
};

use super::message_ops::is_local;
use crate::model::{Message, ReplyPreview};

const ECHO_SLACK_MS: i64 = 1_000;
pub(crate) const KEPT_RECENT_THREADS: usize = 8;
pub(crate) const COLD_THREAD_MESSAGES: usize = 80;

#[derive(Default)]
pub(crate) struct MessageStore {
    lists: HashMap<String, Vec<Message>>,
    revisions: HashMap<String, u64>,
    next_revision: u64,
}

impl Deref for MessageStore {
    type Target = HashMap<String, Vec<Message>>;

    fn deref(&self) -> &Self::Target {
        &self.lists
    }
}

impl MessageStore {
    pub(crate) fn revision(&self, thread_id: &str) -> u64 {
        self.revisions.get(thread_id).copied().unwrap_or(0)
    }

    pub(crate) fn touch(&mut self, thread_id: &str) {
        self.next_revision += 1;
        match self.revisions.get_mut(thread_id) {
            Some(revision) => *revision = self.next_revision,
            None => {
                self.revisions
                    .insert(thread_id.to_string(), self.next_revision);
            }
        }
    }

    pub(crate) fn get_mut(&mut self, thread_id: &str) -> Option<&mut Vec<Message>> {
        if !self.lists.contains_key(thread_id) {
            return None;
        }
        self.touch(thread_id);
        self.lists.get_mut(thread_id)
    }

    pub(crate) fn insert(&mut self, thread_id: String, list: Vec<Message>) -> Option<Vec<Message>> {
        self.touch(&thread_id);
        self.lists.insert(thread_id, list)
    }

    pub(crate) fn remove(&mut self, thread_id: &str) -> Option<Vec<Message>> {
        self.touch(thread_id);
        self.lists.remove(thread_id)
    }

    pub(crate) fn clear(&mut self) {
        let ids: Vec<String> = self.lists.keys().cloned().collect();
        for id in ids {
            self.touch(&id);
        }
        self.lists.clear();
    }

    pub(crate) fn trim_to_latest(&mut self, thread_id: &str, keep: usize) -> Vec<Message> {
        let Some(list) = self.lists.get_mut(thread_id) else {
            return Vec::new();
        };
        if list.len() <= keep {
            return Vec::new();
        }
        let evicted: Vec<Message> = list.drain(..list.len() - keep).collect();
        self.touch(thread_id);
        evicted
    }

    pub(crate) fn cold_threads(&self, keep: &HashSet<&str>, limit: usize) -> Vec<String> {
        self.lists
            .iter()
            .filter(|(id, list)| list.len() > limit && !keep.contains(id.as_str()))
            .map(|(id, _)| id.clone())
            .collect()
    }
}

pub(crate) fn remember_recent(recent: &mut Vec<String>, thread_id: &str, capacity: usize) {
    recent.retain(|id| id != thread_id);
    recent.insert(0, thread_id.to_string());
    recent.truncate(capacity);
}

pub(crate) enum Buffered {
    Received(Message),
    Updated(Message),
    Removed(String),
}

pub(crate) fn replacement(existing: &Message, mut incoming: Message) -> Option<Message> {
    if incoming.client_id.is_none() {
        incoming.client_id = existing.client_id.clone();
    }
    (incoming != *existing).then_some(incoming)
}

pub(crate) fn replay(messages: &mut Vec<Message>, buffered: Vec<Buffered>, whole: bool) {
    let oldest = messages.iter().map(|m| m.timestamp_ms).min();
    let answered: HashSet<String> = messages.iter().map(|m| m.id.clone()).collect();
    for event in buffered {
        match event {
            Buffered::Received(message) if answered.contains(&message.id) => {}
            Buffered::Received(message) | Buffered::Updated(message)
                if messages.iter().any(|m| m.id == message.id) =>
            {
                if let Some(existing) = messages.iter_mut().find(|m| m.id == message.id)
                    && let Some(replaced) = replacement(existing, message)
                {
                    *existing = replaced;
                }
            }
            Buffered::Received(message)
                if whole || oldest.is_none_or(|oldest| message.timestamp_ms >= oldest) =>
            {
                messages.push(message)
            }
            Buffered::Received(_) | Buffered::Updated(_) => {}
            Buffered::Removed(id) => messages.retain(|m| m.id != id),
        }
    }
    messages.sort_by_key(|message| message.timestamp_ms);
}

pub(crate) fn quoted(list: &[Message], id: &str) -> Option<ReplyPreview> {
    list.iter().find(|m| m.id == id).map(|quoted| ReplyPreview {
        id: quoted.id.clone(),
        sender_name: quoted.sender_name.clone(),
        text: quoted.text.clone(),
        kind: quoted.attachments.first().map(|a| a.kind.clone()),
    })
}

pub(crate) fn missing_bubbles<'a>(
    messages: &[Message],
    waiting: impl Iterator<Item = &'a str>,
) -> Vec<(i64, String)> {
    let mut missing: Vec<(i64, u64, String)> = waiting
        .filter(|id| !messages.iter().any(|m| m.client_id.as_deref() == Some(id)))
        .filter_map(|id| {
            let (sent_ms, number) = id.strip_prefix("local-")?.split_once('-')?;
            Some((sent_ms.parse().ok()?, number.parse().ok()?, id.to_string()))
        })
        .collect();
    missing.sort();
    missing.into_iter().map(|(sent_ms, _, id)| (sent_ms, id)).collect()
}

#[derive(Default)]
pub(crate) struct Backfill {
    pub(crate) echoes: Vec<Message>,
    pub(crate) changed: Vec<Message>,
    pub(crate) older: Vec<Message>,
    pub(crate) newer: Vec<Message>,
    pub(crate) skipped: bool,
}

pub(crate) fn sort_backfill(list: &[Message], incoming: Vec<Message>, whole: bool) -> Backfill {
    let known: HashMap<&str, &Message> = list.iter().map(|m| (m.id.as_str(), m)).collect();
    let oldest = list.iter().find(|m| !is_local(m)).map(|m| m.timestamp_ms);
    let mut sorted = Backfill::default();
    let mut confirmed: HashSet<&str> = HashSet::new();
    for message in incoming {
        let bubble = message
            .client_id
            .as_deref()
            .and_then(|id| known.get(id))
            .filter(|m| is_local(m));
        if let Some(bubble) = bubble {
            if confirmed.insert(&bubble.id) {
                sorted.echoes.push(message);
            } else {
                sorted.newer.push(message);
            }
        } else if let Some(existing) = known.get(message.id.as_str()) {
            sorted.changed.extend(replacement(existing, message));
        } else if oldest.is_some_and(|oldest| message.timestamp_ms >= oldest) {
            sorted.newer.push(message);
        } else if whole || oldest.is_none() {
            sorted.older.push(message);
        } else {
            sorted.skipped = true;
        }
    }
    sorted.older.sort_by_key(|m| m.timestamp_ms);
    sorted.newer.sort_by_key(|m| m.timestamp_ms);
    sorted
}

pub(crate) fn sorted_position(list: &[Message], timestamp_ms: i64) -> usize {
    list.iter()
        .rposition(|m| !is_local(m) && m.timestamp_ms <= timestamp_ms)
        .map_or(0, |index| index + 1)
}

pub(crate) fn newest(list: &[Message]) -> Option<&Message> {
    list.iter().max_by_key(|message| message.timestamp_ms)
}

pub(crate) fn place_echo(list: &mut Vec<Message>, bubble: usize, echo: Message) -> usize {
    list.remove(bubble);
    let position = echo_position(list, bubble, echo.timestamp_ms);
    list.insert(position, echo);
    position
}

fn echo_position(others: &[Message], bubble: usize, timestamp_ms: i64) -> usize {
    let pending = others.iter().position(is_local).unwrap_or(others.len());
    let kept = bubble.min(pending);
    let confirmed = |m: &&Message| !is_local(m);
    let too_early = others[..kept]
        .iter()
        .rfind(confirmed)
        .is_some_and(|before| before.timestamp_ms - timestamp_ms > ECHO_SLACK_MS);
    let too_late = others[kept..]
        .iter()
        .find(confirmed)
        .is_some_and(|after| timestamp_ms - after.timestamp_ms > ECHO_SLACK_MS);
    if too_early || too_late {
        sorted_position(others, timestamp_ms)
    } else {
        kept
    }
}

pub(crate) fn list_change(old: &[String], new: &[String]) -> Option<(Range<usize>, usize)> {
    if old == new {
        return None;
    }
    let prefix = old.iter().zip(new).take_while(|(a, b)| a == b).count();
    let room = old.len().min(new.len()) - prefix;
    let suffix = old
        .iter()
        .rev()
        .zip(new.iter().rev())
        .take(room)
        .take_while(|(a, b)| a == b)
        .count();
    Some((prefix..old.len() - suffix, new.len() - suffix - prefix))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn message(id: &str, timestamp_ms: i64) -> Message {
        Message {
            id: id.into(),
            thread_id: "t".into(),
            timestamp_ms,
            ..Message::default()
        }
    }

    fn ids(values: &[&str]) -> Vec<String> {
        values.iter().map(|value| value.to_string()).collect()
    }

    fn listed(list: &[Message]) -> Vec<&str> {
        list.iter().map(|m| m.id.as_str()).collect()
    }

    fn with_text(id: &str, timestamp_ms: i64, text: &str) -> Message {
        Message {
            text: text.into(),
            ..message(id, timestamp_ms)
        }
    }

    fn echo(id: &str, timestamp_ms: i64, client_id: &str) -> Message {
        Message {
            client_id: Some(client_id.into()),
            is_outgoing: true,
            ..message(id, timestamp_ms)
        }
    }

    #[::core::prelude::v1::test]
    fn a_known_message_is_replaced_only_when_it_differs() {
        let existing = Message {
            client_id: Some("local-1".into()),
            ..with_text("a", 10, "avant")
        };
        assert!(replacement(&existing, with_text("a", 10, "avant")).is_none());
        let replaced = replacement(&existing, with_text("a", 10, "après")).unwrap();
        assert_eq!(replaced.text, "après");
        assert_eq!(replaced.client_id.as_deref(), Some("local-1"));
    }

    #[::core::prelude::v1::test]
    fn events_received_while_loading_are_replayed_in_order() {
        let mut list = vec![with_text("a", 10, "a"), with_text("b", 20, "b"), message("c", 30)];
        replay(
            &mut list,
            vec![
                Buffered::Received(with_text("e", 50, "e")),
                Buffered::Received(message("d", 40)),
                Buffered::Received(message("too old", 5)),
                Buffered::Updated(with_text("e", 50, "e2")),
                Buffered::Updated(with_text("b", 20, "b2")),
                Buffered::Updated(message("unknown", 25)),
                Buffered::Removed("c".into()),
            ],
            false,
        );
        assert_eq!(listed(&list), ["a", "b", "d", "e"]);
        assert_eq!(list[1].text, "b2");
        assert_eq!(list[3].text, "e2");
        replay(&mut list, vec![Buffered::Received(message("old", 5))], true);
        assert_eq!(listed(&list), ["old", "a", "b", "d", "e"]);
    }

    #[::core::prelude::v1::test]
    fn a_backfill_separates_changes_echoes_and_history() {
        let list = vec![
            with_text("a", 100, "a"),
            with_text("b", 200, "b"),
            echo("local-1", 300, "local-1"),
        ];
        let incoming = || {
            vec![
                message("newer", 250),
                message("older", 50),
                with_text("a", 100, "a"),
                with_text("b", 200, "b2"),
                echo("sent", 290, "local-1"),
                echo("other device", 270, "local-9"),
            ]
        };
        let spontaneous = sort_backfill(&list, incoming(), false);
        assert_eq!(listed(&spontaneous.changed), ["b"]);
        assert_eq!(listed(&spontaneous.echoes), ["sent"]);
        assert_eq!(listed(&spontaneous.newer), ["newer", "other device"]);
        assert!(spontaneous.older.is_empty());
        assert!(spontaneous.skipped);
        let requested = sort_backfill(&list, incoming(), true);
        assert_eq!(listed(&requested.older), ["older"]);
        assert!(!requested.skipped);
        let empty = sort_backfill(&[], incoming(), false);
        assert_eq!(empty.older.len(), 6);
        assert!(!empty.skipped);
    }

    #[::core::prelude::v1::test]
    fn an_event_never_replaces_the_fuller_answer_of_the_bridge() {
        let full = Message {
            sender_name: "Surnom".into(),
            ..with_text("a", 10, "a")
        };
        let mut list = vec![full.clone()];
        replay(
            &mut list,
            vec![
                Buffered::Received(with_text("a", 10, "a")),
                Buffered::Received(message("b", 20)),
                Buffered::Received(with_text("b", 20, "b")),
            ],
            true,
        );
        assert_eq!(listed(&list), ["a", "b"]);
        assert_eq!(list[0].sender_name, "Surnom");
        assert_eq!(list[1].text, "b");
        replay(&mut list, vec![Buffered::Updated(with_text("a", 10, "a2"))], true);
        assert_eq!(list[0].text, "a2");
    }

    #[::core::prelude::v1::test]
    fn a_caption_sharing_the_id_of_its_photo_is_shown_too() {
        let bubble = echo("local-1", 300, "local-1");
        let incoming = || vec![echo("photo", 290, "local-1"), echo("caption", 291, "local-1")];
        for list in [vec![bubble.clone()], vec![message("a", 100), bubble.clone()]] {
            let sorted = sort_backfill(&list, incoming(), false);
            assert_eq!(listed(&sorted.echoes), ["photo"]);
            assert_eq!(listed(&sorted.newer), ["caption"]);
        }
    }

    #[::core::prelude::v1::test]
    fn history_is_accepted_when_only_bubbles_are_shown() {
        let sorted = sort_backfill(&[echo("local-1", 300, "local-1")], vec![message("a", 100)], false);
        assert_eq!(listed(&sorted.older), ["a"]);
        assert!(!sorted.skipped);
    }

    #[::core::prelude::v1::test]
    fn a_message_of_the_oldest_instant_is_kept() {
        let sorted = sort_backfill(&[message("a", 100)], vec![message("b", 100)], false);
        assert_eq!(listed(&sorted.newer), ["b"]);
        assert!(!sorted.skipped);
    }

    #[::core::prelude::v1::test]
    fn an_unsent_bubble_is_not_the_newest_message() {
        let list = vec![message("a", 1_000), message("b", 3_000), message("local-1", 2_000)];
        assert_eq!(newest(&list).unwrap().id, "b");
        let list = vec![message("a", 1_000), message("b", 1_000), message("local-1", 2_000)];
        assert_eq!(newest(&list).unwrap().id, "local-1");
        assert_eq!(newest(&list[..2]).unwrap().id, "b");
        assert!(newest(&[]).is_none());
    }

    #[::core::prelude::v1::test]
    fn a_confirmed_bubble_leaves_the_pending_ones_below_it() {
        let mut list = vec![message("a", 1_000), message("local-1", 2_000), message("local-2", 3_000)];
        assert_eq!(place_echo(&mut list, 2, message("sent", 3_100)), 1);
        assert_eq!(listed(&list), ["a", "sent", "local-1"]);
        assert_eq!(place_echo(&mut list, 2, message("late", 2_200)), 2);
        assert_eq!(listed(&list), ["a", "sent", "late"]);
    }

    #[::core::prelude::v1::test]
    fn pending_bubbles_never_decide_where_a_message_goes() {
        let list = vec![
            message("a", 1_000),
            message("b", 3_000),
            message("local-1", 2_000),
            message("local-2", 9_000),
        ];
        assert_eq!(sorted_position(&list, 10_000), 2);
        assert_eq!(sorted_position(&list, 2_500), 1);
        assert_eq!(sorted_position(&list, 500), 0);
        assert_eq!(sorted_position(&list[2..], 500), 0);
        assert_eq!(sorted_position(&[], 500), 0);
    }

    #[::core::prelude::v1::test]
    fn an_echo_moves_only_beyond_one_second() {
        let others = vec![message("a", 1_000), message("b", 2_900)];
        assert_eq!(echo_position(&others, 2, 2_000), 2);
        assert_eq!(echo_position(&others, 2, 1_899), 1);
        assert_eq!(echo_position(&others, 1, 3_900), 1);
        assert_eq!(echo_position(&others, 1, 3_901), 2);
    }

    #[::core::prelude::v1::test]
    fn a_confirmed_message_goes_before_the_ones_still_pending() {
        let others = vec![message("a", 1_000), message("local-1", 5_000)];
        assert_eq!(echo_position(&others, 2, 6_000), 1);
        assert_eq!(echo_position(&others, 1, 6_000), 1);
    }

    #[::core::prelude::v1::test]
    fn every_mutation_moves_the_revision_forward() {
        let mut store = MessageStore::default();
        assert_eq!(store.revision("t"), 0);
        store.insert("t".into(), vec![message("a", 1)]);
        let inserted = store.revision("t");
        assert!(inserted > 0);
        assert!(store.get_mut("missing").is_none());
        assert_eq!(store.revision("missing"), 0);
        store.get_mut("t").unwrap().push(message("b", 2));
        let mutated = store.revision("t");
        assert!(mutated > inserted);
        store.touch("t");
        assert!(store.revision("t") > mutated);
        let before_clear = store.revision("t");
        store.clear();
        assert!(store.revision("t") > before_clear);
        assert!(store.get("t").is_none());
    }

    #[::core::prelude::v1::test]
    fn trimming_keeps_the_latest_messages_and_returns_the_rest() {
        let mut store = MessageStore::default();
        let list: Vec<Message> = (0..100).map(|i| message(&format!("m{i}"), i)).collect();
        store.insert("t".into(), list);
        let before = store.revision("t");
        let evicted = store.trim_to_latest("t", 80);
        assert_eq!(evicted.len(), 20);
        assert_eq!(evicted.first().unwrap().id, "m0");
        assert_eq!(evicted.last().unwrap().id, "m19");
        assert_eq!(store.get("t").unwrap().len(), 80);
        assert_eq!(store.get("t").unwrap()[0].id, "m20");
        assert!(store.revision("t") > before);
        let unchanged = store.revision("t");
        assert!(store.trim_to_latest("t", 80).is_empty());
        assert_eq!(store.revision("t"), unchanged);
    }

    #[::core::prelude::v1::test]
    fn only_long_threads_outside_the_kept_set_are_cold() {
        let mut store = MessageStore::default();
        let long = |prefix: &str| -> Vec<Message> {
            (0..81).map(|i| message(&format!("{prefix}{i}"), i)).collect()
        };
        store.insert("selected".into(), long("s"));
        store.insert("recent".into(), long("r"));
        store.insert("cold".into(), long("c"));
        store.insert("short".into(), vec![message("x", 1)]);
        let keep: HashSet<&str> = ["selected", "recent"].into_iter().collect();
        assert_eq!(store.cold_threads(&keep, 80), vec!["cold".to_string()]);
    }

    #[::core::prelude::v1::test]
    fn recent_threads_are_most_recent_first_and_bounded() {
        let mut recent = Vec::new();
        for id in ["a", "b", "c", "a"] {
            remember_recent(&mut recent, id, 3);
        }
        assert_eq!(recent, ids(&["a", "c", "b"]));
        remember_recent(&mut recent, "d", 3);
        assert_eq!(recent, ids(&["d", "a", "c"]));
    }

    #[::core::prelude::v1::test]
    fn list_changes_are_located_precisely() {
        assert_eq!(list_change(&ids(&["a", "b"]), &ids(&["a", "b"])), None);
        assert_eq!(
            list_change(&ids(&["a", "c"]), &ids(&["a", "b", "c"])),
            Some((1..1, 1))
        );
        assert_eq!(
            list_change(&ids(&["a", "b"]), &ids(&["a", "b", "c", "d"])),
            Some((2..2, 2))
        );
        assert_eq!(
            list_change(&ids(&["c", "d"]), &ids(&["a", "b", "c", "d"])),
            Some((0..0, 2))
        );
        assert_eq!(
            list_change(&ids(&["a", "b", "c"]), &ids(&["a", "c"])),
            Some((1..2, 0))
        );
        assert_eq!(
            list_change(&ids(&["a", "a"]), &ids(&["a", "a", "a"])),
            Some((2..2, 1))
        );
        assert_eq!(list_change(&ids(&["a"]), &ids(&["b"])), Some((0..1, 1)));
    }

    #[::core::prelude::v1::test]
    fn unsent_bubbles_come_back_in_order_without_the_echoed_ones() {
        let loaded = vec![echo("mid.1", 10, "local-10-1")];
        let waiting = ["local-20-11", "local-20-9", "local-10-1", "local-15-2"];
        assert_eq!(
            missing_bubbles(&loaded, waiting.into_iter()),
            [
                (15, "local-15-2".to_string()),
                (20, "local-20-9".to_string()),
                (20, "local-20-11".to_string()),
            ]
        );
    }
}
