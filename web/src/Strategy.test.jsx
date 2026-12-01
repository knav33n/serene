import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import App from "./App.jsx";

afterEach(() => { cleanup(); vi.unstubAllGlobals(); location.hash = ""; });

const macd = {
  name: "macd", title: "MACD Cross", about: "NIFTY ATM CE/PE …", at: "2026-12-01 11:00:00",
  summary: { realised: 2917.5, open: 1500, net: 4417.5, trades: 2, won: 1, today: 2917.5 },
  status: [{ label: "today", status: "NIFTY 10:00 open 26080.00 → ATM 26100" },
           { label: "NIFTY25D0226100PE", status: "watching for the first MACD buy cross" }],
  open: [{ by: "Upstox", contract: "NIFTY25D0226100CE", side: "long", qty: 2925, unit: "qty", entry: 100, entry_at: "10:15:04", ltp: 100.5, pnl: 1500 }],
  trades: [{ day: "2026-12-01", by: "Fyers", contract: "NIFTY25D0226100CE", side: "long", qty: 2925, unit: "qty", entry: 100, exit: 102.1,
             why: "+2% target · cross 10:14", gross: 6142.5, charges: 0, priced: false, net: 6142.5 }],
};

it("shows the strategy page for its hash, with live and previous trades", async () => {
  location.hash = "#macd";
  vi.stubGlobal("fetch", vi.fn(async (path, init) => {
    const body = JSON.parse(init.body);
    const result = path === "api/session" ? { gated: false, in: true } : path === "api/strategy" && body.name === "macd" ? macd : null;
    return { ok: true, headers: { get: () => "application/json" }, json: async () => ({ ok: true, result }) };
  }));
  render(<App />);
  expect(await screen.findByText("₹4,418")).toBeTruthy();
  expect(screen.getByText("watching for the first MACD buy cross")).toBeTruthy();
  expect(screen.getByText("Upstox")).toBeTruthy();
  expect(screen.getByText("Fyers")).toBeTruthy();
  expect(screen.getByText("n/a")).toBeTruthy();
  expect(screen.getByRole("link", { name: "MACD Cross" }).getAttribute("aria-current")).toBe("page");
  expect(screen.getByRole("link", { name: "STBT" })).toBeTruthy();
  expect(screen.queryByText("Gold & Silver")).toBeNull();
  expect(fetch.mock.calls.some(c => c[0] === "api/manual")).toBe(false);
});
