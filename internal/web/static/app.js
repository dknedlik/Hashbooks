(() => {
  "use strict";
  const D = document, P = new DOMParser(), S = new WeakMap();
  const C = (e, s) => e.target.closest(s);
  const swap = (sel, html) => {
    const doc = P.parseFromString(html, "text/html");
    let ok = true;
    for (const s of sel.split(",")) {
      const k = s.trim(), a = k && D.querySelector(k), b = k && doc.querySelector(k);
      if (a && b) a.replaceWith(b);
      else if (k) ok = false;
    }
    return ok;
  };
  D.addEventListener("input", (e) => {
    const f = !e.isComposing && C(e, "input[type=search],input[name=q]") && C(e, "form[data-live-search]");
    if (!f) return;
    const p = S.get(f) || {};
    clearTimeout(p.t);
    p.c?.abort();
    const x = {
      t: setTimeout(async () => {
        const u = new URL(f.action, location.href);
        u.search = "";
        for (const [k, v] of new FormData(f)) if (k !== "page" && v !== "") u.searchParams.append(k, v);
        const c = (x.c = new AbortController());
        try {
          const r = await fetch(u, { headers: { "X-HB-Live": "1" }, signal: c.signal });
          if (!r.ok || r.redirected) return;
          swap(f.dataset.liveSearch, await r.text());
          history.replaceState(null, "", u);
        } catch (err) {
          if (err?.name !== "AbortError") throw err;
        }
      }, 100),
    };
    S.set(f, x);
  });
  D.addEventListener("submit", async (e) => {
    const f = C(e, "form[data-swap]");
    if (!f) return;
    e.preventDefault();
    try {
      const r = await fetch(f.action, {
        method: f.method || "POST",
        body: new FormData(f, e.submitter),
        headers: { "X-HB-Swap": "1" },
      });
      if (!r.ok) return f.submit();
      if (!swap(f.dataset.swap, await r.text())) location.assign(r.url);
    } catch {
      f.submit();
    }
  });
  D.addEventListener("click", (e) => {
    const b = C(e, "[data-copy]");
    if (!b || !navigator.clipboard) return;
    const o = (b.dataset.orig ||= b.textContent);
    navigator.clipboard.writeText(b.dataset.copy).then(() => {
      b.textContent = "Copied";
      clearTimeout(b._t);
      b._t = setTimeout(() => (b.textContent = o), 1500);
    }, () => {});
  });
})();
