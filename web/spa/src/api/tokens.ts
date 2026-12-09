import { useMutation, useQueryClient } from "@tanstack/react-query";
import { postJSON } from "./client";

// The Tokens page's wire shapes (internal/api/tokens_api.go). A secret is in the answer of a create or a
// rotate and nowhere else: callers keep it in component state only, never in the query cache.

/** What an mcp token may do, in the server's order (internal/mcp/groups.go: Groups). */
export const SCOPES = ["workflows", "runs", "catalog", "streams", "endpoints", "sql", "sql_write", "trigger", "schedule", "ingest"] as const;
export type Scope = (typeof SCOPES)[number];
/** The kinds a service fetches; an mcp token is the engine's own and names no service. */
export type ServiceKind = "gateway" | "endpoints";
export type TokenKind = ServiceKind | "mcp";

export type TokenView = {
  id: string;
  name: string;
  kind: TokenKind;
  owner: string;
  tenant: string;
  prefix: string;
  createdAt: string;
  rotatedAt: string | null;
  revokedAt: string | null;
  lastUsedAt: string | null;
  previousUntil: string | null;
  /** Live replicas that have not confirmed a list newer than the token's last change: where it is not in force. */
  pending: string[];
  /** An mcp token's scopes; empty on a service's token. */
  scopes: string[];
};
export type SyncView = { kind: string; owner: string; instance: string; version: string; seenAt: string; stale: boolean };
/** A service with more live pods (the metrics collector's count) than replicas that fetched their tokens lately. */
export type SilentView = { kind: string; owner: string; count: number };
export type TokensList = {
  tokens: TokenView[];
  syncs: SyncView[];
  silent: SilentView[];
  targets: { gateway: string[]; endpoints: string[] };
  tenants: string[];
  /** Whether this engine serves /mcp, under which name, and the tool groups its mcp.yml turns on. */
  mcp: { enabled: boolean; name: string; groups: string[] };
};
export type NewToken = { name: string; kind: ServiceKind; owner: string; tenant: string } | { name: string; kind: "mcp"; scopes: Scope[] };
export type Issued = { token: TokenView; secret: string };

/** The three writes. Each refreshes the list; the secret of a create or rotate is returned to the caller alone. */
export function useTokenWrites() {
  const qc = useQueryClient();
  const done = () => void qc.invalidateQueries({ queryKey: ["tokens"] });
  // The {} is what makes the POST application/json, the only type the server takes (CSRF).
  // gcTime 0: the mutation result (it holds the secret) is not kept around once nothing observes it.
  const opts = { gcTime: 0, onSuccess: done };
  return {
    create: useMutation({ ...opts, mutationFn: (b: NewToken) => postJSON<Issued>("/api/tokens", b) }),
    rotate: useMutation({ ...opts, mutationFn: (v: { id: string; graceSeconds: number }) => postJSON<Issued>(`/api/tokens/${encodeURIComponent(v.id)}/rotate`, { graceSeconds: v.graceSeconds }) }),
    revoke: useMutation({ ...opts, mutationFn: (id: string) => postJSON<{ token: TokenView }>(`/api/tokens/${encodeURIComponent(id)}/revoke`, {}) }),
  };
}
