// Launcher for the browser-login panel.
//
// The providers screen is a prebuilt React bundle with no extension point, so
// this script adds its controls from the outside. It stays out of React's tree
// and touches no existing node.
//
// Two placements, because the two screens need different things:
//
//   /providers/<id>  A "Browser login" button sits in the provider toolbar,
//                    directly beside "Add connection". That is where an
//                    operator looks when a card has no credential yet, so the
//                    action belongs there and not in a corner of the screen.
//   /providers       One floating action, because the catalogue lists every
//                    provider and no single card owns the action.
//
// Both open the same panel, which embeds /web-login?embed=1. The login UI keeps
// a single source of truth: the standalone page still works on its own, and the
// same markup renders inside the panel. Nothing navigates away.
(function () {
  "use strict";

  var BUTTON_ID = "lr-weblogin-launcher";
  var INLINE_ID = "lr-weblogin-inline";
  var OVERLAY_ID = "lr-weblogin-overlay";
  var TOAST_ID = "lr-weblogin-toast";
  var TARGET = "/providers";
  var PANEL_SRC = "/web-login?embed=1";
  var FONT = "Inter,-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif";

  // Providers that own a browser-login flow, filled from the router so the list
  // is never duplicated here. Until it arrives, no inline button is added: a
  // button that 400s is worse than no button.
  var supported = null;

  function isProvidersRoute() {
    var path = window.location.pathname || "/";
    return path === TARGET || path.indexOf(TARGET + "/") === 0;
  }

  // "/providers/grok-web" -> "grok-web"; the catalogue itself -> "".
  function detailProvider() {
    var match = (window.location.pathname || "").match(/^\/providers\/([^\/]+)\/?$/);
    if (!match) return "";
    try {
      return decodeURIComponent(match[1]).toLowerCase();
    } catch (e) {
      return match[1].toLowerCase();
    }
  }

  function isSupported(id) {
    if (!id || !supported) return false;
    return supported.indexOf(id) !== -1;
  }

  function loadSupported(after) {
    if (supported) return after();
    try {
      fetch("/v1/providers/web-login", { credentials: "same-origin" })
        .then(function (res) { return res.ok ? res.json() : null; })
        .then(function (body) {
          var rows = (body && body.data) || [];
          supported = rows.map(function (row) {
            return String(row.provider || "").toLowerCase();
          }).filter(Boolean);
          after();
        })
        .catch(function () {
          supported = [];
          after();
        });
    } catch (e) {
      supported = [];
      after();
    }
  }

  function buttonLook(padding, background, color, border) {
    return [
      "display:inline-flex",
      "align-items:center",
      "justify-content:center",
      "gap:6px",
      "height:36px",
      "padding:" + padding,
      "border-radius:8px",
      "border:1px solid " + border,
      "background:" + background,
      "color:" + color,
      "font:600 12px " + FONT,
      "white-space:nowrap",
      "cursor:pointer",
      "transition:background .15s,border-color .15s"
    ].join(";");
  }

  function buildInline(provider) {
    var btn = document.createElement("button");
    btn.id = INLINE_ID;
    btn.type = "button";
    btn.textContent = "Browser login";
    btn.title = "Open a Chromium window on the router host and sign in to " + provider;
    btn.style.cssText = buttonLook(
      "0 10px", "rgba(94,106,210,.14)", "#c7cbf5", "rgba(94,106,210,.42)"
    );
    btn.setAttribute("data-provider", provider);
    btn.addEventListener("mouseenter", function () {
      btn.style.background = "rgba(94,106,210,.24)";
      btn.style.borderColor = "rgba(94,106,210,.65)";
    });
    btn.addEventListener("mouseleave", function () {
      btn.style.background = "rgba(94,106,210,.14)";
      btn.style.borderColor = "rgba(94,106,210,.42)";
    });
    btn.addEventListener("click", function (event) {
      event.preventDefault();
      event.stopPropagation();
      open(provider);
    });
    return btn;
  }

  // The toolbar holding "Add connection" is the only one that carries shrink-0;
  // the second "Add connection" on the page is the empty-state card action.
  // The label's capitalisation is the bundle's business, so match loosely.
  function toolbarBar() {
    var candidates = document.querySelectorAll("button");
    var fallback = null;
    for (var i = 0; i < candidates.length; i++) {
      var el = candidates[i];
      if ((el.textContent || "").trim().toLowerCase() !== "add connection") continue;
      var bar = el.parentElement;
      if (!bar) continue;
      var cls = (bar.className || "").toString();
      if (cls.indexOf("shrink-0") !== -1) return { bar: bar, anchor: el };
      if (!fallback && cls.indexOf("items-center") !== -1) {
        fallback = { bar: bar, anchor: el };
      }
    }
    return fallback;
  }

  function injectInline(provider) {
    var existing = document.getElementById(INLINE_ID);
    if (existing) {
      if (existing.getAttribute("data-provider") === provider) return;
      existing.remove();
    }
    var found = toolbarBar();
    if (!found) return;
    found.bar.appendChild(buildInline(provider));
  }

  function removeInline() {
    var existing = document.getElementById(INLINE_ID);
    if (existing) existing.remove();
  }

  function buildFloating() {
    var btn = document.createElement("button");
    btn.id = BUTTON_ID;
    btn.type = "button";
    btn.title = "Sign in to a cookie-based provider through a real browser window";
    btn.textContent = "Browser login";
    btn.style.cssText = buttonLook(
      "8px 14px", "rgba(20,21,23,.92)", "#f7f8f8", "rgba(255,255,255,.12)"
    );
    btn.style.position = "fixed";
    btn.style.right = "20px";
    btn.style.bottom = "20px";
    btn.style.height = "auto";
    btn.style.zIndex = "60";
    btn.style.borderRadius = "999px";
    btn.style.boxShadow = "0 8px 24px rgba(0,0,0,.45)";
    btn.style.backdropFilter = "blur(8px)";
    btn.addEventListener("mouseenter", function () {
      btn.style.borderColor = "rgba(94,106,210,.7)";
      btn.style.transform = "translateY(-1px)";
    });
    btn.addEventListener("mouseleave", function () {
      btn.style.borderColor = "rgba(255,255,255,.12)";
      btn.style.transform = "none";
    });
    btn.addEventListener("click", function () { open(""); });
    return btn;
  }

  function removeFloating() {
    var existing = document.getElementById(BUTTON_ID);
    if (existing) existing.remove();
  }

  function open(provider) {
    if (document.getElementById(OVERLAY_ID)) return;

    var src = PANEL_SRC;
    if (provider) {
      src += "&provider=" + encodeURIComponent(provider) + "&autostart=1";
    }

    var overlay = document.createElement("div");
    overlay.id = OVERLAY_ID;
    overlay.setAttribute("role", "dialog");
    overlay.setAttribute("aria-modal", "true");
    overlay.setAttribute("aria-label", "Browser login");
    overlay.style.cssText = [
      "position:fixed",
      "inset:0",
      "z-index:80",
      "display:flex",
      "justify-content:flex-end",
      "background:rgba(4,5,6,.6)",
      "backdrop-filter:blur(3px)",
      "font-family:" + FONT
    ].join(";");

    var panel = document.createElement("div");
    panel.style.cssText = [
      "position:relative",
      "display:flex",
      "flex-direction:column",
      "width:min(560px,100vw)",
      "height:100%",
      "background:#08090a",
      "border-left:1px solid rgba(255,255,255,.09)",
      "box-shadow:-24px 0 60px rgba(0,0,0,.6)",
      "animation:lr-weblogin-in .18s ease-out"
    ].join(";");

    var head = document.createElement("div");
    head.style.cssText = [
      "display:flex",
      "align-items:flex-start",
      "justify-content:space-between",
      "gap:14px",
      "padding:16px 18px 14px",
      "border-bottom:1px solid rgba(255,255,255,.07)"
    ].join(";");

    var titles = document.createElement("div");
    var eyebrow = document.createElement("p");
    eyebrow.textContent = "PROVIDERS";
    eyebrow.style.cssText = "margin:0;font:600 10px " + FONT + ";letter-spacing:.16em;color:#8a8f98;opacity:.8";
    var title = document.createElement("h2");
    title.textContent = "Browser login";
    title.style.cssText = "margin:4px 0 0;font:700 15px " + FONT + ";letter-spacing:-.01em;color:#f7f8f8";
    var sub = document.createElement("p");
    sub.textContent = "The sign-in window opens on the router host, not in this tab.";
    sub.style.cssText = "margin:4px 0 0;font:400 11.5px " + FONT + ";color:#8a8f98;line-height:1.5";
    titles.appendChild(eyebrow);
    titles.appendChild(title);
    titles.appendChild(sub);

    var close = document.createElement("button");
    close.type = "button";
    close.setAttribute("aria-label", "Close");
    close.innerHTML = "&times;";
    close.style.cssText = [
      "flex-shrink:0",
      "width:28px",
      "height:28px",
      "display:grid",
      "place-items:center",
      "border-radius:8px",
      "border:1px solid rgba(255,255,255,.1)",
      "background:transparent",
      "color:#8a8f98",
      "font:400 17px/1 " + FONT,
      "cursor:pointer"
    ].join(";");
    close.addEventListener("mouseenter", function () { close.style.color = "#f7f8f8"; });
    close.addEventListener("mouseleave", function () { close.style.color = "#8a8f98"; });
    close.addEventListener("click", dismiss);

    head.appendChild(titles);
    head.appendChild(close);

    var frame = document.createElement("iframe");
    frame.src = src;
    frame.title = "Browser login";
    frame.style.cssText = "flex:1;width:100%;border:0;background:#08090a";

    panel.appendChild(head);
    panel.appendChild(frame);
    overlay.appendChild(panel);

    overlay.addEventListener("click", function (event) {
      if (event.target === overlay) dismiss();
    });

    document.body.appendChild(overlay);
    close.focus();
  }

  function dismiss() {
    var overlay = document.getElementById(OVERLAY_ID);
    if (overlay) overlay.remove();
  }

  function toast(text) {
    var old = document.getElementById(TOAST_ID);
    if (old) old.remove();

    var box = document.createElement("div");
    box.id = TOAST_ID;
    box.style.cssText = [
      "position:fixed",
      "left:50%",
      "bottom:76px",
      "z-index:90",
      "transform:translateX(-50%)",
      "display:flex",
      "align-items:center",
      "gap:12px",
      "padding:10px 14px",
      "border-radius:10px",
      "border:1px solid rgba(16,185,129,.35)",
      "background:rgba(16,185,129,.1)",
      "color:#a7f3d0",
      "font:500 12px " + FONT,
      "box-shadow:0 10px 30px rgba(0,0,0,.5)"
    ].join(";");

    var label = document.createElement("span");
    label.textContent = text;

    var reload = document.createElement("button");
    reload.type = "button";
    reload.textContent = "Reload providers";
    reload.style.cssText = [
      "border:1px solid rgba(16,185,129,.45)",
      "background:transparent",
      "color:#a7f3d0",
      "font:600 11.5px " + FONT,
      "padding:5px 10px",
      "border-radius:7px",
      "cursor:pointer"
    ].join(";");
    reload.addEventListener("click", function () { window.location.reload(); });

    var close = document.createElement("button");
    close.type = "button";
    close.setAttribute("aria-label", "Dismiss");
    close.innerHTML = "&times;";
    close.style.cssText = "border:0;background:transparent;color:inherit;font:400 15px/1 " + FONT + ";cursor:pointer;opacity:.7";
    close.addEventListener("click", function () { box.remove(); });

    box.appendChild(label);
    box.appendChild(reload);
    box.appendChild(close);
    document.body.appendChild(box);
  }

  // The embedded page reports the outcome so the panel can close and the user
  // is told the providers list needs a reload to show the new connection.
  window.addEventListener("message", function (event) {
    if (event.origin !== window.location.origin) return;
    var data = event.data;
    if (!data || data.type !== "lr-weblogin") return;

    if (data.state === "done") {
      dismiss();
      toast((data.provider || "Session") + " session stored");
      return;
    }
    if (data.state === "error") {
      dismiss();
      toast((data.provider || "Login") + " failed — see the provider card");
    }
  });

  document.addEventListener("keydown", function (event) {
    if (event.key === "Escape") dismiss();
  });

  function sync() {
    try {
      if (!isProvidersRoute()) {
        removeFloating();
        removeInline();
        dismiss();
        return;
      }
      var provider = detailProvider();
      if (isSupported(provider)) {
        removeFloating();
        injectInline(provider);
        return;
      }
      removeInline();
      if (!document.getElementById(BUTTON_ID) && document.body) {
        document.body.appendChild(buildFloating());
      }
    } catch (e) {
      /* the launcher is a convenience; never break the dashboard for it */
    }
  }

  function style() {
    if (document.getElementById("lr-weblogin-style")) return;
    var s = document.createElement("style");
    s.id = "lr-weblogin-style";
    s.textContent = "@keyframes lr-weblogin-in{from{transform:translateX(24px);opacity:.4}to{transform:none;opacity:1}}";
    document.head.appendChild(s);
  }

  // The dashboard is a single-page app: the route changes without a reload, and
  // React re-renders the toolbar after almost every action. A mutation observer
  // puts the inline button back when React replaces the nodes around it.
  function watch() {
    style();
    loadSupported(sync);
    window.addEventListener("popstate", sync);

    var pending = null;
    function schedule() {
      if (pending) return;
      pending = setTimeout(function () {
        pending = null;
        sync();
      }, 120);
    }

    try {
      var observer = new MutationObserver(schedule);
      observer.observe(document.body, { childList: true, subtree: true });
    } catch (e) {
      /* older engines fall back to the route poll below */
    }

    var lastPath = window.location.pathname;
    setInterval(function () {
      if (window.location.pathname !== lastPath) {
        lastPath = window.location.pathname;
        sync();
      }
    }, 500);
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", watch);
  } else {
    watch();
  }
})();
