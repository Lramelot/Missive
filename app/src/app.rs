use std::{
    collections::HashMap,
    path::PathBuf,
    time::{Duration, Instant},
};

use futures::StreamExt as _;
use gpui_kit::component::{
    input::{InputEvent, InputState, TextareaState},
    message_scroller::MessageScrollerState,
};
use gpui_kit::*;
use serde_json::json;

use crate::{
    bridge::{
        Bridge, BridgeError, BridgeEvent, BridgeExit, BridgeOptions, EXITED_EVENT, RestartPolicy,
    },
    desktop::Tray,
    model::{
        Attachment, BackfillEvent, ConnectionEvent, E2eeConnectionEvent, HistoryStatus, LoginResult, MediaItem, Message,
        MessageRemovedEvent, Participant, ReactionAddedEvent, PresenceEvent, ReadyEvent, SearchHit, Status, Thread, ThreadRemovedEvent, ThreadsEvent,
        TypingEvent, User,
    },
    notifications::{self, Notification},
    settings::Settings,
    updates::UpdateState,
};

mod compose;
mod export;
mod find;
mod library;
mod media;
mod mentions;
mod message_ops;
mod message_store;
mod notify_rules;
mod planner;
mod sync;
mod system;
mod thread_ops;
mod voice;


pub(crate) use media::{MediaQueue, thumb_key};
pub(crate) use message_ops::is_local;
use message_store::{Backfill, Buffered};
pub(crate) use message_store::{MessageStore, list_change};
pub(crate) use sync::E2eeNotice;

pub(crate) const TYPING_TTL: Duration = Duration::from_secs(6);
const LOADED_MESSAGES: usize = 80;

#[derive(Clone)]
pub(crate) enum Outgoing {
    Sending,
    Failed(SharedString),
}

#[derive(Clone)]
pub(crate) struct OutgoingRequest {
    pub(crate) thread_id: String,
    pub(crate) text: String,
    pub(crate) reply_to: Option<String>,
    pub(crate) files: Vec<PathBuf>,
    pub(crate) mentions: Vec<crate::model::Mention>,
    pub(crate) mark_read: bool,
}

pub(crate) use library::item_message;

#[derive(Default)]
pub(crate) struct Older {
    pub(crate) loading: bool,
    pub(crate) exhausted: bool,
    pub(crate) whole: bool,
}

pub(crate) struct Switcher {
    pub(crate) input: Entity<InputState>,
    pub(crate) selected: usize,
    _subscription: Subscription,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum GalleryTab {
    Media,
    Files,
    Links,
}

impl GalleryTab {
    pub(crate) fn kinds(self) -> &'static [&'static str] {
        match self {
            GalleryTab::Media => &["image", "video"],
            GalleryTab::Files => &["file", "audio"],
            GalleryTab::Links => &["link"],
        }
    }
}

pub(crate) struct Gallery {
    pub(crate) thread_id: String,
    pub(crate) tab: GalleryTab,
    pub(crate) items: Vec<MediaItem>,
    pub(crate) has_more: bool,
    pub(crate) loading: bool,
    pub(crate) error: Option<SharedString>,
    pub(crate) scroll: ScrollHandle,
    pub(crate) store_pass_done: bool,
}

