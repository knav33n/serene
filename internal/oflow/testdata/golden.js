// Writes serene/internal/oflow/testdata/golden.json: a fixed random universe,
// run through the order-flow terminal's own functions.
'use strict';
const root = process.argv[2];
const out = process.argv[3];
const { scoreAndRankUniverse } = require(root + '/src/engine/flow.js');
const { tapeFlowStats } = require(root + '/src/engine/tape-flow.js');
const { compareOrderBlockCandidates } = require(root + '/src/engine/orderblock-ranking.js');

let seed = 7;
const rnd = () => ((seed = (seed * 1103515245 + 12345) % 2147483648) / 2147483648);
const r2 = v => Math.round(v * 100) / 100;

const stocks = [];
const fixture = [];
for (let i = 0; i < 40; i++) {
  const prev = r2(100 + rnd() * 3000);
  let px = prev * (1 + (rnd() - 0.55) * 0.04);
  const nb = 4 + Math.floor(rnd() * 8);
  const bars = [];
  for (let k = 0; k < nb; k++) {
    const o = r2(px);
    const c = r2(px * (1 + (rnd() - 0.5) * 0.006));
    const h = r2(Math.max(o, c) * (1 + rnd() * 0.002));
    const l = r2(Math.min(o, c) * (1 - rnd() * 0.002));
    const v = k === 2 && i % 9 === 0 ? 0 : Math.round(1000 + rnd() * 50000);
    bars.push([k * 60, o, h, l, c, v]);
    px = c;
  }
  if (i % 11 === 3) bars[bars.length - 1][4] = bars[bars.length - 1][1]; // a flat last bar
  const ltp = bars[bars.length - 1][4];
  const vwap = rnd() < 0.1 ? null : r2(ltp * (1 + (rnd() - 0.5) * 0.01));
  const imb = rnd() < 0.15 ? null : r2((rnd() - 0.5) * 80);
  const rangePct = rnd() < 0.2 ? null : 0.05 + rnd() * 0.4;
  const sym = 'S' + i;
  const s = { symbol: sym, ltp, prev, chg_pct: Number((((ltp - prev) / prev) * 100).toFixed(2)), vwap, imb };
  const t = tapeFlowStats(bars);
  if (t) {
    s.poc = t.poc;
    s.cvd = t.cvd;
    s.volume = t.volume;
    if (t.buyPct !== null) s.buy_pct = t.buyPct;
  }
  stocks.push(s);
  fixture.push({ symbol: sym, prev, ltp, chgPct: s.chg_pct, vwap, imb, rangePct, bars, tape: t });
}
const volPctBySymbol = {};
for (const f of fixture) if (f.rangePct) volPctBySymbol[f.symbol] = f.rangePct;
const ranked = scoreAndRankUniverse(stocks, { volPctBySymbol });
const cands = stocks.map(s => {
  const f = ranked.bySymbol[s.symbol];
  return { symbol: s.symbol, chgPct: s.chg_pct, side: f.side, checks: f.checks, agree: f.agree, strengthScore: f.strengthScore,
    rupeeFlowCr: Number(f.rupeeFlowCr.toFixed(2)) };
});
const bears = cands.filter(c => !(c.chgPct > 0 || (c.chgPct === 0 && c.side !== 'BEAR')));
bears.sort((a, b) => compareOrderBlockCandidates(a, b, false, 'FLOW_SCORE'));
for (const f of fixture) {
  const r = ranked.bySymbol[f.symbol];
  f.want = { side: r.side, agree: r.agree, n: r.n, strength: r.strengthScore, checks: r.checks.map(c => [c.key, c.dir]) };
}
require('fs').writeFileSync(out, JSON.stringify({ stocks: fixture, bears: bears.map(b => b.symbol) }, null, 1));
console.log('stocks', fixture.length, 'bears', bears.length, bears.slice(0, 5).map(b => b.symbol).join(' '));
