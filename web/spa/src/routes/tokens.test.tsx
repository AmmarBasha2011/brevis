import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TokensList, TokenView } from "../api/tokens";
import { renderApp } from "../test/harness";
import TokensRoute from "./tokens";

// The event stream is not under test here: a screen with no live connection polls.
vi.mock("../live/connection", () => ({ subscribe: () => () => {}, isUp: () => true, watchUp: () => () => {} }));

const SECRET = "brv_0123456789abcdef0123456789abcdef0123456789abcdef";

const token = (over: Partial<TokenView> = {}): TokenView => ({
  id: "t1", name: "ci", kind: "gateway", owner: "ingest", tenant: "", prefix: "brv_abcd1234", createdAt: "2026-01-01T00:00:00Z",
  rotatedAt: null, revokedAt: null, lastUsedAt: null, previousUntil: null, pending: [], scopes: [], ...over,
});
// One live replica of the token's service by default: a service nobody fetched from is its own case.
const live = { kind: "gateway", owner: "ingest", instance: "gw-1", version: "v1", seenAt: "2026-01-01T00:00:00Z", stale: false };
const list = (tokens: TokenView[], syncs: TokensList["syncs"] = [live], silent: TokensList["silent"] = []): TokensList => ({
  tokens, syncs, silent, targets: { gateway: ["ingest"], endpoints: ["metrics-api"] }, tenants: ["acme"],
  mcp: { enabled: true, name: "brevis", groups: ["workflows", "runs", "sql"] },
});

let tokens: () => TokensList;
let posts: { path: string; body: unknown }[];

beforeEach(() => {
  posts = [];
  vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
    let body: unknown = {};
    if (init?.method === "POST") {
      posts.push({ path: url, body: JSON.parse(String(init.body ?? "null")) });
      body = url.endsWith("/revoke") ? { token: token({ revokedAt: "2026-02-01T00:00:00Z" }) } : { token: token({ id: "t2" }), secret: SECRET };
      return { status: url.endsWith("/revoke") ? 200 : 201, ok: true, redirected: false, json: async () => body } as Response;
    }
    if (url.startsWith("/api/tokens")) body = tokens();
    if (url.startsWith("/api/metrics/tokens")) body = { configured: true, since: "", intervalSec: 15, window: { start: 0, minutes: 30 }, owners: [], total: {}, entities: [] };
    return { status: 200, ok: true, redirected: false, json: async () => body } as Response;
  }));
  if (!HTMLDialogElement.prototype.showModal) {
    HTMLDialogElement.prototype.showModal = function (this: HTMLDialogElement) { this.setAttribute("open", ""); };
    HTMLDialogElement.prototype.close = function (this: HTMLDialogElement) { this.removeAttribute("open"); this.dispatchEvent(new Event("close")); };
  }
});
afterEach(() => vi.unstubAllGlobals());

