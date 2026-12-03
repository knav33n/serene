// Hearth's pages: the live strategies' pages, one per hash. Locally there's no login (the server
// listens on loopback only); served publicly (--public) the Gate comes first.
import { useCallback, useEffect, useState } from "react";
import Strategy from "./Strategy.jsx";
import Gate from "./Gate.jsx";
import { Logo, Message, Say, Spin, api } from "./ui.jsx";
import { ThemeSwitch } from "./theme.jsx";

// The live strategies' pages, by hash; the first is the default
const PAGES = { stbt: "STBT", cloudmom: "Cloud Momentum" };
const FIRST = Object.keys(PAGES)[0];
const tabOf = () => { const h = location.hash.slice(1); return h in PAGES ? h : FIRST; };

export default function App() {
  const [msg, setMsg] = useState(null);
  const say = useCallback((text, ok = true) => setMsg({ text, ok }), []);
  // null until the server says; then whether it's gated and whether this browser is in
  const [session, setSession] = useState(null);
  const [tab, setTab] = useState(tabOf);
  const [strat, setStrat] = useState({ name: null, data: null, asking: false });
  useEffect(() => {
    const on = () => setTab(tabOf());
    addEventListener("hashchange", on);
    return () => removeEventListener("hashchange", on);
  }, []);

  useEffect(() => {
    api("api/session").then(setSession, e => { say(e.message, false); setSession({ gated: false, in: true }); });
  }, [say]);
  const loadStrat = useCallback(async name => {
    setStrat(s => ({ name, data: s.name === name ? s.data : null, asking: true }));
    try {
      const data = await api("api/strategy", { name });
      setStrat(s => s.name === name ? { name, data, asking: false } : s);
    } catch (e) {
      setStrat(s => ({ ...s, asking: false }));
      if (e.status === 401) setSession(s => ({ gated: true, ...s, in: false }));
      else say(e.message, false);
    }
  }, [say]);
  useEffect(() => { if (session?.in) loadStrat(tab); }, [session?.in, tab, loadStrat]);

  async function logout() {
    try { await api("api/logout"); } catch { /* the cookie goes either way on the next 401 */ }
    setStrat({ name: null, data: null, asking: false });
    setMsg(null);
    setSession(s => ({ ...s, in: false }));
  }

  if (!session) return <main className="gate"><Spin /></main>;
  if (!session.in) return <Gate onIn={() => setSession(s => ({ ...s, in: true }))} />;

  return <Say.Provider value={say}>
    <main className="desk">
      <header className="topbar">
        <div className="brand"><Logo /><h1>Hearth</h1>
          <nav className="pagetabs" aria-label="Pages">
            {Object.entries(PAGES).map(([k, name]) =>
              <a key={k} href={"#" + k} aria-current={tab === k ? "page" : undefined}>{name}</a>)}
          </nav></div>
        <div className="tools">
          <button type="button" className="refresh" onClick={() => loadStrat(tab)} disabled={strat.asking} aria-label="Refresh" title="Refresh">
            {strat.asking ? <Spin /> : "↻"}</button>
          <ThemeSwitch />
          {session.gated && <button type="button" className="b quiet" onClick={logout}>Log out</button>}
        </div>
      </header>
      <Message msg={msg} />
      <Strategy data={strat.name === tab ? strat.data : null} asking={strat.asking} />
    </main>
  </Say.Provider>;
}
