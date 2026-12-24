// A strategy's page (POST /api/strategy {name}): totals, what it is doing now, its open
// positions marked at the last price, and every closed trade from its paper and live reports, totalled apart.
import { rupees } from "./ui.jsx";

const px = v => v == null || v === 0 ? "–" : Number(v).toLocaleString("en-IN", { maximumFractionDigits: 2 });
const tone = v => v == null || v === 0 ? "" : v > 0 ? "up" : "down";
const Money = ({ v, strong }) => <span className={"money " + tone(v)}>{strong ? <b>{rupees(v)}</b> : rupees(v)}</span>;
const Side = ({ s }) => s ? <span className={"mside " + s}>{s}</span> : <span className="dim">–</span>;
const positions = n => `${n} position${n === 1 ? "" : "s"}`;
const qty = (q, unit) => q ? `${q}${unit === "lots" ? " lot" : ""}` : "–";

export default function Strategy({ data, asking }) {
  if (!data) return <section className="block"><div className="sheet"><table><tbody>
    <tr><td className="empty">{asking ? "Loading…" : "Couldn't load"}</td></tr></tbody></table></div></section>;
  const sums = data.summary?.length ? data.summary : [{ mode: "Paper" }], open = data.open || [], trades = data.trades || [];
  const unpriced = trades.some(t => !t.priced);

  return <>
    <p className="about">{data.about}</p>
    {sums.map(s => <section className="scards" key={s.mode} aria-label={s.mode}>
      <div className="scard lead"><span className="k">{s.mode} net, all trades</span><span className="v"><Money v={s.net} /></span></div>
      <div className="scard"><span className="k">Closed</span><span className="v"><Money v={s.realised} /></span>
        <span className="dim small">{s.trades || 0} trades{s.trades ? ` · ${Math.round(100 * s.won / s.trades)}% won` : ""}</span></div>
      <div className="scard"><span className="k">Open</span><span className="v"><Money v={s.open} /></span>
        <span className="dim small">{positions(open.filter(p => p.mode === s.mode).length)}</span></div>
      <div className="scard"><span className="k">Closed today</span><span className="v"><Money v={s.today} /></span></div>
    </section>)}
    <p className="note">Closed is after charges{unpriced ? " (Fyers has no charges API: its rows are before charges)" : ""}; open is
      marked at the last price, before exit charges. Updated {data.at} IST.</p>
    {data.errors?.map(e => <div className="msg err" key={e}>{e}</div>)}

    <section className="block">
      <div className="bhead"><h2>Now</h2></div>
      <div className="strats">{(data.status || []).map(x => <div className={"strat" + (x.halted ? " halted" : "")} key={x.label}>
        <span className="mono">{x.label}</span>
        <span className="sstat">{x.halted ? `HALTED: ${x.halted}` : x.status}</span>
        {x.working && <span className="dim small">working: {x.working}</span>}
        {x.since && <span className="dim small">since {x.since}</span>}
      </div>)}</div>
    </section>

    <section className="block">
      <div className="bhead"><h2>Open positions</h2><span className="count">{open.length}</span></div>
      <div className="sheet"><table>
        <thead><tr><th>Mode</th><th>By</th><th>Contract</th><th>Side</th><th className="n">Qty</th><th className="n">Entry</th>
          <th className="n">LTP</th><th className="n">P&amp;L</th></tr></thead>
        <tbody>{!open.length ? <tr><td colSpan={8} className="empty">Flat</td></tr> : open.map((p, i) =>
          <tr key={i}>
            <td>{p.mode}</td><td><span className="by">{p.by}</span></td><td className="mono">{p.contract}</td><td><Side s={p.side} /></td>
            <td className="n">{qty(p.qty, p.unit)}</td>
            <td className="n">{px(p.entry)}{p.entry_at && <div className="dim small">{p.entry_at}</div>}</td>
            <td className="n">{px(p.ltp)}</td><td className="n"><Money v={p.pnl} strong /></td>
          </tr>)}</tbody>
      </table></div>
    </section>

    <section className="block">
      <div className="bhead"><h2>Previous trades</h2><span className="count">{trades.length}</span></div>
      <div className="sheet"><table>
        <thead><tr><th>Day</th><th>Mode</th><th>By</th><th>Contract</th><th>Side</th><th className="n">Qty</th><th className="n">Entry</th>
          <th className="n">Exit</th><th>Why</th><th className="n">Gross</th><th className="n">Charges</th><th className="n">Net</th></tr></thead>
        <tbody>{!trades.length ? <tr><td colSpan={12} className="empty">No closed trades yet</td></tr> : trades.map((t, i) =>
          <tr key={i}>
            <td className="mono">{t.day}</td><td>{t.mode}</td><td><span className="by">{t.by}</span></td><td className="mono">{t.contract}</td>
            <td><Side s={t.side} /></td><td className="n">{qty(t.qty, t.unit)}</td>
            <td className="n">{px(t.entry)}{t.entry_at && <div className="dim small">{t.entry_at}</div>}</td>
            <td className="n">{px(t.exit)}{t.exit_at && <div className="dim small">{t.exit_at}</div>}</td>
            <td className="dim why">{t.why}</td>
            <td className="n"><Money v={t.gross} /></td>
            <td className="n dim">{t.priced ? rupees(t.charges) : "n/a"}</td>
            <td className="n"><Money v={t.net} strong /></td>
          </tr>)}</tbody>
      </table></div>
    </section>
  </>;
}