describe("Tokens screen", () => {
  it("the secret is shown once and gone after closing", async () => {
    tokens = () => list([token()]);
    const { container, qc } = renderApp(<TokensRoute />, { at: "/tokens" });
    await screen.findByText("ci");

    fireEvent.click(screen.getByRole("button", { name: "[tokens.new]" }));
    fireEvent.change(screen.getByLabelText("[tokens.field.name]"), { target: { value: "reports" } });
    fireEvent.change(screen.getByLabelText("[tokens.field.owner]"), { target: { value: "ingest" } });
    fireEvent.click(screen.getByRole("button", { name: "[tokens.create.submit]" }));

    expect(await screen.findByText(SECRET)).toBeTruthy();
    expect(screen.getByText("[tokens.secret.warn]")).toBeTruthy();
    expect(posts).toEqual([{ path: "/api/tokens", body: { name: "reports", kind: "gateway", owner: "ingest", tenant: "" } }]);

    fireEvent.click(screen.getByRole("button", { name: "[dialog.close]" }));
    await waitFor(() => expect(container.textContent).not.toContain(SECRET));
    // Nowhere else it could have been kept.
    expect(JSON.stringify(qc.getQueryCache().getAll().map((q) => q.state.data))).not.toContain(SECRET);
    expect(JSON.stringify(sessionStorage) + JSON.stringify(localStorage)).not.toContain(SECRET);
  });

  it("revoke shows pending services until they sync", async () => {
    tokens = () => list([token()]);
    const { qc } = renderApp(<TokensRoute />, { at: "/tokens" });
    await screen.findByText("ci");

    fireEvent.click(screen.getByLabelText("[tokens.actions]"));
    fireEvent.click(screen.getByRole("button", { name: "[tokens.revoke]" }));
    fireEvent.change(await screen.findByLabelText("[tokens.revoke.confirm]"), { target: { value: " ci " } });
    fireEvent.click(screen.getByRole("button", { name: "[tokens.revoke.submit]" }));

    tokens = () => list([token({ revokedAt: "2026-02-01T00:00:00Z", pending: ["gw-7f9"] })]);
    expect(await screen.findByText(/gw-7f9/)).toBeTruthy();
    expect(posts[0]).toEqual({ path: "/api/tokens/t1/revoke", body: {} });

    tokens = () => list([token({ revokedAt: "2026-02-01T00:00:00Z", pending: [] })]);
    act(() => void qc.invalidateQueries({ queryKey: ["tokens"] }));
    await waitFor(() => expect(screen.queryByText(/gw-7f9/)).toBeNull());
    expect(screen.getByText("[tokens.state.revoked]")).toBeTruthy();
  });

  it("a stale service shows a warning", async () => {
    tokens = () =>
      list([token()], [
        { kind: "gateway", owner: "ingest", instance: "gw-old", version: "v1", seenAt: "2026-01-01T00:00:00Z", stale: true },
        { kind: "gateway", owner: "ingest", instance: "gw-fine", version: "v1", seenAt: "2026-01-01T00:00:00Z", stale: false },
      ]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    const banner = await screen.findByRole("status");
    expect(within(banner).getByText(/gateway · ingest · gw-old/)).toBeTruthy();
    expect(within(banner).queryByText(/gw-fine/)).toBeNull();
  });

  it("closing the dialog leaves no secret in the mutation cache", async () => {
    tokens = () => list([token()]);
    const { qc } = renderApp(<TokensRoute />, { at: "/tokens" });
    await screen.findByText("ci");
    fireEvent.click(screen.getByRole("button", { name: "[tokens.new]" }));
    fireEvent.change(screen.getByLabelText("[tokens.field.name]"), { target: { value: "reports" } });
    fireEvent.click(screen.getByRole("button", { name: "[tokens.create.submit]" }));
    await screen.findByText(SECRET);
    fireEvent.click(screen.getByRole("button", { name: "[tokens.secret.done]" }));
    await waitFor(() => expect(JSON.stringify(qc.getMutationCache().getAll().map((m) => m.state.data ?? null))).not.toContain("secret"));
  });

  it("rotate offers 24 hours by default and posts the grace in seconds", async () => {
    tokens = () => list([token()]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    await screen.findByText("ci");
    fireEvent.click(screen.getByLabelText("[tokens.actions]"));
    fireEvent.click(screen.getByRole("button", { name: "[tokens.rotate]" }));
    expect((screen.getByLabelText("[tokens.field.grace]") as HTMLSelectElement).value).toBe("86400");
    fireEvent.click(screen.getByRole("button", { name: "[tokens.rotate.submit]" }));
    expect(await screen.findByText(SECRET)).toBeTruthy();
    expect(posts).toEqual([{ path: "/api/tokens/t1/rotate", body: { graceSeconds: 86400 } }]);
  });

  it("revoke stays disabled until the token's exact name is typed", async () => {
    tokens = () => list([token({ name: "Billing CI" })]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    await screen.findByText("Billing CI");
    fireEvent.click(screen.getByLabelText("[tokens.actions]"));
    fireEvent.click(screen.getByRole("button", { name: "[tokens.revoke]" }));
    const input = await screen.findByLabelText("[tokens.revoke.confirm]");
    const submit = screen.getByRole("button", { name: "[tokens.revoke.submit]" }) as HTMLButtonElement;
    for (const typed of ["", "Billing", "billing ci", "Billing CI2"]) {
      fireEvent.change(input, { target: { value: typed } });
      expect(submit.disabled).toBe(true);
      // Enter submits the form; with the wrong name it must not revoke either.
      fireEvent.submit(input.closest("form")!);
    }
    expect(posts).toEqual([]);
    fireEvent.change(input, { target: { value: "  Billing CI " } });
    expect(submit.disabled).toBe(false);
    fireEvent.submit(input.closest("form")!);
    await waitFor(() => expect(posts).toEqual([{ path: "/api/tokens/t1/revoke", body: {} }]));
  });

  it("Enter twice on revoke posts once", async () => {
    tokens = () => list([token()]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    await screen.findByText("ci");
    fireEvent.click(screen.getByLabelText("[tokens.actions]"));
    fireEvent.click(screen.getByRole("button", { name: "[tokens.revoke]" }));
    const input = await screen.findByLabelText("[tokens.revoke.confirm]");
    fireEvent.change(input, { target: { value: "ci" } });
    fireEvent.submit(input.closest("form")!);
    fireEvent.submit(input.closest("form")!);
    await waitFor(() => expect(posts.length).toBeGreaterThan(0));
    await new Promise((r) => setTimeout(r, 50));
    expect(posts).toEqual([{ path: "/api/tokens/t1/revoke", body: {} }]);
  });

  it("closing a modal opened from the row menu gives the focus back to the menu's button", async () => {
    tokens = () => list([token()]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    await screen.findByText("ci");
    const menu = screen.getByLabelText("[tokens.actions]");
    fireEvent.click(menu);
    expect(menu.closest("details")!.open).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "[tokens.rotate]" }));
    expect(menu.closest("details")!.open).toBe(false);
    const x = await screen.findByRole("button", { name: "[dialog.close]" });
    x.focus();
    fireEvent.click(x);
    await waitFor(() => expect(document.activeElement).toBe(menu));
  });

  it("a revoked token has no actions menu", async () => {
    tokens = () => list([token({ revokedAt: "2026-02-01T00:00:00Z" })]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    await screen.findByText("ci");
    expect(screen.queryByLabelText("[tokens.actions]")).toBeNull();
  });

  it("a token whose service has no live replica says nobody fetched it", async () => {
    tokens = () => list([token()], [{ ...live, stale: true }]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    expect(await screen.findByText("[tokens.unfetched]")).toBeTruthy();
  });

  it("replicas the collector sees but that never fetched are named in the banner", async () => {
    tokens = () => list([token()], [live], [{ kind: "gateway", owner: "ingest", count: 1 }]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    const banner = await screen.findByRole("status");
    expect(within(banner).getByText("[tokens.silent]")).toBeTruthy();
    expect(screen.queryByText("[tokens.unfetched]")).toBeNull();
  });

  it("a kind with no known service says so and cannot be created", async () => {
    tokens = () => ({ ...list([]), targets: { gateway: [], endpoints: ["metrics-api"] } });
    renderApp(<TokensRoute />, { at: "/tokens" });
    fireEvent.click(await screen.findByRole("button", { name: "[tokens.new]" }));
    expect(await screen.findByText("[tokens.none.gateway]")).toBeTruthy();
    expect((screen.getByRole("button", { name: "[tokens.create.submit]" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("an mcp token asks for scopes instead of a service and a tenant", async () => {
    tokens = () => list([]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    fireEvent.click(await screen.findByRole("button", { name: "[tokens.new]" }));
    expect(screen.queryByRole("checkbox")).toBeNull();
    fireEvent.change(screen.getByLabelText("[tokens.field.name]"), { target: { value: "agent" } });
    fireEvent.change(screen.getByLabelText("[tokens.field.kind]"), { target: { value: "mcp" } });

    expect(screen.queryByLabelText("[tokens.field.owner]")).toBeNull();
    expect(screen.queryByLabelText("[tokens.field.tenant]")).toBeNull();
    expect(screen.getAllByRole("checkbox")).toHaveLength(10);

    // No scope, no token: the button is off and Enter does nothing.
    const submit = screen.getByRole("button", { name: "[tokens.create.submit]" }) as HTMLButtonElement;
    expect(submit.disabled).toBe(true);
    fireEvent.submit(screen.getByLabelText("[tokens.field.name]").closest("form")!);
    expect(posts).toEqual([]);

    const box = (scope: string) => screen.getByRole("checkbox", { name: new RegExp(`\\[tokens\\.scope\\.${scope}\\]`) }) as HTMLInputElement;
    // Writing by SQL needs SQL: one click checks both, and dropping sql drops the write with it.
    fireEvent.click(box("sql_write"));
    expect(box("sql").checked).toBe(true);
    fireEvent.click(box("sql"));
    expect(box("sql_write").checked).toBe(false);
    fireEvent.click(box("sql_write"));
    fireEvent.click(box("runs"));
    expect(submit.disabled).toBe(false);
    fireEvent.click(submit);

    expect(await screen.findByText(SECRET)).toBeTruthy();
    // In the server's order, whatever the order of the clicks.
    expect(posts).toEqual([{ path: "/api/tokens", body: { name: "agent", kind: "mcp", scopes: ["runs", "sql", "sql_write"] } }]);
  });

  it("an mcp token needs no known service", async () => {
    tokens = () => ({ ...list([]), targets: { gateway: [], endpoints: [] } });
    renderApp(<TokensRoute />, { at: "/tokens" });
    fireEvent.click(await screen.findByRole("button", { name: "[tokens.new]" }));
    fireEvent.change(screen.getByLabelText("[tokens.field.kind]"), { target: { value: "mcp" } });
    expect(screen.queryByText("[tokens.none.gateway]")).toBeNull();
    fireEvent.click(screen.getByRole("checkbox", { name: /\[tokens\.scope\.workflows\]/ }));
    expect((screen.getByRole("button", { name: "[tokens.create.submit]" }) as HTMLButtonElement).disabled).toBe(false);
  });

  it("an mcp token's row lists its scopes", async () => {
    tokens = () => list([token({ name: "agent", kind: "mcp", owner: "engine", scopes: ["runs", "trigger"] })]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    const row = (await screen.findByText("agent")).closest("tr")!;
    expect(within(row).getByText("runs, trigger")).toBeTruthy();
  });

  it("says the MCP server is on, as whom, and with which tool groups", async () => {
    tokens = () => list([]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    const status = await screen.findByRole("group", { name: "[tokens.kind.mcp]" });
    expect(within(status).getByText("[tokens.mcp.on]")).toBeTruthy();
    expect(within(status).getByText("workflows, runs, sql")).toBeTruthy();
  });

  it("marks, where a scope is chosen, the ones whose group this server keeps off", async () => {
    tokens = () => list([]);
    renderApp(<TokensRoute />, { at: "/tokens" });
    fireEvent.click(await screen.findByRole("button", { name: "[tokens.new]" }));
    fireEvent.change(screen.getByLabelText("[tokens.field.kind]"), { target: { value: "mcp" } });
    const off = screen.getAllByRole("checkbox").filter((c) => /\[tokens\.scope\.off\]/.test(c.closest("label")!.textContent ?? ""));
    expect(off.map((c) => c.closest("label")!.textContent!.split("[")[0])).toEqual(["catalog", "streams", "endpoints", "sql_write", "trigger", "schedule", "ingest"]);
    // Marked, not locked: the file can turn a group on later, and the token would then reach it.
    expect(off.every((c) => !(c as HTMLInputElement).disabled)).toBe(true);
  });

  it("says the MCP server is off, on the page and where an mcp token is made", async () => {
    tokens = () => ({ ...list([]), mcp: { enabled: false, name: "", groups: [] } });
    renderApp(<TokensRoute />, { at: "/tokens" });
    const status = await screen.findByRole("group", { name: "[tokens.kind.mcp]" });
    expect(within(status).getByText("[tokens.mcp.off]")).toBeTruthy();
    expect(within(status).queryByText(/tokens\.mcp\.groups/)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "[tokens.new]" }));
    fireEvent.change(screen.getByLabelText("[tokens.field.kind]"), { target: { value: "mcp" } });
    expect(screen.getByRole("note").textContent).toBe("[tokens.mcp.off]");
    expect(screen.queryByText(/tokens\.scope\.off/)).toBeNull();
  });
});
