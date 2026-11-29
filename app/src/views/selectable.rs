use std::cell::{Cell, RefCell};
use std::ops::Range;
use std::rc::Rc;

use gpui_kit::base::{
    TextSelection, TextSelectionHandle, TextSelectionRegistration, TextSelectionRun,
};
use gpui_kit::*;

pub(super) struct Link {
    pub(super) range: Range<usize>,
    pub(super) url: String,
}

#[derive(Default)]
struct CopySource {
    text: SharedString,
    links: Rc<Vec<Link>>,
    selected: Option<Range<usize>>,
}

impl CopySource {
    fn copy_text(&self) -> String {
        let Some(selected) = self.selected.clone() else {
            return String::new();
        };
        let mut out = String::new();
        let mut cursor = selected.start;
        for link in self.links.iter() {
            if link.range.end <= selected.start || link.range.start >= selected.end {
                continue;
            }
            if link.range.start > cursor {
                out.push_str(&self.text[cursor..link.range.start]);
            }
            out.push_str(&link.url);
            cursor = cursor.max(link.range.end);
        }
        if cursor < selected.end {
            out.push_str(&self.text[cursor..selected.end]);
        }
        out
    }
}

#[derive(Clone)]
pub(super) struct Shared {
    handle: TextSelectionHandle,
    source: Rc<RefCell<CopySource>>,
    pressed_link: Rc<Cell<Option<usize>>>,
}

struct Retained {
    shared: Shared,
    _refresh: Subscription,
}

pub(super) struct SelectableBody {
    id: ElementId,
    text: SharedString,
    styled: StyledText,
    links: Rc<Vec<Link>>,
    selection_color: Hsla,
}

impl SelectableBody {
    pub(super) fn new(
        id: impl Into<ElementId>,
        text: impl Into<SharedString>,
        highlights: Vec<(Range<usize>, HighlightStyle)>,
        links: Vec<Link>,
        selection_color: Hsla,
    ) -> Self {
        let text = text.into();
        Self {
            id: id.into(),
            styled: StyledText::new(text.clone()).with_highlights(highlights),
            text,
            links: Rc::new(links),
            selection_color,
        }
    }
}

pub(super) fn copy_selection(event: &KeyDownEvent, window: &mut Window, cx: &mut App) -> bool {
    let keystroke = &event.keystroke;
    let primary = if cfg!(target_os = "macos") {
        keystroke.modifiers.platform
    } else {
        keystroke.modifiers.control
    };
    if keystroke.key != "c"
        || !primary
        || keystroke.modifiers.alt
        || !TextSelection::has_selection(window, cx)
    {
        return false;
    }
    let text = TextSelection::selected_text(window, cx);
    if text.is_empty() {
        return false;
    }
    cx.write_to_clipboard(ClipboardItem::new_string(text));
    true
}

fn link_at(links: &[Link], layout: &TextLayout, position: Point<Pixels>) -> Option<usize> {
    let index = layout.index_for_position(position).ok()?;
    links.iter().position(|link| link.range.contains(&index))
}

fn selection_quads(
    start: Point<Pixels>,
    end: Point<Pixels>,
    bounds: Bounds<Pixels>,
    line_height: Pixels,
) -> Vec<Bounds<Pixels>> {
    if start.y == end.y {
        return vec![Bounds::from_corners(
            start,
            point(end.x, end.y + line_height),
        )];
    }
    let mut quads = vec![Bounds::from_corners(
        start,
        point(bounds.right(), start.y + line_height),
    )];
    if end.y > start.y + line_height {
        quads.push(Bounds::from_corners(
            point(bounds.left(), start.y + line_height),
            point(bounds.right(), end.y),
        ));
    }
    quads.push(Bounds::from_corners(
        point(bounds.left(), end.y),
        point(end.x, end.y + line_height),
    ));
    quads
}

impl IntoElement for SelectableBody {
    type Element = Self;

    fn into_element(self) -> Self::Element {
        self
    }
}

impl Element for SelectableBody {
    type RequestLayoutState = Shared;
    type PrepaintState = Hitbox;

    fn id(&self) -> Option<ElementId> {
        Some(self.id.clone())
    }

    fn source_location(&self) -> Option<&'static std::panic::Location<'static>> {
        None
    }

    fn request_layout(
        &mut self,
        global_id: Option<&GlobalElementId>,
        inspector_id: Option<&InspectorElementId>,
        window: &mut Window,
        cx: &mut App,
    ) -> (LayoutId, Self::RequestLayoutState) {
        let shared = window.with_element_state(
            global_id.expect("SelectableBody has an element id"),
            |retained: Option<Retained>, window| {
                let retained = retained.unwrap_or_else(|| {
                    let handle = TextSelectionHandle::new(self.text.to_string(), cx);
                    let source = Rc::new(RefCell::new(CopySource::default()));
                    let copy_source = source.clone();
                    handle.copy_with(move |_| copy_source.borrow().copy_text(), cx);
                    let refresh = handle.refresh_window_on_change(window, cx);
                    Retained {
                        shared: Shared {
                            handle,
                            source,
                            pressed_link: Rc::new(Cell::new(None)),
                        },
                        _refresh: refresh,
                    }
                });
                (retained.shared.clone(), retained)
            },
        );
        {
            let mut source = shared.source.borrow_mut();
            source.text = self.text.clone();
            source.links = self.links.clone();
        }
        let (layout_id, ()) = self
            .styled
            .request_layout(global_id, inspector_id, window, cx);
        (layout_id, shared)
    }

