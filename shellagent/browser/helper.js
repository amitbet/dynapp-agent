// Runs in every frame, in an isolated world the page cannot see. A headless
// browser draws no native cursor and no <select> popup, so this reports them
// and the app draws its own.
(() => {
  if (globalThis.dynappHelper) return;
  const report = (message) => { try { dynappReport(JSON.stringify(message)); } catch {} };
  const TEXT_TYPES = new Set(["text", "search", "url", "tel", "email", "password", "number", ""]);
  const editable = (node) => {
    if (!node) return false;
    if (node.isContentEditable || node.localName === "textarea") return true;
    return node.localName === "input" && TEXT_TYPES.has((node.getAttribute("type") || "").toLowerCase());
  };
  const target = (event) => event.composedPath?.()[0] ?? event.target;

  if (window === top) {
    let title = null;
    const check = () => {
      if (document.title !== title) report({ kind: "title", title: (title = document.title).slice(0, 500) });
    };
    const watch = () => {
      check();
      if (document.head) new MutationObserver(check).observe(document.head, { childList: true, subtree: true, characterData: true });
    };
    if (document.readyState === "loading") addEventListener("DOMContentLoaded", watch, { once: true });
    else watch();
    addEventListener("pageshow", (event) => { if (event.persisted) { title = null; check(); } });
  }

  let cursor = "";
  const overText = (node, x, y) => {
    const range = document.caretRangeFromPoint?.(x, y);
    if (range?.startContainer?.nodeType !== 3 || !node.contains(range.startContainer)) return false;
    range.selectNodeContents(range.startContainer);
    return [...range.getClientRects()].some((r) => x >= r.left && x <= r.right && y >= r.top && y <= r.bottom);
  };
  let lastCheck = 0;
  addEventListener("mousemove", (event) => {
    if (event.timeStamp - lastCheck < 40) return;
    lastCheck = event.timeStamp;
    const node = target(event);
    if (!(node instanceof Element)) return;
    let next = getComputedStyle(node).cursor;
    if (next === "auto") next = editable(node) || overText(node, event.clientX, event.clientY) ? "text" : "default";
    next = next.split(",").pop().trim();
    if (next !== cursor) report({ kind: "cursor", cursor: cursor = next });
  }, { capture: true, passive: true });

  const focusChanged = () => {
    let node = document.activeElement;
    while (node?.shadowRoot?.activeElement) node = node.shadowRoot.activeElement;
    if (node?.localName === "iframe") return;
    report({ kind: "focus", editable: editable(node), inputMode: node?.inputMode || node?.type || "" });
  };
  addEventListener("focusin", focusChanged, true);
  addEventListener("focusout", () => setTimeout(focusChanged), true);

  // Where an element sits in the tab, or null inside a cross-origin frame,
  // which cannot see its own position.
  const place = (node) => {
    let { left, top, bottom } = node.getBoundingClientRect();
    try {
      for (let view = window; view !== view.top; view = view.parent) {
        const frame = view.frameElement;
        if (!frame) return null;
        const outer = frame.getBoundingClientRect();
        left += outer.left + frame.clientLeft;
        const down = outer.top + frame.clientTop;
        top += down;
        bottom += down;
      }
    } catch { return null; }
    return { left, top, bottom };
  };

  let menu = null;
  const openMenu = (select) => {
    menu = select;
    select.focus();
    const options = [...select.options].slice(0, 2000).map((option) => ({
      label: (option.label || option.text).slice(0, 300),
      disabled: option.disabled || option.parentElement?.disabled === true,
      group: option.parentElement?.localName === "optgroup" ? option.parentElement.label.slice(0, 300) : "",
      hidden: option.hidden,
    }));
    report({ kind: "select", options, selected: select.selectedIndex, place: place(select) });
  };
  const dropdown = (node) => node?.closest?.("select") && !node.closest("select").multiple && node.closest("select").size <= 1 && !node.closest("select").disabled
    ? node.closest("select") : null;
  addEventListener("mousedown", (event) => {
    const select = event.button === 0 && dropdown(target(event));
    if (!select) return;
    event.preventDefault();
    openMenu(select);
  }, true);
  addEventListener("keydown", (event) => {
    const select = dropdown(target(event));
    if (!select || ![" ", "ArrowUp", "ArrowDown", "F4"].includes(event.key)) return;
    event.preventDefault();
    openMenu(select);
  }, true);

  const selection = () => {
    let node = document.activeElement;
    while (node?.shadowRoot?.activeElement) node = node.shadowRoot.activeElement;
    if (node?.localName === "iframe") {
      try { return node.contentWindow.dynappHelper?.selection() ?? ""; } catch { return ""; }
    }
    if (node?.localName === "input" && node.type === "password") return "";
    if (node?.localName === "textarea" || node?.localName === "input") {
      try { return node.value.slice(node.selectionStart, node.selectionEnd); } catch { return ""; }
    }
    return String(getSelection() ?? "");
  };
  globalThis.dynappHelper = {
    selection,
    pick(index) {
      const select = menu;
      menu = null;
      if (!select?.isConnected || !select.options[index] || select.options[index].disabled || select.selectedIndex === index) return;
      select.selectedIndex = index;
      select.dispatchEvent(new Event("input", { bubbles: true, composed: true }));
      select.dispatchEvent(new Event("change", { bubbles: true }));
    },
  };
  if (document.activeElement && editable(document.activeElement)) focusChanged();
})();
