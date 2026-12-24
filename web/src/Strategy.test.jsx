import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import App from "./App.jsx";

afterEach(() => { cleanup(); vi.unstubAllGlobals(); location.hash = ""; });

const cloudmom = {
  name: "cloudmom", title: "Cloud Momentum", about: "CloudMomentum on GOLDM and SILVERM …", at: "2026-12-01 11:00:00",
  summary: [{ mode: "Paper", realised: 2917.5, open: 1500, net: 4417.5, trades: 2, won: 1, today: 2917.5 },
            { mode: "Live", realised: -800, open: 0, net: -800, trades: 1, won: 0, today: 0 }],
  status: [{ label: "GOLDM", status: "long since 10:00" },
           { label: "SILVERM", status: "waiting for the next swing break" }],
  open: [{ mode: "Paper", by: "Upstox", contract: "GOLDM27JANFUT", side: "long", qty: 1, unit: "lots", entry: 130000, entry_at: "10:00:00", ltp: 131500, pnl: 1500 }],
  trades: [{ mode: "Live", day: "2026-12-01", by: "Fyers", contract: "SILVERM27FEBFUT", side: "long", qty: 1, unit: "lots", entry: 150000, exit: 156142.5,
             why: "stop", gross: 6142.5, charges: 0, priced: false, net: 6142.5 }],
};

it("shows the strategy page for its hash, with live and previous trades", async () => {
  location.hash = "#cloudmom";
  vi.stubGlobal("fetch", vi.fn(async (path, init) => {
    const body = JSON.parse(init.body);
    const result = path === "api/session" ? { gated: false, in: true } : path === "api/strategy" && body.name === "cloudmom" ? cloudmom : null;
    return { ok: true, headers: { get: () => "application/json" }, json: async () => ({ ok: true, result }) };
  }));
  render(<App />);
  expect(await screen.findByText("₹4,418")).toBeTruthy();
  expect(screen.getByText("waiting for the next swing break")).toBeTruthy();
  expect(screen.getByText("Paper net, all trades")).toBeTruthy();
  expect(screen.getByText("Live net, all trades")).toBeTruthy();
  expect(screen.getByText("Upstox")).toBeTruthy();
  expect(screen.getByText("Fyers")).toBeTruthy();
  expect(screen.getByText("n/a")).toBeTruthy();
  expect(screen.getByRole("link", { name: "Cloud Momentum" }).getAttribute("aria-current")).toBe("page");
  expect(screen.getByRole("link", { name: "STBT" })).toBeTruthy();
  expect(screen.queryByText("Gold & Silver")).toBeNull();
  expect(fetch.mock.calls.some(c => c[0] === "api/manual")).toBe(false);
});