pub(crate) struct Lightbox {
    pub(crate) items: Vec<(Message, Attachment)>,
    pub(crate) index: usize,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum Filter {
    All,
    Unread,
    Groups,
    Requests,
    Archived,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum History {
    Unknown,
    None,
    Available,
    Restored,
}

pub(crate) enum Screen {
    Starting,
    Login,
    Main,
    Fatal(SharedString),
    BridgeStopped(BridgeExit),
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum Link {
    Connecting,
    Online,
    Reconnecting,
    Error,
}

#[derive(Clone)]
pub(crate) enum Media {
    Loading,
    Ready(PathBuf),
    Failed,
}

pub(crate) enum GifFrames {
    Decoding,
    Ready(ImageSource),
    Failed,
}

pub struct MissiveApp {
    pub(crate) bridge: Option<Bridge>,
    pub(crate) screen: Screen,
    pub(crate) user: Option<User>,
    pub(crate) link: Link,
    pub(crate) link_detail: Option<SharedString>,
    pub(crate) threads: Vec<Thread>,
    pub(crate) selected: Option<String>,
    pub(crate) messages: MessageStore,
    pub(crate) recent_threads: Vec<String>,
    pub(crate) typing: HashMap<String, bool>,
    pub(crate) typing_seen: HashMap<String, Instant>,
    pub(crate) media: HashMap<String, Media>,
    pub(crate) scroller: Entity<MessageScrollerState>,
    pub(crate) composer: Entity<TextareaState>,
    pub(crate) search: Entity<InputState>,
    pub(crate) cookie_c_user: Entity<InputState>,
    pub(crate) cookie_xs: Entity<InputState>,
    pub(crate) cookie_datr: Entity<InputState>,
    pub(crate) login_error: Option<SharedString>,
    pub(crate) login_busy: bool,
    pub(crate) history: History,
    pub(crate) pin_input: Entity<InputState>,
    pub(crate) pin_open: bool,
    pub(crate) pin_busy: bool,
    pub(crate) pin_error: Option<SharedString>,
    pub(crate) window_active: bool,
    pub(crate) window_title: String,
    pub(crate) filter: Filter,
    pub(crate) info_open: bool,
    pub(crate) presence: HashMap<String, bool>,
    pub(crate) reply_to: Option<Message>,
    pub(crate) pending_files: Vec<PathBuf>,
    pub(crate) react_picker: Option<String>,
    pub(crate) older: HashMap<String, Older>,
    pub(crate) typing_sent: Option<(String, std::time::Instant)>,
    pub(crate) search_hits: Vec<SearchHit>,
    pub(crate) search_query: String,
    pub(crate) switcher: Option<Switcher>,
    pub(crate) gallery: Option<Gallery>,
    pub(crate) lightbox: Option<Lightbox>,
    pub(crate) sending: usize,
    pub(crate) settings: Settings,
    pub(crate) settings_open: bool,
    pub(crate) manual_login: bool,
    pub(crate) tray: Option<Tray>,
    pub(crate) instance: crate::desktop::Instance,
    pub(crate) drafts: HashMap<String, String>,
    pub(crate) thread_gen: HashMap<String, u64>,
    pub(crate) loading_threads: std::collections::HashSet<String>,
    pub(crate) buffered_live: HashMap<String, Vec<message_store::Buffered>>,
    pub(crate) sync: sync::Sync,
    pub(crate) pending_scroll: Option<(String, String)>,
    pub(crate) popout_active: HashMap<String, bool>,
    pub(crate) media_queue: std::cell::RefCell<MediaQueue>,
    pub(crate) gifs: HashMap<String, GifFrames>,
    pub(crate) gif_order: Vec<String>,
    pub(crate) gif_queue: std::cell::RefCell<Vec<(String, PathBuf)>>,
    pub(crate) gif_in_flight: usize,
    pub(crate) media_in_flight: usize,
    pub(crate) outgoing: HashMap<String, Outgoing>,
    pub(crate) outgoing_requests: HashMap<String, OutgoingRequest>,
    pub(crate) next_client_id: u64,
    pub(crate) started: std::time::Instant,
    pub(crate) prefetched: bool,
    pub(crate) mention_query: Option<String>,
    pub(crate) mention_selected: usize,
    pub(crate) pending_mentions: Vec<(String, String)>,
    pub(crate) swallow_enter_until: Option<std::time::Instant>,
    pub(crate) reaction_details: Option<String>,
    pub(crate) message_ops: message_ops::MessageOps,
    pub(crate) thread_ops: thread_ops::ThreadOps,
    pub(crate) voice: voice::Voice,
    pub(crate) toast: Option<(SharedString, std::time::Instant)>,
    pub(crate) planner: planner::Planner,
    pub(crate) exports: export::Exports,
    pub(crate) find: find::Find,
    pub(crate) drafts_saved: HashMap<String, String>,
    pub(crate) settings_dirty: bool,
    pub(crate) last_slow_tick: std::time::Instant,
    pub(crate) read_sent: HashMap<String, i64>,
    pub(crate) clicks: std::sync::mpsc::Sender<String>,
    pub(crate) update: Option<UpdateState>,
    pub(crate) last_update_check: Option<std::time::Instant>,
    pub(crate) bridge_restarts: RestartPolicy,
    _restart_task: Option<Task<()>>,
    _system_task: Option<Task<()>>,
    _search_task: Option<Task<()>>,
    _subscriptions: Vec<Subscription>,
    _event_task: Option<Task<()>>,
}

const DRAFTS_FILE: &str = "drafts.json";
const OUTGOING_MAX_AGE: Duration = Duration::from_secs(7 * 24 * 60 * 60);

static DRAFT_SAVES: crate::storage::SaveSlot = crate::storage::SaveSlot::new();

pub(crate) fn outgoing_dir() -> Option<PathBuf> {
    dirs::data_dir().map(|dir| outgoing_dir_in(&dir, crate::bridge::demo_requested()))
}

fn outgoing_dir_in(data_dir: &std::path::Path, demo: bool) -> PathBuf {
    data_dir
        .join("Missive")
        .join(if demo { "outgoing-demo" } else { "outgoing" })
}

pub(crate) fn media_key(message_id: &str, attachment_id: &str) -> String {
    format!("{message_id}/{attachment_id}")
}

impl MissiveApp {
    pub fn new(
        settings: Settings,
        instance: crate::desktop::Instance,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> Self {
        let (clicks, clicks_rx) = std::sync::mpsc::channel::<String>();
        let scroller = cx.new(|cx| MessageScrollerState::new(0, cx));
        let composer = cx.new(|cx| {
            TextareaState::new(window, cx)
                .auto_grow(1, 6)
                .submit_on_enter(true)
                .placeholder(t!("app.composer.placeholder"))
        });
        let search =
            cx.new(|cx| InputState::new(window, cx).placeholder(t!("app.search.placeholder")));
        let cookie_c_user = cx.new(|cx| InputState::new(window, cx).placeholder("c_user"));
        let cookie_xs = cx.new(|cx| InputState::new(window, cx).placeholder("xs"));
        let cookie_datr = cx.new(|cx| InputState::new(window, cx).placeholder("datr"));
        let pin_input = cx.new(|cx| {
            InputState::new(window, cx)
                .masked(true)
                .validate(|text, _| text.len() <= 6 && text.chars().all(|c| c.is_ascii_digit()))
                .placeholder(t!("app.pin.placeholder"))
        });

        let weak = cx.weak_entity();
        let subscriptions = vec![
            cx.on_app_quit(|this, cx| {
                this.persist_drafts_now(cx);
                this.flush_settings_now();
                this.rescue_unsent_texts(cx);
                this.stop_bridge();
                async {}
            }),
            cx.on_release(|this, _| this.stop_bridge()),
            cx.on_system_wake(move |cx| {
                let _ = weak.update(cx, |this, cx| this.wake(cx));
            }),
            cx.observe(&scroller, |this, _, cx| this.maybe_load_older(cx)),
            cx.observe_window_activation(window, |this, window, cx| {
                this.window_active = window.is_window_active();
                if this.window_active {
                    this.mark_read(cx);
                    if let Some(thread_id) = this.selected.clone() {
                        this.catch_up_thread(&thread_id, false, cx);
                    }
                }
                this.report_activity(cx);
            }),
            cx.subscribe_in(&pin_input, window, |this, _, event: &InputEvent, _, cx| {
                if let InputEvent::PressEnter { .. } = event {
                    this.restore_history(cx);
                }
            }),
            cx.subscribe_in(
                &composer,
                window,
                |this, _, event: &InputEvent, window, cx| match event {
                    InputEvent::PressEnter { shift: false, .. } => {
                        let swallow = this
                            .swallow_enter_until
                            .take()
                            .is_some_and(|until| std::time::Instant::now() <= until);
                        if !swallow {
                            this.send_current(window, cx);
                        }
                    }
                    InputEvent::Change => {
                        this.on_composer_changed(cx);
                        cx.notify();
                    }
                    _ => {}
                },
            ),
            cx.subscribe_in(&search, window, |this, _, event: &InputEvent, _, cx| {
                if let InputEvent::Change = event {
                    this.on_search_changed(cx);
                    cx.notify();
                }
            }),
        ];

        let drafts: HashMap<String, String> = crate::storage::load_json(DRAFTS_FILE);
        let mut app = Self {
            bridge: None,
            screen: Screen::Starting,
            user: None,
            link: Link::Connecting,
            link_detail: None,
            threads: Vec::new(),
            selected: None,
            messages: MessageStore::default(),
            recent_threads: Vec::new(),
            typing: HashMap::new(),
            typing_seen: HashMap::new(),
            media: HashMap::new(),
            scroller,
            composer,
            search,
            cookie_c_user,
            cookie_xs,
            cookie_datr,
            login_error: None,
            login_busy: false,
            history: History::Unknown,
            pin_input,
            pin_open: false,
            pin_busy: false,
            pin_error: None,
            window_active: window.is_window_active(),
            window_title: String::new(),
            filter: Filter::All,
            info_open: false,
            presence: HashMap::new(),
            reply_to: None,
            pending_files: Vec::new(),
            react_picker: None,
            older: HashMap::new(),
            typing_sent: None,
            search_hits: Vec::new(),
            search_query: String::new(),
            switcher: None,
            gallery: None,
            lightbox: None,
            sending: 0,
            tray: Tray::create(),
            instance,
            drafts: drafts.clone(),
            thread_gen: HashMap::new(),
            loading_threads: std::collections::HashSet::new(),
            buffered_live: HashMap::new(),
            sync: Default::default(),
            pending_scroll: None,
            popout_active: HashMap::new(),
            media_queue: std::cell::RefCell::new(MediaQueue::default()),
            gifs: HashMap::new(),
            gif_order: Vec::new(),
            gif_queue: std::cell::RefCell::new(Vec::new()),
            gif_in_flight: 0,
            media_in_flight: 0,
            outgoing: HashMap::new(),
            outgoing_requests: HashMap::new(),
            next_client_id: 0,
            started: std::time::Instant::now(),
            prefetched: false,
            mention_query: None,
            mention_selected: 0,
            pending_mentions: Vec::new(),
            swallow_enter_until: None,
            reaction_details: None,
            message_ops: Default::default(),
            thread_ops: Default::default(),
            voice: Default::default(),
            toast: None,
            planner: planner::Planner::load(),
            exports: Default::default(),
            find: Default::default(),
            drafts_saved: drafts,
            settings_dirty: false,
            last_slow_tick: std::time::Instant::now(),
            read_sent: HashMap::new(),
            settings,
            settings_open: false,
            manual_login: false,
            clicks,
            update: None,
            last_update_check: None,
            bridge_restarts: RestartPolicy::default(),
            _restart_task: None,
            _system_task: None,
            _search_task: None,
            _subscriptions: subscriptions,
            _event_task: None,
        };

        app.date_unread_marks();
        app.start_bridge(cx);
        app.start_system(clicks_rx, window, cx);
        app.prune_outgoing(cx);
        app
    }

    fn start_bridge(&mut self, cx: &mut Context<Self>) {
        if let Err(err) = self.spawn_bridge(cx) {
            self.screen = Screen::Fatal(format!("{err:#}").into());
        }
    }

    fn restart_bridge(&mut self, cx: &mut Context<Self>) {
        if let Err(err) = self.spawn_bridge(cx) {
            eprintln!("[app] bridge restart failed: {err:#}");
            self.on_bridge_exited(spawn_failure_exit(&err), cx);
        }
    }

    fn spawn_bridge(&mut self, cx: &mut Context<Self>) -> anyhow::Result<()> {
        let (bridge, mut events) = BridgeOptions::from_env().and_then(|options| Bridge::spawn(&options))?;
        self.bridge = Some(bridge);
        self._event_task = Some(cx.spawn(async move |this, cx| {
            while let Some(event) = events.next().await {
                if this
                    .update(cx, |this, cx| this.handle_event(event, cx))
                    .is_err()
                {
                    break;
                }
            }
        }));
        self.load_status(cx);
        Ok(())
    }

    fn stop_bridge(&mut self) {
        if let Some(bridge) = self.bridge.take() {
            bridge.shutdown();
        }
    }

    fn on_bridge_exited(&mut self, exit: BridgeExit, cx: &mut Context<Self>) {
        self.bridge = None;
        self.forget_e2ee_link();
        match self.bridge_restarts.next_delay(Instant::now()) {
            Some(delay) => {
                eprintln!("[app] bridge exited, restarting in {} s", delay.as_secs());
                self.link = Link::Reconnecting;
                self.link_detail = Some(t!("common.bridge.restarting").into());
                self._restart_task = Some(cx.spawn(async move |this, cx| {
                    cx.background_executor().timer(delay).await;
                    let _ = this.update(cx, |this, cx| {
                        this.restart_bridge(cx);
                        cx.notify();
                    });
                }));
            }
            None => {
                eprintln!("[app] bridge exited too often, automatic restart stopped");
                self._restart_task = None;
                self.link = Link::Error;
                self.screen = Screen::BridgeStopped(exit);
            }
        }
    }

    pub(crate) fn retry_bridge(&mut self, cx: &mut Context<Self>) {
        self.bridge_restarts.reset();
        self._restart_task = None;
        self.screen = Screen::Starting;
        self.link = Link::Connecting;
        self.link_detail = None;
        self.restart_bridge(cx);
        cx.notify();
    }

    pub(crate) fn bridge(&self) -> Option<Bridge> {
        self.bridge.clone()
    }

    pub(crate) fn show_toast(&mut self, text: impl Into<SharedString>, cx: &mut Context<Self>) {
        self.toast = Some((text.into(), std::time::Instant::now()));
        cx.notify();
    }

    pub(crate) fn set_error(&mut self, err: anyhow::Error) {
        self.toast = Some((error_text(&err).into(), std::time::Instant::now()));
    }

    fn load_status(&mut self, cx: &mut Context<Self>) {
        let Some(bridge) = self.bridge() else { return };
        cx.spawn(async move |this, cx| {
            let status = bridge.call::<Status>("status", json!({})).await;
            let _ = this.update(cx, |this, cx| {
                eprintln!(
                    "[app] bridge status after {} ms",
                    this.started.elapsed().as_millis()
                );
                match status {
                    Ok(status) if status.logged_in => {
                        this.user = status.user;
                        this.screen = Screen::Main;
                        this.connect(false, cx);
                        this.catch_up_displayed(cx);
                    }
                    Ok(_) => this.screen = Screen::Login,
                    Err(err) if bridge_stopped(&err) => {}
                    Err(err) => this.screen = Screen::Fatal(format!("{err:#}").into()),
                }
                cx.notify();
            });
        })
        .detach();
    }

    fn connect(&mut self, then_wake: bool, cx: &mut Context<Self>) {
        let Some(bridge) = self.bridge() else { return };
        self.link = Link::Connecting;
        cx.spawn(async move |this, cx| {
            let connected = bridge.request("connect", json!({})).await;
            let _ = this.update(cx, |this, cx| match connected {
                Ok(_) if then_wake => this.wake(cx),
                Ok(_) => {}
                Err(err) => {
                    this.link = Link::Error;
                    this.link_detail = Some(format!("{err:#}").into());
                    cx.notify();
                }
            });
        })
        .detach();
        self.load_threads(cx);
    }

    fn load_threads(&mut self, cx: &mut Context<Self>) {
        let Some(bridge) = self.bridge() else { return };
        let request = self.sync.requests.begin();
        cx.spawn(async move |this, cx| {
            let threads = bridge
                .call::<Vec<Thread>>("threads", json!({ "limit": 500 }))
                .await;
            let _ = this.update(cx, |this, cx| {
                match threads {
                    Ok(mut threads) => {
                        this.sync.requests.merge(request, &mut threads);
                        this.threads = threads;
                        this.sort_threads();
                        if !this.prefetched && !this.threads.is_empty() {
                            this.prefetched = true;
                            eprintln!(
                                "[app] threads shown after {} ms",
                                this.started.elapsed().as_millis()
                            );
                            let top: Vec<String> =
                                this.threads.iter().take(5).map(|t| t.id.clone()).collect();
                            for id in top {
                                this.prefetch(&id, cx);
                            }
                        }
                    }
                    Err(err) => this.set_error(err),
                }
                this.sync.requests.finish();
                cx.notify();
            });
        })
        .detach();
    }

    pub(crate) fn login(&mut self, cx: &mut Context<Self>) {
        let c_user = self.cookie_c_user.read(cx).value().trim().to_string();
        let xs = self.cookie_xs.read(cx).value().trim().to_string();
        let datr = self.cookie_datr.read(cx).value().trim().to_string();
        if c_user.is_empty() || xs.is_empty() || datr.is_empty() {
            self.login_error = Some(t!("app.login.cookies_required").into());
            cx.notify();
            return;
        }
        let cookies = HashMap::from([
            ("c_user".to_string(), c_user),
            ("xs".to_string(), xs),
            ("datr".to_string(), datr),
        ]);
        self.login_with_cookies(cookies, cx);
    }

    pub(crate) fn login_with_cookies(
        &mut self,
        cookies: HashMap<String, String>,
        cx: &mut Context<Self>,
    ) {
        let Some(bridge) = self.bridge() else { return };
        if self.login_busy {
            return;
        }
        self.login_busy = true;
        self.login_error = None;
        cx.notify();
        cx.spawn(async move |this, cx| {
            let result = bridge
                .call::<LoginResult>("login", json!({ "cookies": cookies }))
                .await;
            let _ = this.update(cx, |this, cx| {
                this.login_busy = false;
                match result {
                    Ok(result) => {
                        this.user = Some(result.user);
                        this.screen = Screen::Main;
                        this.connect(false, cx);
                    }
                    Err(err) => this.login_error = Some(format!("{err:#}").into()),
                }
                cx.notify();
            });
        })
        .detach();
    }

    fn handle_event(&mut self, event: BridgeEvent, cx: &mut Context<Self>) {
        if self.apply_event(event, cx) {
            cx.notify();
        }
    }

    fn apply_event(&mut self, event: BridgeEvent, cx: &mut Context<Self>) -> bool {
        let BridgeEvent { name, data } = event;
        match name.as_str() {
            EXITED_EVENT => {
                let exit = decode_event::<BridgeExit>(&name, data).unwrap_or_default();
                self.on_bridge_exited(exit, cx);
            }
            "connection" => {
                let Some(conn) = decode_event::<ConnectionEvent>(&name, data) else {
                    return false;
                };
                let was_online = self.link == Link::Online;
                self.on_connection(conn);
                if !was_online && self.link == Link::Online {
                    self.flush_offline_queue(cx);
                }
                if self.link == Link::Online {
                    self.catch_up_displayed(cx);
                }
            }
            "e2ee_connection" => {
                let Some(conn) = decode_event::<E2eeConnectionEvent>(&name, data) else {
                    return false;
                };
                self.on_e2ee_connection(conn, cx);
            }
            "ready" => {
                if let Some(ready) = decode_event::<ReadyEvent>(&name, data) {
                    self.user = Some(ready.user);
                }
                eprintln!(
                    "[app] ready after {} ms",
                    self.started.elapsed().as_millis()
                );
                self.link = Link::Online;
                self.link_detail = None;
                self.flush_offline_queue(cx);
                self.forget_failed_media();
                self.load_threads(cx);
                self.catch_up_displayed(cx);
                self.load_history_status(cx);
            }
            "threads" => {
                let Some(update) = decode_event::<ThreadsEvent>(&name, data) else {
                    return false;
                };
                {
                    let selected = self.selected.clone();
                    let mut receipts_changed = false;
                    for thread in update.threads {
                        if selected.as_deref() == Some(thread.id.as_str()) {
                            receipts_changed = self.selected_thread().is_none_or(|current| {
                                current.read_receipts.len() != thread.read_receipts.len()
                                    || current.read_receipts.iter().zip(&thread.read_receipts).any(
                                        |(a, b)| {
                                            a.user_id != b.user_id
                                                || a.read_ms != b.read_ms
                                                || a.delivered_ms != b.delivered_ms
                                        },
                                    )
                            });
                        }
                        if self.popout_active.contains_key(&thread.id) {
                            self.messages.touch(&thread.id);
                        }
                        self.sync.requests.record(&thread.id, Some(&thread));
                        self.upsert_thread(thread);
                    }
                    self.sort_threads();
                    if receipts_changed {
                        self.scroller.update(cx, |scroller, cx| scroller.remeasure(cx));
                    }
                }
            }
            "thread_removed" => {
                let Some(removed) = decode_event::<ThreadRemovedEvent>(&name, data) else {
                    return false;
                };
                self.sync.requests.record(&removed.thread_id, None);
                self.threads.retain(|thread| thread.id != removed.thread_id);
                self.messages.remove(&removed.thread_id);
                if self.selected.as_deref() == Some(removed.thread_id.as_str()) {
                    self.clear_selection(cx);
                }
            }
            "message" => {
                let Some(message) = decode_event::<Message>(&name, data) else {
                    return false;
                };
                self.on_message(message, cx);
            }
            "message_updated" => {
                let Some(message) = decode_event::<Message>(&name, data) else {
                    return false;
                };
                if self.loading_threads.contains(&message.thread_id) {
                    self.buffered_live
                        .entry(message.thread_id.clone())
                        .or_default()
                        .push(Buffered::Updated(message.clone()));
                }
                self.on_message_updated(message, cx);
            }
            "export_progress" | "save_media_progress" => {
                self.on_export_event(&name, data, cx);
            }
            "reaction_added" => {
                let Some(reaction) = decode_event::<ReactionAddedEvent>(&name, data) else {
                    return false;
                };
                self.notify_reaction(reaction, cx);
                return false;
            }
            "message_removed" => {
                let Some(removed) = decode_event::<MessageRemovedEvent>(&name, data) else {
                    return false;
                };
                if self.loading_threads.contains(&removed.thread_id) {
                    self.buffered_live
                        .entry(removed.thread_id.clone())
                        .or_default()
                        .push(Buffered::Removed(removed.message_id.clone()));
                }
                self.on_message_removed(&removed.thread_id, &removed.message_id, cx);
                return false;
            }
            "messages_backfilled" => {
                let Some(backfill) = decode_event::<BackfillEvent>(&name, data) else {
                    return false;
                };
                if backfill.missed {
                    self.collect_missed(&backfill.messages, cx);
                }
                self.on_backfill(backfill, false, cx);
            }
            "presence" => {
                let Some(presence) = decode_event::<PresenceEvent>(&name, data) else {
                    return false;
                };
                return self.presence.insert(presence.user_id, presence.online)
                    != Some(presence.online);
            }
            "typing" => {
                let Some(typing) = decode_event::<TypingEvent>(&name, data) else {
                    return false;
                };
                let me = self.user.as_ref().map(|user| user.id.as_str());
                if me == Some(typing.user_id.as_str()) {
                    return false;
                }
                return self.set_typing(typing.thread_id, typing.typing, Instant::now());
            }
            _ => return false,
        }
        true
    }

    fn set_typing(&mut self, thread_id: String, typing: bool, now: Instant) -> bool {
        if typing {
            self.typing_seen.insert(thread_id.clone(), now);
        } else {
            self.typing_seen.remove(&thread_id);
        }
        self.typing.insert(thread_id, typing) != Some(typing)
    }

    pub(crate) fn expire_typing(&mut self, now: Instant) -> bool {
        let expired = expired_typing(&self.typing_seen, now);
        for thread_id in &expired {
            self.typing_seen.remove(thread_id);
            self.typing.remove(thread_id);
        }
        !expired.is_empty()
    }

    fn on_connection(&mut self, conn: ConnectionEvent) {
        self.link = match conn.state.as_str() {
            "connecting" => Link::Connecting,
            "connected" => Link::Online,
            "disconnected" => Link::Reconnecting,
            _ => Link::Error,
        };
        if self.link == Link::Online {
            self.forget_failed_media();
        }
        self.link_detail = conn.detail.clone().map(Into::into);
        if conn.permanent {
            self.reset_account_state();
            self.screen = Screen::Login;
            self.login_error = Some(
                t!(
                    "app.login.session_rejected",
                    detail = conn.detail.unwrap_or_default()
                )
                .into(),
            );
        }
    }

    pub(crate) fn report_activity(&self, cx: &mut Context<Self>) {
        let active = self.window_active || self.popout_active.values().any(|active| *active);
        let Some(bridge) = self.bridge() else { return };
        cx.background_spawn(async move {
            let _ = bridge
                .request("set_active", json!({ "active": active }))
                .await;
        })
        .detach();
    }

    pub(crate) fn set_popout_active(
        &mut self,
        thread_id: &str,
        active: Option<bool>,
        cx: &mut Context<Self>,
    ) {
        match active {
            Some(active) => {
                self.popout_active.insert(thread_id.to_string(), active);
                if active {
                    self.auto_mark_read(thread_id, cx);
                    self.catch_up_thread(thread_id, false, cx);
                }
            }
            None => {
                self.popout_active.remove(thread_id);
            }
        }
        self.report_activity(cx);
    }

    pub(crate) fn forget_failed_media(&mut self) {
        self.media
            .retain(|_, state| !matches!(state, Media::Failed));
    }

    pub(crate) fn erase_local_account_data(&mut self) {
        self.drafts.clear();
        DRAFT_SAVES.save_json(DRAFT_SAVES.ticket(), DRAFTS_FILE, &self.drafts);
        self.drafts_saved.clear();
        for file in ["planner.json", "favorites.json"] {
            if let Some(path) = crate::storage::data_file(file) {
                let _ = std::fs::remove_file(path);
            }
        }
        self.planner = planner::Planner::default();
        self.settings.locally_unread.clear();
        self.settings.locally_unread_at.clear();
        self.settings.locally_archived.clear();
        self.settings.priority_threads.clear();
        for folder in &mut self.settings.folders {
            folder.thread_ids.clear();
        }
        self.mark_settings_dirty();
    }

    pub(crate) fn reset_account_state(&mut self) {
        self.user = None;
        self.threads.clear();
        self.messages.clear();
        self.selected = None;
        self.media.clear();
        self.typing.clear();
        self.typing_seen.clear();
        self.presence.clear();
        self.history = History::Unknown;
        self.gallery = None;
        self.lightbox = None;
        self.switcher = None;
        self.reply_to = None;
        self.pending_files.clear();
        self.react_picker = None;
        self.reaction_details = None;
        self.message_ops.reset();
        self.thread_ops.reset();
        self.voice.reset();
        self.older.clear();
        self.exports = Default::default();
        self.read_sent.clear();
        self.outgoing.clear();
        self.outgoing_requests.clear();
        self.find = find::Find::default();
        self.search_hits.clear();
        self.search_query.clear();
        self.buffered_live.clear();
        self.loading_threads.clear();
        self.sync = Default::default();
        self.pending_scroll = None;
        self.typing_sent = None;
        self.info_open = false;
        self.settings_open = false;
        self.popout_active.clear();
        for generation in self.thread_gen.values_mut() {
            *generation += 1;
        }
    }

    fn upsert_thread(&mut self, thread: Thread) {
        match self
            .threads
            .iter_mut()
            .find(|existing| existing.id == thread.id)
        {
            Some(existing) => *existing = thread,
            None => self.threads.push(thread),
        }
    }

    pub(crate) fn sort_threads(&mut self) {
        self.threads
            .sort_by_key(|thread| std::cmp::Reverse(thread.last_activity_ms));
    }

    fn notify_message(&mut self, message: &Message, is_selected: bool, cx: &mut Context<Self>) {
        if !self.settings.notifications
            || message.is_outgoing
            || self.is_thread_in_view(&message.thread_id, is_selected)
        {
            return;
        }
        let thread = self.threads.iter().find(|t| t.id == message.thread_id);
        if !self.should_notify(message, thread) {
            return;
        }
        self.show_notification(self.message_notification(message), cx);
        self.note_announced(message);
    }

    fn show_notification(&self, notification: Notification, cx: &mut Context<Self>) {
        let clicks = self.clicks.clone();
        cx.background_spawn(async move { notifications::show(notification, clicks) })
            .detach();
    }

    fn message_notification(&self, message: &Message) -> Notification {
        let thread = self.threads.iter().find(|t| t.id == message.thread_id);
        let (title, is_group) = match thread {
            Some(thread) => (thread.name.clone(), thread.is_group),
            None if !message.sender_name.is_empty() => (message.sender_name.clone(), false),
            None => (t!("app.notification.new_message").to_string(), false),
        };
        let text = if !self.settings.notification_preview {
            t!("app.notification.new_message").to_string()
        } else if message.text.is_empty() {
            describe_attachments(message)
        } else {
            message.text.clone()
        };
        let body = if is_group && !message.sender_name.is_empty() {
            t!(
                "app.notification.group_body",
                sender = message.sender_name,
                text = text
            )
            .to_string()
        } else {
            text
        };
        Notification {
            title,
            body,
            thread_id: message.thread_id.clone(),
        }
    }

    fn notify_reaction(&self, reaction: ReactionAddedEvent, cx: &mut Context<Self>) {
        let is_selected = self.selected.as_deref() == Some(reaction.thread_id.as_str());
        if !self.settings.notifications || self.is_thread_in_view(&reaction.thread_id, is_selected) {
            return;
        }
        let thread = self.threads.iter().find(|t| t.id == reaction.thread_id);
        let probe = Message {
            thread_id: reaction.thread_id.clone(),
            ..Message::default()
        };
        if !self.should_notify(&probe, thread) {
            return;
        }
        let actor = if reaction.actor_name.trim().is_empty() {
            t!("app.notification.someone").to_string()
        } else {
            reaction.actor_name.clone()
        };
        let title = match thread {
            Some(thread) if thread.is_group => thread.name.clone(),
            _ => actor.clone(),
        };
        let body = if !self.settings.notification_preview {
            t!("app.notification.new_reaction").to_string()
        } else {
            let preview = reaction.target_preview.trim();
            if preview.is_empty() {
                t!(
                    "app.notification.reacted",
                    actor = actor,
                    emoji = reaction.emoji
                )
                .to_string()
            } else {
                t!(
                    "app.notification.reacted_quote",
                    actor = actor,
                    emoji = reaction.emoji,
                    preview = preview
                )
                .to_string()
            }
        };
        let notification = Notification {
            title,
            body,
            thread_id: reaction.thread_id,
        };
        let clicks = self.clicks.clone();
        cx.background_spawn(async move { notifications::show(notification, clicks) })
            .detach();
    }

    pub(crate) fn is_thread_in_view(&self, thread_id: &str, is_selected: bool) -> bool {
        in_view(self.window_active, is_selected, self.is_popout_active(thread_id))
    }

    fn is_popout_active(&self, thread_id: &str) -> bool {
        self.popout_active.get(thread_id).copied().unwrap_or(false)
    }

    fn on_backfill(&mut self, backfill: BackfillEvent, latest: bool, cx: &mut Context<Self>) {
        let thread_id = backfill.thread_id;
        if self.loading_threads.contains(&thread_id) || !self.messages.contains_key(&thread_id) {
            for echo in &backfill.messages {
                self.confirm_echo(echo, cx);
            }
        }
        if self.loading_threads.contains(&thread_id) {
            self.buffered_live
                .entry(thread_id)
                .or_default()
                .extend(backfill.messages.into_iter().map(Buffered::Received));
            return;
        }
        let is_selected = self.selected.as_deref() == Some(thread_id.as_str());
        let Some(list) = self.messages.get(&thread_id) else {
            return;
        };
        let whole = latest || self.older.get(&thread_id).is_some_and(|older| older.whole);
        let Backfill {
            echoes,
            changed,
            mut older,
            newer,
            skipped,
        } = message_store::sort_backfill(list, backfill.messages, whole);
        for echo in echoes {
            self.confirm_echo(&echo, cx);
        }
        for message in changed {
            self.on_message_updated(message, cx);
        }
        if skipped && let Some(state) = self.older.get_mut(&thread_id) {
            state.exhausted = false;
        }
        if !newer.is_empty() {
            let newest = newer.last().cloned();
            for message in newer {
                self.insert_message_sorted(message, is_selected, cx);
            }
            let is_last = newest.as_ref().is_some_and(|newest| {
                self.messages
                    .get(&thread_id)
                    .and_then(|list| message_store::newest(list))
                    .is_some_and(|last| last.id == newest.id)
            });
            if let (true, Some(newest)) = (is_last, newest) {
                if let Some(thread) = self.threads.iter_mut().find(|t| t.id == thread_id) {
                    set_snippet(thread, &newest);
                    thread.last_activity_ms = thread.last_activity_ms.max(newest.timestamp_ms);
                }
                self.sort_threads();
            }
            if self.is_thread_in_view(&thread_id, is_selected) {
                self.auto_mark_read(&thread_id, cx);
            }
        }
        if older.is_empty() {
            return;
        }
        let Some(list) = self.messages.get_mut(&thread_id) else {
            return;
        };
        let count = older.len();
        older.append(list);
        *list = older;
        if is_selected {
            self.scroller.update(cx, |scroller, cx| {
                if scroller.item_count() == 0 {
                    scroller.reset(count, cx);
                    scroller.scroll_to_end(cx);
                } else {
                    scroller.prepend(count, cx);
                    scroller.remeasure_items(count..count + 1, cx);
                }
            });
        }
        if let Some(state) = self.older.get_mut(&thread_id) {
            state.exhausted = false;
        }
    }

    fn on_message(&mut self, message: Message, cx: &mut Context<Self>) {
        let is_selected = self.selected.as_deref() == Some(message.thread_id.as_str());
        let in_view = self.is_thread_in_view(&message.thread_id, is_selected);
        self.typing.remove(&message.thread_id);
        self.typing_seen.remove(&message.thread_id);
        self.notify_message(&message, is_selected, cx);
        let receipts = self.settings.send_read_receipts;

        if let Some(thread) = self.threads.iter_mut().find(|t| t.id == message.thread_id) {
            set_snippet(thread, &message);
            thread.last_activity_ms = thread.last_activity_ms.max(message.timestamp_ms);
            if !message.is_outgoing && (!in_view || !receipts) {
                thread.unread_count += 1;
            }
        }
        self.sort_threads();
        if message.is_outgoing {
            self.on_answered(&message.thread_id, message.timestamp_ms);
        }

        if self.confirm_echo(&message, cx) {
            return;
        }
        if self.loading_threads.contains(&message.thread_id) {
            self.buffered_live
                .entry(message.thread_id.clone())
                .or_default()
                .push(Buffered::Received(message));
            return;
        }
        let message_thread = message.thread_id.clone();
        if self.insert_message_sorted(message, is_selected, cx) && in_view {
            self.auto_mark_read(&message_thread, cx);
        }
    }

    fn insert_message_sorted(
        &mut self,
        message: Message,
        is_selected: bool,
        cx: &mut Context<Self>,
    ) -> bool {
        let Some(list) = self.messages.get_mut(&message.thread_id) else {
            return false;
        };
        if list.iter().any(|existing| existing.id == message.id) {
            return false;
        }
        let position = message_store::sorted_position(list, message.timestamp_ms);
        let appended = position == list.len();
        list.insert(position, message);
        if is_selected {
            self.scroller.update(cx, |scroller, cx| {
                if appended {
                    scroller.append(1, cx);
                    if position > 0 {
                        scroller.remeasure_items(position - 1..position, cx);
                    }
                } else {
                    scroller.splice(position..position, 1, cx);
                }
            });
        }
        true
    }

    fn load_history_status(&mut self, cx: &mut Context<Self>) {
        let Some(bridge) = self.bridge() else { return };
        cx.spawn(async move |this, cx| {
            let status = bridge
                .call::<HistoryStatus>("history_status", json!({}))
                .await;
            let _ = this.update(cx, |this, cx| {
                this.history = match status {
                    Ok(status) if status.restored => History::Restored,
                    Ok(status) if status.backup == "available" => History::Available,
                    Ok(status) if status.backup == "none" => History::None,
                    _ => History::Unknown,
                };
                cx.notify();
            });
        })
        .detach();
    }

    pub(crate) fn open_pin(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.pin_open = true;
        self.pin_error = None;
        self.pin_input
            .update(cx, |input, cx| input.focus(window, cx));
        cx.notify();
    }

    pub(crate) fn close_pin(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.pin_open = false;
        self.pin_input
            .update(cx, |input, cx| input.clean(window, cx));
        cx.notify();
    }

    pub(crate) fn restore_history(&mut self, cx: &mut Context<Self>) {
        if self.pin_busy {
            return;
        }
        let Some(bridge) = self.bridge() else { return };
        let pin = self.pin_input.read(cx).value().trim().to_string();
        if pin.len() != 6 || !pin.chars().all(|c| c.is_ascii_digit()) {
            self.pin_error = Some(t!("app.pin.six_digits").into());
            cx.notify();
            return;
        }
        self.pin_busy = true;
        self.pin_error = None;
        cx.notify();
        cx.spawn(async move |this, cx| {
            let result = bridge
                .request("restore_history", json!({ "pin": pin }))
                .await;
            let _ = this.update(cx, |this, cx| {
                this.pin_busy = false;
                match result {
                    Ok(_) => {
                        this.history = History::Restored;
                        this.pin_open = false;
                        this.messages.clear();
                        this.older.clear();
                        this.forget_failed_media();
                        for generation in this.thread_gen.values_mut() {
                            *generation += 1;
                        }
                        this.sync.failed.clear();
                        if this.selected.is_some() {
                            this.scroller
                                .update(cx, |scroller, cx| scroller.reset(0, cx));
                        }
                        this.catch_up_displayed(cx);
                        this.load_threads(cx);
                    }
                    Err(err) => this.pin_error = Some(pin_error_message(&err).into()),
                }
                cx.notify();
            });
        })
        .detach();
    }

    pub(crate) fn total_unread(&self) -> u32 {
        self.threads
            .iter()
            .filter(|thread| !self.thread_is_muted(thread) && !self.is_request_thread(thread))
            .map(|thread| match thread.unread_count {
                0 if self.has_unread(thread) => 1,
                count => count,
            })
            .sum()
    }

    fn on_message_updated(&mut self, message: Message, cx: &mut Context<Self>) {
        let is_selected = self.selected.as_deref() == Some(message.thread_id.as_str());
        let Some(list) = self.messages.get_mut(&message.thread_id) else {
            return;
        };
        if let Some(index) = list.iter().position(|existing| existing.id == message.id) {
            if let Some(snippet) = snippet_after_update(list, &message)
                && let Some(thread) = self.threads.iter_mut().find(|t| t.id == message.thread_id)
            {
                thread.snippet = snippet;
                thread.snippet_deleted = message.deleted;
            }
            let Some(message) = message_store::replacement(&list[index], message) else {
                return;
            };
            list[index] = message;
            if is_selected {
                self.scroller.update(cx, |scroller, cx| {
                    scroller.remeasure_items(index..index + 1, cx)
                });
            }
        }
    }

    pub(crate) fn on_message_removed(
        &mut self,
        thread_id: &str,
        message_id: &str,
        cx: &mut Context<Self>,
    ) {
        let is_selected = self.selected.as_deref() == Some(thread_id);
        let Some(list) = self.messages.get_mut(thread_id) else {
            return;
        };
        let Some(index) = list.iter().position(|m| m.id == message_id) else {
            return;
        };
        list.remove(index);
        if self.reply_to.as_ref().is_some_and(|m| m.id == message_id) {
            self.reply_to = None;
        }
        if is_selected {
            self.scroller
                .update(cx, |scroller, cx| scroller.splice(index..index + 1, 0, cx));
            self.remeasure_last_outgoing(thread_id, cx);
        }
        cx.notify();
    }

    pub(crate) fn select_thread(
        &mut self,
        thread_id: String,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.selected.as_deref() == Some(thread_id.as_str()) {
            self.catch_up_thread(&thread_id, true, cx);
            return;
        }
        self.close_planner_dialogs(cx);
        self.stop_typing(cx);
        self.cancel_edit(Some(window), cx);
        let draft = self.composer.read(cx).value().to_string();
        if let Some(previous) = self.selected.clone() {
            if draft.trim().is_empty() {
                self.drafts.remove(&previous);
            } else {
                self.drafts.insert(previous, draft);
            }
        }
        let next_draft = self.drafts.remove(&thread_id).unwrap_or_default();
        self.composer
            .update(cx, |input, cx| input.set_value(next_draft, window, cx));
        self.selected = Some(thread_id.clone());
        self.reply_to = None;
        self.pending_files.clear();
        self.react_picker = None;
        self.reaction_details = None;
        self.message_ops.on_thread_changed();
        self.thread_ops.on_thread_changed();
        self.voice.on_thread_changed();
        self.find.on_thread_changed();
        if self
            .gallery
            .as_ref()
            .is_some_and(|g| g.thread_id != thread_id)
        {
            self.gallery = None;
        }
        self.keep_thread_warm(&thread_id, cx);
        let cached = self.messages.get(&thread_id).map(Vec::len);
        self.scroller
            .update(cx, |scroller, cx| scroller.reset(cached.unwrap_or(0), cx));
        if cached.is_none() {
            self.sync.failed.remove(&thread_id);
            self.load_messages(thread_id, cx);
        } else {
            self.refresh_messages(thread_id, cx);
        }
        self.mark_read(cx);
        self.composer
            .update(cx, |input, cx| input.focus(window, cx));
        cx.notify();
    }

    pub(crate) fn generation(&self, thread_id: &str) -> u64 {
        self.thread_gen.get(thread_id).copied().unwrap_or(0)
    }

    pub(crate) fn load_messages(&mut self, thread_id: String, cx: &mut Context<Self>) {
        self.load_messages_inner(thread_id, true, cx);
    }

    pub(crate) fn is_loading_thread(&self, thread_id: &str) -> bool {
        self.loading_threads.contains(thread_id) && !self.messages.contains_key(thread_id)
    }

    pub(crate) fn prefetch(&mut self, thread_id: &str, cx: &mut Context<Self>) {
        if self.messages.contains_key(thread_id) || self.loading_threads.contains(thread_id) {
            return;
        }
        self.load_messages_inner(thread_id.to_string(), false, cx);
    }

    fn load_messages_inner(
        &mut self,
        thread_id: String,
        fetch_missing: bool,
        cx: &mut Context<Self>,
    ) {
        let Some(bridge) = self.bridge() else { return };
        if !self.loading_threads.insert(thread_id.clone()) {
            return;
        }
        let generation = {
            let entry = self.thread_gen.entry(thread_id.clone()).or_insert(0);
            *entry += 1;
            *entry
        };
        cx.spawn(async move |this, cx| {
            let result = bridge
                .call::<Vec<Message>>(
                    "messages",
                    json!({ "thread_id": thread_id, "limit": LOADED_MESSAGES, "fetch_missing": fetch_missing }),
                )
                .await;
            let _ = this.update(cx, |this, cx| {
                this.loading_threads.remove(&thread_id);
                let buffered = this.buffered_live.remove(&thread_id).unwrap_or_default();
                if this.generation(&thread_id) != generation {
                    this.reload_later(&thread_id, cx);
                    return;
                }
                let catch_up = !fetch_missing && result.is_ok();
                match result {
                    Ok(mut messages) => {
                        this.sync.failed.remove(&thread_id);
                        let whole = messages.len() < LOADED_MESSAGES;
                        this.older.entry(thread_id.clone()).or_default().whole = whole;
                        message_store::replay(&mut messages, buffered, whole);
                        this.restore_bubbles(&thread_id, &mut messages);
                        let count = messages.len();
                        let target = this
                            .pending_scroll
                            .as_ref()
                            .filter(|(thread, _)| *thread == thread_id)
                            .and_then(|(_, message_id)| {
                                messages.iter().position(|m| &m.id == message_id)
                            });
                        this.messages.insert(thread_id.clone(), messages);
                        if this.selected.as_deref() == Some(thread_id.as_str()) {
                            this.scroller.update(cx, |scroller, cx| {
                                scroller.reset(count, cx);
                                match target {
                                    Some(index) => {
                                        scroller.scroll_to_item(index, cx);
                                    }
                                    None => scroller.scroll_to_end(cx),
                                }
                            });
                            this.pending_scroll = None;
                            this.auto_mark_read(&thread_id, cx);
                            if catch_up {
                                this.refresh_messages(thread_id.clone(), cx);
                            }
                        }
                    }
                    Err(err) => {
                        if !this.reload_later(&thread_id, cx) {
                            this.set_error(err);
                        }
                    }
                }
                cx.notify();
            });
        })
        .detach();
    }

    fn refresh_messages(&mut self, thread_id: String, cx: &mut Context<Self>) {
        let Some(bridge) = self.bridge() else { return };
        self.note_refresh(&thread_id);
        let limit = self
            .messages
            .get(&thread_id)
            .map_or(1, |list| refresh_limit(list.len()));
        cx.spawn(async move |this, cx| {
            let result = bridge
                .call::<Vec<Message>>(
                    "messages",
                    json!({ "thread_id": thread_id, "limit": limit, "fetch_missing": true }),
                )
                .await;
            let _ = this.update(cx, |this, cx| match result {
                Ok(messages) if !messages.is_empty() => {
                    let backfill = BackfillEvent {
                        thread_id,
                        messages,
                        missed: false,
                    };
                    this.on_backfill(backfill, true, cx);
                    cx.notify();
                }
                Ok(_) => {}
                Err(err) => eprintln!("[app] refresh of thread messages failed: {err}"),
            });
        })
        .detach();
    }

    pub(crate) fn mark_read(&mut self, cx: &mut Context<Self>) {
        if let Some(thread_id) = self.selected.clone() {
            self.auto_mark_read(&thread_id, cx);
        }
    }

    pub(crate) fn auto_mark_read(&mut self, thread_id: &str, cx: &mut Context<Self>) {
        let is_selected = self.selected.as_deref() == Some(thread_id);
        if should_auto_read(
            self.settings.send_read_receipts,
            self.window_active,
            is_selected,
            self.is_popout_active(thread_id),
            self.is_kept_unread(thread_id),
        ) {
            self.mark_thread_read(thread_id, cx);
        }
    }

    pub(crate) fn persist_drafts(&mut self, cx: &App) {
        if let Some((ticket, drafts)) = self.changed_drafts(cx) {
            cx.background_spawn(async move {
                DRAFT_SAVES.save_json(ticket, DRAFTS_FILE, &drafts);
            })
            .detach();
        }
    }

    pub(crate) fn persist_drafts_now(&mut self, cx: &App) {
        if let Some((ticket, drafts)) = self.changed_drafts(cx) {
            DRAFT_SAVES.save_json(ticket, DRAFTS_FILE, &drafts);
        }
    }

    fn changed_drafts(&mut self, cx: &App) -> Option<(u64, HashMap<String, String>)> {
        if self.message_ops.editing.is_some() {
            return None;
        }
        let selected = self.selected.as_deref();
        let composer = self.composer.read(cx);
        let text = selected.map(|_| composer.value()).unwrap_or_default();
        if drafts_unchanged(&self.drafts_saved, &self.drafts, selected, &text) {
            return None;
        }
        let current = current_drafts(&self.drafts, selected, &text);
        self.drafts_saved = current.clone();
        Some((DRAFT_SAVES.ticket(), current))
    }

    pub(crate) fn mark_settings_dirty(&mut self) {
        self.settings_dirty = true;
    }

    pub(crate) fn flush_settings(&mut self, cx: &App) {
        if !std::mem::take(&mut self.settings_dirty) {
            return;
        }
        let settings = self.settings.clone();
        let ticket = Settings::save_ticket();
        cx.background_spawn(async move { settings.save_ticketed(ticket) })
            .detach();
    }

    pub(crate) fn flush_settings_now(&mut self) {
        if std::mem::take(&mut self.settings_dirty) {
            self.settings.save();
        }
    }

    fn prune_outgoing(&self, cx: &App) {
        let Some(dir) = outgoing_dir() else { return };
        cx.background_spawn(async move {
            let removed = crate::storage::remove_files_older_than(
                &dir,
                OUTGOING_MAX_AGE,
                std::time::SystemTime::now(),
            );
            if removed > 0 {
                eprintln!("[app] removed {removed} old outgoing files");
            }
        })
        .detach();
    }

    pub(crate) fn clear_outgoing(&self, cx: &App) {
        let Some(dir) = outgoing_dir() else { return };
        cx.background_spawn(async move {
            let _ = std::fs::remove_dir_all(dir);
        })
        .detach();
    }

    fn keep_thread_warm(&mut self, thread_id: &str, cx: &mut Context<Self>) {
        message_store::remember_recent(
            &mut self.recent_threads,
            thread_id,
            message_store::KEPT_RECENT_THREADS,
        );
        let cold = {
            let keep = kept_threads(
                &self.recent_threads,
                self.selected.as_deref(),
                self.popout_active.keys().map(String::as_str),
            );
            self.messages
                .cold_threads(&keep, message_store::COLD_THREAD_MESSAGES)
        };
        for thread_id in cold {
            self.trim_thread(&thread_id, cx);
        }
    }

    fn trim_thread(&mut self, thread_id: &str, cx: &mut Context<Self>) {
        let evicted = self
            .messages
            .trim_to_latest(thread_id, message_store::COLD_THREAD_MESSAGES);
        if evicted.is_empty() {
            return;
        }
        *self.thread_gen.entry(thread_id.to_string()).or_insert(0) += 1;
        self.older.remove(thread_id);
        for key in evicted_media_keys(&evicted) {
            self.media.remove(&key);
            if let Some(GifFrames::Ready(ImageSource::Render(image))) = self.gifs.remove(&key) {
                cx.drop_image(image, None);
            }
            self.gif_order.retain(|cached| *cached != key);
        }
    }

    pub(crate) fn mark_thread_read(&mut self, thread_id: &str, cx: &mut Context<Self>) {
        let thread_id = thread_id.to_string();
        if self
            .threads
            .iter()
            .any(|t| t.id == thread_id && self.is_request_thread(t))
        {
            return;
        }
        let Some(thread) = self.threads.iter_mut().find(|t| t.id == thread_id) else {
            return;
        };
        let activity = self
            .messages
            .get(&thread_id)
            .and_then(|list| list.iter().rev().find(|m| !m.is_outgoing))
            .map(|m| m.timestamp_ms)
            .unwrap_or(thread.last_activity_ms);
        let already_sent = self
            .read_sent
            .get(&thread_id)
            .is_some_and(|sent| *sent >= activity);
        if thread.unread_count == 0 && already_sent {
            return;
        }
        thread.unread_count = 0;
        let Some(bridge) = self.bridge() else { return };
        self.read_sent.insert(thread_id.clone(), activity);
        cx.spawn(async move |this, cx| {
            let marked = bridge
                .request("mark_read", json!({ "thread_id": thread_id }))
                .await;
            if let Err(err) = marked {
                eprintln!("[app] mark_read failed: {err}");
                let _ = this.update(cx, |this, _| {
                    forget_read(&mut this.read_sent, &thread_id, activity)
                });
            }
        })
        .detach();
    }

    pub(crate) fn thread_is_muted(&self, thread: &Thread) -> bool {
        if !thread.muted {
            return false;
        }
        match thread.muted_until_ms {
            None | Some(-1) => true,
            Some(until) => until > chrono::Utc::now().timestamp_millis(),
        }
    }

    pub(crate) fn clear_selection(&mut self, cx: &mut Context<Self>) {
        self.stop_typing(cx);
        self.cancel_voice_recording(cx);
        self.selected = None;
        self.reply_to = None;
        self.pending_files.clear();
        self.react_picker = None;
        self.reaction_details = None;
        self.message_ops.on_thread_changed();
        self.thread_ops.on_thread_changed();
        self.voice.on_thread_changed();
        self.scroller.update(cx, |scroller, cx| scroller.reset(0, cx));
        cx.notify();
    }

    pub(crate) fn selected_thread(&self) -> Option<&Thread> {
        let id = self.selected.as_deref()?;
        self.threads.iter().find(|thread| thread.id == id)
    }

    pub(crate) fn visible_threads(&self, cx: &App) -> Vec<usize> {
        let query = self.search.read(cx).value().trim().to_lowercase();
        self.threads
            .iter()
            .enumerate()
            .filter(|(_, thread)| self.thread_matches_filter(thread, self.filter))
            .filter(|(_, thread)| query.is_empty() || thread.name.to_lowercase().contains(&query))
            .map(|(index, _)| index)
            .collect()
    }

    pub(crate) fn set_filter(&mut self, filter: Filter, cx: &mut Context<Self>) {
        self.filter = filter;
        cx.notify();
    }

    pub(crate) fn toggle_info(&mut self, cx: &mut Context<Self>) {
        self.info_open = !self.info_open;
        cx.notify();
    }

    pub(crate) fn is_online(&self, thread: &Thread) -> bool {
        if thread.is_group {
            return false;
        }
        thread
            .peer_id
            .as_ref()
            .and_then(|peer| self.presence.get(peer))
            .copied()
            .or(thread.peer_online)
            .unwrap_or(false)
    }

    pub(crate) fn activity_label(&self, thread: &Thread) -> Option<String> {
        if thread.is_group {
            let me = self.user.as_ref().map(|user| user.id.as_str());
            let online = thread
                .participants
                .iter()
                .filter(|p| Some(p.user_id.as_str()) != me && self.participant_online(p))
                .count();
            return (online > 0).then(|| tn!("app.presence.people_online", online).to_string());
        }
        if self.is_online(thread) {
            return Some(t!("app.presence.online").to_string());
        }
        thread.peer_last_active_ms.map(last_active_label)
    }

    pub(crate) fn participant_online(&self, participant: &Participant) -> bool {
        self.presence
            .get(&participant.user_id)
            .copied()
            .or(participant.online)
            .unwrap_or(false)
    }

    pub(crate) fn participant_status(&self, participant: &Participant) -> Option<String> {
        if self.participant_online(participant) {
            return Some(t!("app.presence.online").to_string());
        }
        participant.last_active_ms.map(last_active_label)
    }
}

pub(crate) fn action_error(err: &anyhow::Error) -> String {
    match err.downcast_ref::<BridgeError>() {
        Some(bridge_error) if bridge_error.code == "unsupported" => {
            t!("app.error.unsupported_action").to_string()
        }
        Some(bridge_error) if bridge_error.code == "not_found" => {
            t!("app.error.not_found").to_string()
        }
        Some(bridge_error) if bridge_error.code == "edit_rejected" => {
            t!("message_ops.edit.rejected").to_string()
        }
        Some(bridge_error) if bridge_error.code == "timeout" => t!("app.error.timeout").to_string(),
        Some(bridge_error) if bridge_error.code == "bridge_stopped" => {
            t!("app.error.bridge_stopped").to_string()
        }
        Some(bridge_error) => bridge_error.message.clone(),
        None => format!("{err:#}"),
    }
}

pub(crate) fn bridge_stopped(err: &anyhow::Error) -> bool {
    err.downcast_ref::<BridgeError>()
        .is_some_and(|bridge_error| bridge_error.code == "bridge_stopped")
}

fn refresh_limit(loaded: usize) -> usize {
    loaded.max(1)
}

fn decode_event<T: serde::de::DeserializeOwned>(name: &str, data: serde_json::Value) -> Option<T> {
    match serde_json::from_value(data) {
        Ok(value) => Some(value),
        Err(err) => {
            eprintln!(
                "[app] ignored `{name}` event: undecodable ({:?} error)",
                err.classify()
            );
            None
        }
    }
}

fn current_drafts(
    drafts: &HashMap<String, String>,
    selected: Option<&str>,
    text: &str,
) -> HashMap<String, String> {
    let mut current = drafts.clone();
    if let Some(thread_id) = selected {
        if text.trim().is_empty() {
            current.remove(thread_id);
        } else {
            current.insert(thread_id.to_string(), text.to_string());
        }
    }
    current
}

fn drafts_unchanged(
    saved: &HashMap<String, String>,
    drafts: &HashMap<String, String>,
    selected: Option<&str>,
    text: &str,
) -> bool {
    let typed = selected.filter(|_| !text.trim().is_empty());
    let selected_in_drafts = selected.is_some_and(|id| drafts.contains_key(id));
    let expected = drafts.len() - usize::from(selected_in_drafts) + usize::from(typed.is_some());
    if saved.len() != expected {
        return false;
    }
    if let Some(thread_id) = selected {
        let wanted = typed.map(|_| text);
        if saved.get(thread_id).map(String::as_str) != wanted {
            return false;
        }
    }
    drafts
        .iter()
        .filter(|(id, _)| Some(id.as_str()) != selected)
        .all(|(id, draft)| saved.get(id) == Some(draft))
}

fn evicted_media_keys(messages: &[Message]) -> Vec<String> {
    messages
        .iter()
        .flat_map(|message| {
            message.attachments.iter().flat_map(move |attachment| {
                [
                    media_key(&message.id, &attachment.id),
                    thumb_key(&message.id, &attachment.id),
                ]
            })
        })
        .collect()
}

fn expired_typing(seen: &HashMap<String, Instant>, now: Instant) -> Vec<String> {
    seen.iter()
        .filter(|(_, at)| now.saturating_duration_since(**at) >= TYPING_TTL)
        .map(|(thread_id, _)| thread_id.clone())
        .collect()
}

fn pin_error_message(err: &anyhow::Error) -> String {
    let Some(bridge_error) = err.downcast_ref::<BridgeError>() else {
        return format!("{err:#}");
    };
    match bridge_error.code.as_str() {
        "bad_pin" => {
            let remaining = bridge_error
                .data
                .as_ref()
                .and_then(|data| data.get("attempts_remaining"))
                .and_then(|value| value.as_i64());
            match remaining {
                Some(n) => t!("app.pin.wrong_with_attempts", attempts = n).to_string(),
                None => t!("app.pin.wrong").to_string(),
            }
        }
        "pin_locked" => t!("app.pin.locked").to_string(),
        "unsupported" => t!("app.pin.no_backup").to_string(),
        _ => bridge_error.message.clone(),
    }
}

pub(crate) fn last_active_label(timestamp_ms: i64) -> String {
    let elapsed_min = (chrono::Utc::now().timestamp_millis() - timestamp_ms).max(0) / 60_000;
    match elapsed_min {
        0 => t!("app.presence.active_now").to_string(),
        1..=59 => t!("app.presence.active_minutes", minutes = elapsed_min).to_string(),
        60..=1439 => t!("app.presence.active_hours", hours = elapsed_min / 60).to_string(),
        1440..=2879 => t!("app.presence.active_yesterday").to_string(),
        _ => t!("app.presence.active_days", days = elapsed_min / 1440).to_string(),
    }
}

fn spawn_failure_exit(err: &anyhow::Error) -> BridgeExit {
    BridgeExit {
        code: None,
        stderr: vec![format!("{err:#}")],
    }
}

fn error_text(err: &anyhow::Error) -> String {
    if err.downcast_ref::<BridgeError>().is_none() {
        return format!("{err:#}");
    }
    let translated = action_error(err);
    let outer = err.to_string();
    if outer == err.root_cause().to_string() {
        translated
    } else {
        format!("{outer}: {translated}")
    }
}

fn in_view(window_active: bool, is_selected: bool, popout_active: bool) -> bool {
    (window_active && is_selected) || popout_active
}

fn should_auto_read(
    receipts: bool,
    window_active: bool,
    is_selected: bool,
    popout_active: bool,
    kept_unread: bool,
) -> bool {
    receipts && !kept_unread && in_view(window_active, is_selected, popout_active)
}

fn snippet_after_update(list: &[Message], updated: &Message) -> Option<String> {
    let newest = message_store::newest(list).filter(|newest| newest.id == updated.id)?;
    let changed = updated.deleted || updated.edited || preview(newest) != preview(updated);
    changed.then(|| preview(updated))
}

pub(crate) fn set_snippet(thread: &mut Thread, message: &Message) {
    thread.snippet = preview(message);
    thread.snippet_deleted = message.deleted;
}

fn forget_read(read_sent: &mut HashMap<String, i64>, thread_id: &str, activity: i64) {
    if read_sent.get(thread_id) == Some(&activity) {
        read_sent.remove(thread_id);
    }
}

fn kept_threads<'a>(
    recent: &'a [String],
    selected: Option<&'a str>,
    popouts: impl Iterator<Item = &'a str>,
) -> std::collections::HashSet<&'a str> {
    let mut keep: std::collections::HashSet<&str> = recent.iter().map(String::as_str).collect();
    keep.extend(selected);
    keep.extend(popouts);
    keep
}

pub(crate) fn preview(message: &Message) -> String {
    let body = if message.deleted {
        t!("message.removed").to_string()
    } else if message.text.is_empty() {
        describe_attachments(message)
    } else {
        message.text.clone()
    };
    if message.is_outgoing {
        t!("app.preview.outgoing", body = body).to_string()
    } else {
        body
    }
}

pub(crate) fn describe_attachments(message: &Message) -> String {
    match message.attachments.first().map(|a| a.kind.as_str()) {
        Some("image") => t!("app.attachment.photo").to_string(),
        Some("video") if message.attachments[0].gif => "GIF".into(),
        Some("video") => t!("app.attachment.video").to_string(),
        Some("audio") => t!("app.attachment.voice").to_string(),
        Some("sticker") => t!("app.attachment.sticker").to_string(),
        Some("link") => message.attachments[0]
            .title
            .clone()
            .unwrap_or_else(|| t!("app.attachment.link").to_string()),
        Some("file") => message.attachments[0]
            .file_name
            .clone()
            .unwrap_or_else(|| t!("app.attachment.file").to_string()),
        Some(_) => t!("app.attachment.other").to_string(),
        None => String::new(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[::core::prelude::v1::test]
    fn demo_mode_never_shares_the_real_outgoing_folder() {
        let base = std::path::Path::new("data");
        assert_ne!(outgoing_dir_in(base, true), outgoing_dir_in(base, false));
        assert_eq!(
            outgoing_dir_in(base, false),
            base.join("Missive").join("outgoing")
        );
    }

    #[::core::prelude::v1::test]
    fn deleted_message_preview_hides_the_kept_text() {
        let _guard = crate::i18n::scoped("fr");
        let deleted = Message {
            deleted: true,
            text: "secret".into(),
            ..Message::default()
        };
        assert_eq!(preview(&deleted), "Message retiré");
        let live = Message {
            text: "secret".into(),
            ..Message::default()
        };
        assert_eq!(preview(&live), "secret");
    }

    #[::core::prelude::v1::test]
    fn unsending_the_newest_message_hides_it_from_the_sidebar() {
        let _guard = crate::i18n::scoped("fr");
        let message = |id: &str, deleted: bool| Message {
            id: id.into(),
            text: "secret".into(),
            deleted,
            ..Message::default()
        };
        let list = vec![message("a", false), message("b", false)];
        assert_eq!(
            snippet_after_update(&list, &message("b", true)).as_deref(),
            Some("Message retiré")
        );
        assert_eq!(snippet_after_update(&list, &message("a", true)), None);
        assert_eq!(snippet_after_update(&list, &message("b", false)), None);
    }

    #[::core::prelude::v1::test]
    fn editing_the_newest_message_updates_the_sidebar() {
        let message = |id: &str, text: &str, edited: bool| Message {
            id: id.into(),
            text: text.into(),
            edited,
            ..Message::default()
        };
        let list = vec![message("a", "un", false), message("b", "deux", false)];
        let edited = message("b", "trois", true);
        assert_eq!(snippet_after_update(&list, &edited).as_deref(), Some("trois"));
        assert_eq!(
            snippet_after_update(std::slice::from_ref(&edited), &edited).as_deref(),
            Some("trois")
        );
        assert_eq!(
            snippet_after_update(&list, &message("b", "déchiffré", false)).as_deref(),
            Some("déchiffré")
        );
        assert_eq!(snippet_after_update(&list, &message("a", "trois", true)), None);
        assert_eq!(snippet_after_update(&[], &edited), None);
    }

    #[::core::prelude::v1::test]
    fn an_unsent_bubble_does_not_freeze_the_sidebar() {
        let message = |id: &str, text: &str, timestamp_ms: i64| Message {
            id: id.into(),
            text: text.into(),
            timestamp_ms,
            ..Message::default()
        };
        let edited = message("b", "trois", 20);
        let failed = vec![message("b", "deux", 20), message("local-1", "raté", 10)];
        assert_eq!(snippet_after_update(&failed, &edited).as_deref(), Some("trois"));
        let pending = vec![message("b", "deux", 20), message("local-1", "en route", 30)];
        assert_eq!(snippet_after_update(&pending, &edited), None);
    }

    #[::core::prelude::v1::test]
    fn a_thread_is_read_only_when_it_is_really_shown() {
        assert!(should_auto_read(true, true, true, false, false));
        assert!(should_auto_read(true, false, false, true, false));
        assert!(!should_auto_read(true, false, true, false, false));
        assert!(!should_auto_read(true, true, false, false, false));
        assert!(!should_auto_read(false, true, true, true, false));
        assert!(!should_auto_read(true, true, true, true, true));
    }

    #[::core::prelude::v1::test]
    fn a_new_snippet_drops_the_removed_label() {
        let mut thread: Thread = serde_json::from_value(json!({
            "id": "t", "name": "t", "last_activity_ms": 1, "snippet_deleted": true,
        }))
        .unwrap();
        let message = Message {
            text: "bonjour".into(),
            ..Message::default()
        };
        set_snippet(&mut thread, &message);
        assert_eq!(thread.snippet, "bonjour");
        assert!(!thread.snippet_deleted);
    }

    #[::core::prelude::v1::test]
    fn a_failed_read_mark_is_forgotten_unless_a_newer_one_was_sent() {
        let mut read_sent = HashMap::from([("t".to_string(), 10)]);
        forget_read(&mut read_sent, "t", 5);
        assert_eq!(read_sent.get("t"), Some(&10));
        forget_read(&mut read_sent, "t", 10);
        assert!(read_sent.is_empty());
    }

    #[::core::prelude::v1::test]
    fn threads_open_in_a_popout_are_never_trimmed() {
        let mut store = message_store::MessageStore::default();
        for id in ["popout", "selected", "recent", "cold"] {
            let list: Vec<Message> = (0..81)
                .map(|i| Message {
                    id: format!("{id}{i}"),
                    ..Message::default()
                })
                .collect();
            store.insert(id.into(), list);
        }
        let recent = vec!["recent".to_string()];
        let keep = kept_threads(&recent, Some("selected"), ["popout"].into_iter());
        assert_eq!(
            store.cold_threads(&keep, message_store::COLD_THREAD_MESSAGES),
            vec!["cold".to_string()]
        );
    }

    #[::core::prelude::v1::test]
    fn bridge_errors_in_toasts_are_translated() {
        let _guard = crate::i18n::scoped("fr");
        let timeout = || {
            anyhow::Error::new(BridgeError {
                code: "timeout".into(),
                message: "no answer to `threads` after 60 s".into(),
                data: None,
            })
        };
        let expected = t!("app.error.timeout").to_string();
        assert_eq!(error_text(&timeout()), expected);
        assert_eq!(
            error_text(&timeout().context("chargement")),
            format!("chargement: {expected}")
        );
        assert!(!error_text(&timeout()).contains("no answer"));
        assert_eq!(error_text(&anyhow::anyhow!("plain")), "plain");
    }

    #[::core::prelude::v1::test]
    fn a_failed_restart_counts_as_an_exit() {
        let exit = spawn_failure_exit(&anyhow::anyhow!("missive-bridge.exe locked"));
        assert_eq!(exit.code, None);
        assert_eq!(exit.stderr, vec!["missive-bridge.exe locked".to_string()]);
        let mut policy = RestartPolicy::default();
        let now = Instant::now();
        for _ in 0..crate::bridge::RESTART_DELAYS.len() {
            assert!(policy.next_delay(now).is_some());
        }
        assert!(policy.next_delay(now).is_none());
    }

    #[::core::prelude::v1::test]
    fn typing_expires_six_seconds_after_the_last_event() {
        let now = Instant::now();
        let seen = HashMap::from([
            ("old".to_string(), now),
            ("fresh".to_string(), now + Duration::from_secs(4)),
        ]);
        assert!(expired_typing(&seen, now + Duration::from_secs(5)).is_empty());
        assert_eq!(
            expired_typing(&seen, now + Duration::from_secs(6)),
            vec!["old".to_string()]
        );
        let mut both = expired_typing(&seen, now + Duration::from_secs(10));
        both.sort();
        assert_eq!(both, vec!["fresh".to_string(), "old".to_string()]);
    }

    fn drafts(entries: &[(&str, &str)]) -> HashMap<String, String> {
        entries
            .iter()
            .map(|(id, text)| (id.to_string(), text.to_string()))
            .collect()
    }

    #[::core::prelude::v1::test]
    fn drafts_are_only_written_when_they_changed() {
        let stored = drafts(&[("a", "hello")]);
        assert!(drafts_unchanged(&stored, &stored, None, ""));
        assert!(drafts_unchanged(&stored, &drafts(&[]), Some("a"), "hello"));
        assert!(!drafts_unchanged(&stored, &drafts(&[]), Some("a"), "hello!"));
        assert!(!drafts_unchanged(&stored, &drafts(&[]), Some("a"), "  "));
        assert!(drafts_unchanged(&stored, &stored, Some("b"), " "));
        assert!(!drafts_unchanged(&stored, &stored, Some("b"), "new"));
        assert!(!drafts_unchanged(&stored, &drafts(&[("a", "other")]), None, ""));
        assert!(!drafts_unchanged(&drafts(&[]), &stored, None, ""));
        assert_eq!(
            current_drafts(&drafts(&[]), Some("a"), "hello"),
            drafts(&[("a", "hello")])
        );
        assert_eq!(current_drafts(&stored, Some("a"), " "), drafts(&[]));
    }

    #[::core::prelude::v1::test]
    fn evicted_messages_release_their_media_entries() {
        let message = Message {
            id: "m1".into(),
            attachments: vec![Attachment {
                id: "a1".into(),
                ..Attachment::default()
            }],
            ..Message::default()
        };
        assert_eq!(
            evicted_media_keys(&[message, Message::default()]),
            vec![media_key("m1", "a1"), thumb_key("m1", "a1")]
        );
    }

    #[::core::prelude::v1::test]
    fn undecodable_events_are_ignored() {
        assert!(decode_event::<TypingEvent>("typing", json!({ "thread_id": 3 })).is_none());
        assert!(decode_event::<BridgeExit>(EXITED_EVENT, json!({ "code": 2, "stderr": ["x"] })).is_some());
    }

    #[::core::prelude::v1::test]
    fn stopped_bridge_errors_are_recognized() {
        let stopped = anyhow::Error::new(BridgeError {
            code: "bridge_stopped".into(),
            message: String::new(),
            data: None,
        });
        assert!(bridge_stopped(&stopped));
        assert!(!bridge_stopped(&anyhow::anyhow!("other")));
    }

    #[::core::prelude::v1::test]
    fn reopening_a_thread_repairs_a_hole_older_than_its_last_80_messages() {
        let row = |n: i64| Message {
            id: format!("m{n:03}"),
            thread_id: "t".into(),
            timestamp_ms: n,
            ..Message::default()
        };
        let stored: Vec<Message> = (0..150).map(row).collect();
        let latest = |limit: usize| stored[stored.len() - limit.min(stored.len())..].to_vec();
        let before = |before_ms: i64, limit: usize| {
            let older: Vec<Message> =
                stored.iter().filter(|m| m.timestamp_ms < before_ms).cloned().collect();
            older[older.len() - limit.min(older.len())..].to_vec()
        };
        for hole in ["m140", "m060"] {
            let mut list: Vec<Message> = (40..150).map(row).filter(|m| m.id != hole).collect();
            let found = message_store::sort_backfill(&list, latest(refresh_limit(list.len())), true);
            for message in found.newer {
                let position = message_store::sorted_position(&list, message.timestamp_ms);
                list.insert(position, message);
            }
            loop {
                let oldest = list[0].timestamp_ms;
                let page = before(library::older_page_before(oldest), library::OLDER_PAGE);
                let (mut older, reached_start) = library::older_page_additions(&list, page, oldest);
                older.append(&mut list);
                list = older;
                if reached_start {
                    break;
                }
            }
            assert!(list.is_sorted_by_key(|m| m.timestamp_ms));
            assert!(list.iter().any(|m| m.id == hole), "{hole} never comes back");
            assert_eq!(list.len(), stored.len());
        }
    }

    #[::core::prelude::v1::test]
    fn one_undecodable_message_does_not_drop_its_neighbours() {
        let data = json!({ "thread_id": "t", "messages": [
            { "id": "a", "thread_id": "t", "timestamp_ms": 1 },
            { "id": "b", "thread_id": "t", "timestamp_ms": 2, "attachments": [{ "kind": "image", "width": -1 }] },
            { "id": "c", "thread_id": "t", "timestamp_ms": 3 },
        ]});
        let backfill = decode_event::<BackfillEvent>("messages_backfilled", data);
        let ids: Vec<String> = backfill
            .map(|b| b.messages.into_iter().map(|m| m.id).collect())
            .unwrap_or_default();
        assert!(ids.contains(&"a".to_string()) && ids.contains(&"c".to_string()), "got {ids:?}");
    }
}
