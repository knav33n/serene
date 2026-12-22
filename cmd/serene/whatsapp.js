// Runs in WhatsApp Web's page. It only reads what the page shows: it sends
// nothing and doesn't touch WhatsApp's own code. serene drives it (whatsapp.go).
(() => {
  const $ = (q, e = document) => e.querySelector(q), $$ = (q, e = document) => [...e.querySelectorAll(q)];
  const sleep = ms => new Promise(r => setTimeout(r, ms));
  const norm = s => s.replace(/[\u2018\u2019]/g, "'").replace(/\s+/g, ' ').trim().toLowerCase();
  const until = async (f, ms) => {
    for (const t = Date.now(); ; await sleep(200)) {
      const v = f();
      if (v || Date.now() - t > ms) return v;
    }
  };
  const msg = id => $(`#main [data-id="${CSS.escape(id)}"]`);
  const first = () => $('#main [data-id]')?.dataset.id;
  const scroller = () => {
    let best = null;
    for (let e = $('#main [data-id]'); e && e.id !== 'main'; e = e.parentElement)
      if (getComputedStyle(e).overflowY !== 'visible' && e.scrollHeight > e.clientHeight + 5) best = e;
    return best;
  };
  // The element whose children are the messages and the date dividers.
  const list = () => {
    let e = $('#main [data-id]');
    while (e && e.parentElement && $$('[data-id]', e.parentElement).length < 2) e = e.parentElement;
    return e && e.parentElement;
  };
  // Text with its emoji (pictures on the page), without the hidden copy of the time.
  const text = e => {
    if (e.nodeType === 3) return e.data;
    if (e.nodeType !== 1 || e.getAttribute('aria-hidden') === 'true') return '';
    if (e.tagName === 'IMG') return e.alt || '';
    if (e.tagName === 'BR') return '\n';
    return [...e.childNodes].map(text).join('');
  };
  const thumbs = m => $$('[data-testid=image-thumb]', m).filter(e => !e.closest('[data-testid=quoted-message]'));
  const loaded = t => {
    const i = $$('img[src^="blob:"]', t).pop();
    return !$('[data-testid=media-state-download]', t) && i && i.complete && i.naturalWidth ? i : null;
  };

  window.serene = {
    // 'list' when logged in, 'login' when it wants the QR code scanned.
    start: () => until(() => $('#pane-side') ? 'list' : $('canvas') ? 'login' : '', 90000),

    // Where the button of the Channels tab is.
    async channels() {
      const b = await until(() => $$('button').find(e => /^channels\b/i.test(e.getAttribute('aria-label') || '')), 10000);
      if (!b) return null;
      const r = b.getBoundingClientRect();
      return {x: r.x + r.width / 2, y: r.y + r.height / 2};
    },

    channelsOpen: () => until(() => !!$('[data-testid=newsletter-tab-channel-list]'), 8000),

    // Where the chat is in the list, scrolling the list down to it. Only the
    // channels already followed are looked through, not the suggested ones.
    async find(name, channel) {
      const q = channel ? '[data-testid=newsletter-tab-channel-list]' : '#pane-side';
      if (!await until(() => $(q), 30000)) return null;
      // WhatsApp replaces the list as it loads, so it is looked up afresh each time.
      const seek = () => $$(q + ' span[title]').filter(e => norm(e.title) === norm(name));
      const top = () => { const p = $(q); if (p) p.scrollTop = 0; };
      top();
      await until(() => seek().length, 5000);
      // While WhatsApp is still syncing the list fills in late: look again for a minute.
      for (const t = Date.now(); ;) {
        const hit = seek()[0];
        if (hit) {
          hit.scrollIntoView({block: 'center'});
          await sleep(300);
          const r = (seek()[0] || hit).getBoundingClientRect();
          return {x: r.x + Math.min(r.width / 2, 60), y: r.y + r.height / 2};
        }
        const pane = $(q), was = pane ? pane.scrollTop : 0;
        if (pane) pane.scrollTop += pane.clientHeight * 0.8;
        await sleep(300);
        if (!pane || pane.scrollTop === was) {
          if (Date.now() - t > 60000) return null;
          top();
          await sleep(1000);
        }
      }
    },

    async opened(name) {
      const title = () => $('#main [data-testid=conversation-info-header-chat-title]');
      return !!await until(() => title() && norm(text(title())) === norm(name) && list() && scroller(), 15000);
    },

    // To the newest message: a chat can open at the first unread one.
    async bottom() {
      for (let still = 0, h = 0, t = Date.now(); still < 8; await sleep(250)) {
        if (Date.now() - t > 120000) return false;
        const s = scroller();
        if (!s) continue;
        still = s.scrollHeight === h && s.scrollTop + s.clientHeight >= h - 5 ? still + 1 : 0;
        h = s.scrollHeight;
        s.scrollTop = h;
      }
      return true;
    },

    // What is on the page now, oldest first.
    rows() {
      const out = [];
      let day = '', who = '';
      for (const c of list()?.children || []) {
        const ms = c.matches('[data-id]') ? [c] : $$('[data-id]', c);
        if (!ms.length) {
          const t = text(c).trim();
          if (t) day = t;
          continue;
        }
        for (const m of ms) {
          const r = {id: m.dataset.id, day, kind: 'post'};
          out.push(r);
          if (!$('[data-testid=msg-container]', m)) {
            r.kind = $('[data-testid=msg-notification-container]', m) ? 'notice' : 'blank';
            who = '';
            continue;
          }
          const own = q => $$(q, m).filter(e => !e.closest('[data-testid=quoted-message]'));
          r.pre = $('[data-pre-plain-text]', m)?.dataset.prePlainText || '';
          const a = own('[data-testid=author]')[0];
          if (a) who = text(a).trim();
          else if ($('[data-icon=tail-out]', m)) who = 'me';
          r.from = who;
          r.time = text(own('[data-testid=msg-meta]')[0] || m).trim().match(/\d{1,2}:\d{2}(\s*[ap]m)?/i)?.[0] || '';
          r.more = own('[data-testid*=read-more], [role=button], button').some(e => /^(\u2026\s*)?read more$/i.test(text(e).trim()));
          r.text = own('[data-testid~=selectable-text]').filter(e => !e.parentElement.closest('[data-testid~=selectable-text]'))
            .map(e => text(e).trim()).filter(Boolean).join('\n');
          const q = $('[data-testid=quoted-message]', m);
          if (q) r.quote = $$('[data-testid~=selectable-text]', q).map(e => text(e).trim()).filter(Boolean).join('\n');
          r.images = thumbs(m).map(t => !!loaded(t));
          r.hidden = $$('*', m).some(e => !e.children.length && /^\+\d+$/.test(e.textContent.trim()) && e.closest('[data-testid*=album], [data-testid=image-thumb]'));
        }
      }
      return out;
    },

    // Brings a blank message into view and waits for the page to draw it.
    async show(id) {
      msg(id)?.scrollIntoView({block: 'center'});
      return !!await until(() => msg(id) && $('[data-testid=msg-container], [data-testid=msg-notification-container]', msg(id)), 5000);
    },

    async more(id) {
      for (let i = 0; i < 20; i++) {
        const b = $$('[data-testid*=read-more], [role=button], button', msg(id) || document.createElement('i'))
          .find(e => /^(\u2026\s*)?read more$/i.test(text(e).trim()));
        if (!b) return true;
        b.click();
        await sleep(200);
      }
      return false;
    },

    // Picture n of a message as base64, downloaded first if it has to be.
    async image(id, n) {
      const thumb = () => msg(id) && thumbs(msg(id))[n];
      msg(id)?.scrollIntoView({block: 'center'});
      await until(() => thumb() && (loaded(thumb()) || $('[data-testid=media-state-download] button', thumb())), 5000);
      if (thumb() && !loaded(thumb())) $('[data-testid=media-state-download] button', thumb())?.click();
      const img = await until(() => {
        const t = thumb();
        return t && loaded(t);
      }, 20000);
      if (!img) return null;
      const b = await (await fetch(img.src)).blob();
      const url = await new Promise((ok, no) => {
        const r = new FileReader();
        r.onload = () => ok(r.result);
        r.onerror = no;
        r.readAsDataURL(b);
      });
      return {type: b.type, data: url.slice(url.indexOf(',') + 1)};
    },

    // One screen up; false when nothing older came.
    async up() {
      const s = scroller();
      if (!s) return false;
      const h = s.scrollHeight, f = first(), atTop = s.scrollTop <= 5;
      s.scrollTop = Math.max(0, s.scrollTop - s.clientHeight * 0.7);
      if (atTop) $$('#main button').find(e => /older messages/i.test(text(e)))?.click();
      await sleep(250);
      if (!atTop) return true;
      return !!await until(() => {
        const z = scroller();
        return z && (z.scrollTop > 5 || z.scrollHeight !== h || first() !== f);
      }, 15000);
    },
  };
  return true;
})()