    fn prepaint(
        &mut self,
        global_id: Option<&GlobalElementId>,
        inspector_id: Option<&InspectorElementId>,
        bounds: Bounds<Pixels>,
        shared: &mut Self::RequestLayoutState,
        window: &mut Window,
        cx: &mut App,
    ) -> Self::PrepaintState {
        self.styled
            .prepaint(global_id, inspector_id, bounds, &mut (), window, cx);
        let hitbox = window.insert_hitbox(bounds, HitboxBehavior::Normal);
        let registration = TextSelectionRegistration::new(hitbox.clone(), bounds)
            .with_text_bounds(vec![bounds])
            .with_rendered_element(&shared.handle, window, cx);
        shared.handle.register(registration, window, cx);
        hitbox
    }

    fn paint(
        &mut self,
        global_id: Option<&GlobalElementId>,
        inspector_id: Option<&InspectorElementId>,
        bounds: Bounds<Pixels>,
        shared: &mut Self::RequestLayoutState,
        hitbox: &mut Self::PrepaintState,
        window: &mut Window,
        cx: &mut App,
    ) {
        let layout = self.styled.layout().clone();
        let projection = shared.handle.update_runs(
            &[TextSelectionRun::new(self.text.clone(), layout.clone(), bounds)],
            cx,
        );
        let selected = projection.ranges().iter().flatten().next().cloned();
        shared.source.borrow_mut().selected = selected.clone();
        if let Some(range) = selected
            && let (Some(start), Some(end)) = (
                layout.position_for_index(range.start),
                layout.position_for_index(range.end),
            )
        {
            for quad in selection_quads(start, end, layout.bounds(), layout.line_height()) {
                window.paint_quad(fill(quad, self.selection_color));
            }
        }
        self.styled
            .paint(global_id, inspector_id, bounds, &mut (), &mut (), window, cx);

        if self.links.is_empty() {
            return;
        }
        if hitbox.is_hovered(window)
            && link_at(&self.links, &layout, window.mouse_position()).is_some()
        {
            window.set_cursor_style(CursorStyle::PointingHand, hitbox);
        }
        let pressed = shared.pressed_link.clone();
        let links = self.links.clone();
        let down_layout = layout.clone();
        let down_hitbox = hitbox.clone();
        window.on_mouse_event(move |event: &MouseDownEvent, phase, window, _| {
            if phase == DispatchPhase::Bubble
                && event.button == MouseButton::Left
                && down_hitbox.is_hovered(window)
            {
                pressed.set(if event.click_count == 1 {
                    link_at(&links, &down_layout, event.position)
                } else {
                    None
                });
            }
        });
        let pressed = shared.pressed_link.clone();
        let links = self.links.clone();
        let up_hitbox = hitbox.clone();
        window.on_mouse_event(move |event: &MouseUpEvent, phase, window, cx| {
            if phase != DispatchPhase::Bubble || event.button != MouseButton::Left {
                return;
            }
            let Some(index) = pressed.take() else {
                return;
            };
            if up_hitbox.is_hovered(window)
                && link_at(&links, &layout, event.position) == Some(index)
                && !TextSelection::has_selection(window, cx)
            {
                crate::desktop::open_web(&links[index].url, cx);
            }
        });
    }
}

#[cfg(test)]
mod tests {
    use std::ops::Range;
    use std::rc::Rc;

    use gpui_kit::SharedString;

    use super::{CopySource, Link};

    fn source(text: &str, links: Vec<Link>, selected: Range<usize>) -> CopySource {
        CopySource {
            text: SharedString::from(text.to_string()),
            links: Rc::new(links),
            selected: Some(selected),
        }
    }

    #[test]
    fn copying_plain_text_returns_the_selected_slice() {
        let text = "bonjour à tous";
        let source = source(text, Vec::new(), "bonjour ".len()..text.len());
        assert_eq!(source.copy_text(), "à tous");
    }

    #[test]
    fn copying_a_shortened_link_restores_the_full_url() {
        let text = "voir site.fr/a… ici";
        let start = "voir ".len();
        let end = start + "site.fr/a…".len();
        let links = vec![Link {
            range: start..end,
            url: "https://www.site.fr/abcdef".into(),
        }];
        let copy = source(text, links, 0..text.len()).copy_text();
        assert_eq!(copy, "voir https://www.site.fr/abcdef ici");
    }

    #[test]
    fn a_partly_selected_link_copies_its_full_url() {
        let text = "voir site.fr/a… ici";
        let start = "voir ".len();
        let end = start + "site.fr/a…".len();
        let links = vec![Link {
            range: start..end,
            url: "https://site.fr/abc".into(),
        }];
        let copy = source(text, links, start + 2..start + 5).copy_text();
        assert_eq!(copy, "https://site.fr/abc");
    }

    #[test]
    fn nothing_selected_copies_nothing() {
        let mut source = source("abc", Vec::new(), 0..1);
        source.selected = None;
        assert_eq!(source.copy_text(), "");
    }
}
