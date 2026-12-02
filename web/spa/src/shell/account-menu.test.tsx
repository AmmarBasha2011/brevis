import { screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { renderApp, seededClient } from "../test/harness";
import { AccountMenu } from "./account-menu";

beforeEach(() => vi.stubGlobal("fetch", vi.fn(async () => ({ status: 204, ok: true, redirected: false, json: async () => undefined }) as Response)));
afterEach(() => vi.unstubAllGlobals());

describe("Account menu", () => {
  it("lists Tokens, linking to /tokens, for an operator", () => {
    renderApp(<AccountMenu />);
    expect(screen.getByText("[tokens.title]").closest("a")?.getAttribute("href")).toBe("/tokens");
  });

  it("has no Tokens row on an open console", () => {
    const qc = seededClient();
    qc.setQueryData(["session"], { operator: "", lang: "en" });
    renderApp(<AccountMenu />, { qc });
    expect(screen.queryByText("[tokens.title]")).toBeNull();
  });
});
