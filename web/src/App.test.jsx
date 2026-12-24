import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import App from "./App.jsx";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  location.hash = "";
});

const stbt = {
  name: "stbt", title: "STBT", about: "NIFTY and SENSEX 1DTE ATM straddles …", at: "2026-12-03 11:00:00",
  summary: [{ mode: "Paper", realised: 0, open: 0, net: 0, trades: 0, won: 0, today: 0 }],
  status: [{ label: "NIFTY", status: "waiting for 13:00" }], open: [], trades: [],
};

describe("App", () => {
  it("has no login and no manual desk: it opens the first strategy page", async () => {
    const calls = [];
    vi.stubGlobal("fetch", vi.fn(async (path, init) => {
      const body = JSON.parse(init.body);
      calls.push({ path, body });
      const result = path === "api/session" ? { gated: false, in: true } : path === "api/strategy" && body.name === "stbt" ? stbt : null;
      return { ok: true, headers: { get: () => "application/json" }, json: async () => ({ ok: true, result }) };
    }));
    render(<App />);
    expect(await screen.findByText("waiting for 13:00")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Log out" })).toBeNull();
    expect(screen.queryByRole("link", { name: "NIFTY" })).toBeNull();
    expect(screen.getByRole("link", { name: "STBT" }).getAttribute("aria-current")).toBe("page");
    expect(calls.some(c => c.path.startsWith("api/manual"))).toBe(false);
  });
});

describe("gate", () => {
  it("asks for the password and code first when gated, then loads", async () => {
    let inside = false;
    const calls = [];
    vi.stubGlobal("fetch", vi.fn(async (path, init) => {
      const body = JSON.parse(init.body);
      calls.push({ path, body });
      const reply = (status, j) => ({ ok: status === 200, status, statusText: "", headers: { get: () => "application/json" }, json: async () => j });
      if (path === "api/session") return reply(200, { ok: true, result: { gated: true, in: inside } });
      if (path === "api/login") {
        if (body.code !== "123456") return reply(401, { ok: false, error: "wrong password or code" });
        inside = true;
        return reply(200, { ok: true, result: null });
      }
      if (path === "api/strategy") return inside ? reply(200, { ok: true, result: stbt }) : reply(401, { ok: false, error: "log in first" });
      return reply(200, { ok: true, result: null });
    }));
    render(<App />);
    const pw = await screen.findByLabelText("Password");
    expect(calls.some(c => c.path === "api/strategy")).toBe(false);
    fireEvent.change(pw, { target: { value: "correct horse battery" } });
    fireEvent.change(screen.getByLabelText("Code"), { target: { value: "111111" } });
    fireEvent.click(screen.getByRole("button", { name: "Unlock" }));
    expect(await screen.findByText("wrong password or code")).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Code"), { target: { value: "12 34 56" } });
    fireEvent.click(screen.getByRole("button", { name: "Unlock" }));
    expect(await screen.findByText("waiting for 13:00")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Log out" }));
    expect(await screen.findByLabelText("Password")).toBeTruthy();
    expect(calls.some(c => c.path === "api/logout")).toBe(true);
  });
});
