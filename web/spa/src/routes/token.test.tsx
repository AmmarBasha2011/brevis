import { screen } from "@testing-library/react";
import { Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TokenView } from "../api/tokens";
import { renderApp } from "../test/harness";
import TokenRoute from "./token";

vi.mock("../live/connection", () => ({ subscribe: () => () => {}, isUp: () => true, watchUp: () => () => {} }));

const tk: TokenView = {
  id: "t1", name: "ci", kind: "gateway", owner: "ingest", tenant: "", prefix: "brv_abcd1234", createdAt: "2026-01-01T00:00:00Z",
  rotatedAt: null, revokedAt: null, lastUsedAt: null, previousUntil: null, pending: [], scopes: [],
};
let asked: string[];

beforeEach(() => {
  asked = [];
  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    asked.push(url);
    const body = url.includes("/metrics")
      ? { configured: true, since: "", intervalSec: 15, window: { start: 0, minutes: 60 }, owners: [], total: {}, entities: [{ owner: "ingest", name: "t1", token: "t1", present: false }] }
      : { tokens: [tk], syncs: [], silent: [], targets: { gateway: [], endpoints: [] }, tenants: [] };
    return { status: 200, ok: true, redirected: false, json: async () => body } as Response;
  }));
});
afterEach(() => vi.unstubAllGlobals());

const at = (id: string) => renderApp(<Routes><Route path="/tokens/:id" element={<TokenRoute />} /></Routes>, { at: `/tokens/${id}` });

describe("Token page", () => {
  it("shows the token and asks for its own metrics", async () => {
    at("t1");
    expect(await screen.findByRole("heading", { name: "ci" })).toBeTruthy();
    expect(screen.getByText("gateway · ingest")).toBeTruthy();
    await vi.waitFor(() => expect(asked).toContain("/api/tokens/t1/metrics?minutes=60"));
  });

  it("says so for an id the console does not know", async () => {
    at("nope");
    expect(await screen.findByText("[error.not_found]")).toBeTruthy();
    expect(asked.some((u) => u.includes("/metrics"))).toBe(false);
  });
});
