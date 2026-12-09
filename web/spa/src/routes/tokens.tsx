import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router";
import { ErrorText } from "../api/errors";
import { useData } from "../api/live";
import { useSession } from "../api/session";
import { SCOPES, useTokenWrites, type NewToken, type Scope, type SyncView, type TokenKind, type TokenView, type TokensList } from "../api/tokens";
import { useT } from "../i18n";
import { buttonClass } from "../ui/button";
import { CopyButton } from "../ui/copy";
import { Modal } from "../ui/modal";
import { Card, Empty, Page, PageHead, ShortStamp } from "../ui/kit";
import { sumRate, sumSeries, TOKEN_KEYS, TOPIC_TOKENS, useTokensMetrics } from "../ui/metrics/hooks";
import type { Snapshot, TokenMetric } from "../ui/metrics/types";
import { RowRate } from "../ui/metrics/volume";
import { Table, Td, Th } from "../ui/table";
import { useBrief } from "../ui/format";

const field = "h-8 w-full rounded-card border border-line bg-surface px-2.5 text-[0.82rem] text-ink";
// The overlaps a rotation offers, in seconds (internal/api/tokens_api.go graceChoices); 24 h is the default.
const GRACES = [0, 3600, 86400, 604800] as const;
const FORM = "token-form";

type View = { is: "create" } | { is: "rotate"; token: TokenView } | { is: "revoke"; token: TokenView } | { is: "secret"; name: string; secret: string };

function Field({ id, label, children }: { id: string; label: string; children: React.ReactNode }) {
  return (
    <div className="mb-3">
      <label htmlFor={id} className="mb-1 block text-[0.78rem] text-muted">{label}</label>
      {children}
    </div>
  );
}

// Whether this engine serves /mcp and with which tool groups (mcp.yml): an mcp token is listed and minted here
// whatever the answer, so the page says it. The groups are the server's ids, the same the scopes are written in.
function McpStatus({ mcp }: { mcp: TokensList["mcp"] }) {
  const { t } = useT();
  return (
    <div role="group" aria-label={t("tokens.kind.mcp")} className="mb-4 flex max-w-3xl flex-wrap items-baseline gap-x-2 gap-y-1 text-[13px]">
      <span className={`inline-block h-2 w-2 translate-y-[-1px] rounded-full ${mcp.enabled ? "bg-state-success" : "bg-muted/50"}`} aria-hidden="true" />
      <span className="text-ink">{mcp.enabled ? t("tokens.mcp.on", { name: mcp.name }) : t("tokens.mcp.off")}</span>
      {mcp.enabled && (
        <span className="text-muted">
          {t("tokens.mcp.groups")}: <span className="font-mono text-[12px] text-ink">{mcp.groups.length > 0 ? mcp.groups.join(", ") : "—"}</span>
        </span>
      )}
    </div>
  );
}

// The kind and the scopes live in the page, which needs them to know whether Create may be pressed (its button
// is in the dialog's foot).
function CreateForm({ list, kind, onKind, scopes, onScopes, onSubmit }: { list: TokensList; kind: TokenKind; onKind: (k: TokenKind) => void; scopes: Scope[]; onScopes: (s: Scope[]) => void; onSubmit: (b: NewToken) => void }) {
  const { t } = useT();
  const [name, setName] = useState("");
  const owners = kind === "mcp" ? [] : list.targets[kind];
  const [owner, setOwner] = useState(owners[0] ?? "");
  const [tenant, setTenant] = useState("");
  const pick = (k: TokenKind) => (onKind(k), onScopes([]), setOwner(k === "mcp" ? "" : (list.targets[k][0] ?? "")), setTenant(""));
  // Writing by SQL needs SQL (internal/mcp/groups.go: CheckScopes), so the two move together.
  const toggle = (s: Scope, on: boolean) => {
    const next = new Set(scopes);
    if (on) (next.add(s), s === "sql_write" && next.add("sql"));
    else (next.delete(s), s === "sql" && next.delete("sql_write"));
    onScopes(SCOPES.filter((x) => next.has(x)));
  };
  return (
    <form
      id={FORM}
      onSubmit={(e) => {
        e.preventDefault();
        if (kind !== "mcp") onSubmit({ name, kind, owner, tenant: kind === "endpoints" ? tenant : "" });
        else if (scopes.length > 0) onSubmit({ name, kind, scopes });
      }}
    >
      <Field id="tk-name" label={t("tokens.field.name")}>
        <input id="tk-name" className={field} value={name} maxLength={80} required autoComplete="off" onChange={(e) => setName(e.target.value)} />
      </Field>
      <Field id="tk-kind" label={t("tokens.field.kind")}>
        <select id="tk-kind" className={field} value={kind} onChange={(e) => pick(e.target.value as TokenKind)}>
          <option value="gateway">{t("tokens.kind.gateway")}</option>
          <option value="endpoints">{t("tokens.kind.endpoints")}</option>
          <option value="mcp">{t("tokens.kind.mcp")}</option>
        </select>
      </Field>
      {kind === "mcp" ? (
        <fieldset className="mb-3">
          <legend className="mb-1 block text-[0.78rem] text-muted">{t("tokens.field.scopes")}</legend>
          {!list.mcp.enabled && <p role="note" className="mb-2 text-[0.82rem] text-ink">{t("tokens.mcp.off")}</p>}
          <div className="flex flex-col gap-1.5">
            {SCOPES.map((s) => (
              <label key={s} className="flex items-baseline gap-2 text-[0.82rem] text-ink">
                <input type="checkbox" className="translate-y-[1px] accent-ink" checked={scopes.includes(s)} onChange={(e) => toggle(s, e.target.checked)} />
                <span className="font-mono text-[12px]">{s}</span>
                <span className="text-muted">
                  {t(`tokens.scope.${s}`)}
                  {/* A scope whose group mcp.yml keeps off reaches nothing: said here, where the scope is chosen. */}
                  {list.mcp.enabled && !list.mcp.groups.includes(s) && ` · ${t("tokens.scope.off")}`}
                </span>
              </label>
            ))}
          </div>
        </fieldset>
      ) : (
        <Field id="tk-owner" label={t("tokens.field.owner")}>
          {owners.length === 0 ? (
            <p id="tk-owner" className="text-[0.82rem] text-muted">{t(`tokens.none.${kind}`)}</p>
          ) : (
            <select id="tk-owner" className={field} value={owner} required onChange={(e) => setOwner(e.target.value)}>
              {owners.map((o) => <option key={o} value={o}>{o}</option>)}
            </select>
          )}
        </Field>
      )}
      {kind === "endpoints" && (
        <Field id="tk-tenant" label={t("tokens.field.tenant")}>
          <input id="tk-tenant" className={field} list="tk-tenants" value={tenant} required autoComplete="off" onChange={(e) => setTenant(e.target.value)} />
          <datalist id="tk-tenants">{list.tenants.map((x) => <option key={x} value={x} />)}</datalist>
        </Field>
      )}
    </form>
  );
}

function RotateForm({ onSubmit }: { onSubmit: (graceSeconds: number) => void }) {
  const { t } = useT();
  const [grace, setGrace] = useState<number>(86400);
  return (
    <form id={FORM} onSubmit={(e) => (e.preventDefault(), onSubmit(grace))}>
      <p className="mb-3 text-[0.82rem] text-muted">{t("tokens.rotate.lead")}</p>
      <Field id="tk-grace" label={t("tokens.field.grace")}>
        <select id="tk-grace" className={field} value={grace} onChange={(e) => setGrace(Number(e.target.value))}>
          {GRACES.map((g) => <option key={g} value={g}>{t(`tokens.grace.${g}`)}</option>)}
        </select>
      </Field>
    </form>
  );
}

// Revoking asks for the token's name, typed: a row's menu is one slip away from the wrong token.
function RevokeForm({ name, typed, onType, onSubmit }: { name: string; typed: string; onType: (v: string) => void; onSubmit: () => void }) {
  const { t } = useT();
  return (
    <form id={FORM} onSubmit={(e) => (e.preventDefault(), typed.trim() === name && onSubmit())}>
      <p className="mb-3 text-[0.82rem] text-muted">{t("tokens.revoke.lead")}</p>
      <Field id="tk-confirm" label={t("tokens.revoke.confirm", { name })}>
        <input id="tk-confirm" className={field} value={typed} autoComplete="off" spellCheck={false} onChange={(e) => onType(e.target.value)} />
      </Field>
    </form>
  );
}

// The only place the secret is held: this component's props, from the answer of the write to the close.
function Secret({ secret }: { secret: string }) {
  const { t } = useT();
  return (
    <>
      <p className="mb-3 text-[0.82rem] font-medium text-ink">{t("tokens.secret.warn")}</p>
      <div className="flex items-center gap-2 rounded-card border border-line bg-canvas-subtle p-3">
        <code className="min-w-0 flex-1 font-mono text-[0.78rem] break-all text-ink select-all">{secret}</code>
        <CopyButton text={secret} label={t("copy.label")} />
      </div>
    </>
  );
}

function State({ tk, syncs }: { tk: TokenView; syncs: SyncView[] }) {
  const { t } = useT();
  const brief = useBrief();
  const note = "mt-0.5 text-[11.5px] text-state-queued";
  // No live replica of its service at all: nothing holds the token, so "pending" would name nobody.
  const unfetched = !tk.revokedAt && !syncs.some((s) => s.kind === tk.kind && s.owner === tk.owner && !s.stale);
  const sub = tk.pending.length > 0
    ? <p className={note}>{t("tokens.pending")} <span className="font-mono">{tk.pending.join(", ")}</span></p>
    : unfetched ? <p className={note}>{t("tokens.unfetched")}</p> : null;
  if (tk.revokedAt) return <><span className="text-state-failed">{t("tokens.state.revoked")}</span>{sub}</>;
  if (tk.previousUntil && new Date(tk.previousUntil) > new Date())
    return <><span className="text-state-queued">{t("tokens.state.rotating", { when: brief(tk.previousUntil) })}</span>{sub}</>;
  return <><span className="text-state-success">{t("tokens.state.active")}</span>{sub}</>;
}

// A row's Rotate and Revoke, behind one button. A <details data-popover>, so the account menu's dismiss
// handler closes it on Escape or a click elsewhere (onToggle keeps `open` in step with that). The panel is
// position: fixed at the button, placed in a layout effect, before the first paint: the table's overflow
// (it scrolls sideways) does not clip it, not even on the last row, and it opens upward when the viewport
// has no room below. A scroll or a resize closes it.
function RowMenu({ tk, onPick }: { tk: TokenView; onPick: (v: View) => void }) {
  const { t } = useT();
  const ref = useRef<HTMLDetailsElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  useLayoutEffect(() => {
    const p = panel.current;
    const r = ref.current?.querySelector("summary")?.getBoundingClientRect();
    if (!open || !p || !r) return;
    const gap = 4;
    const up = r.bottom + gap + p.offsetHeight > window.innerHeight && r.top - gap - p.offsetHeight >= 0;
    p.style.top = `${up ? r.top - gap - p.offsetHeight : r.bottom + gap}px`;
    p.style.right = `${window.innerWidth - r.right}px`;
  }, [open]);
  useEffect(() => {
    if (!open) return;
    const shut = () => setOpen(false);
    window.addEventListener("scroll", shut, true);
    window.addEventListener("resize", shut);
    return () => (window.removeEventListener("scroll", shut, true), window.removeEventListener("resize", shut));
  }, [open]);
  const item = "flex w-full items-center px-3 py-1.5 text-left text-[0.82rem] transition-colors hover:bg-surface-2";
  // The focus goes back to the "⋯" first: the modal returns it to whatever had it when it opened, and a
  // button inside a closed <details> is nowhere a keyboard user can be.
  const pick = (v: View) => (setOpen(false), ref.current?.querySelector("summary")?.focus(), onPick(v));
  return (
    <details ref={ref} data-popover className="inline-block" open={open} onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary
        aria-label={t("tokens.actions", { name: tk.name })}
        title={t("tokens.actions", { name: tk.name })}
        onClick={(e) => (e.preventDefault(), setOpen((o) => !o))}
        className="flex h-7 w-7 cursor-pointer list-none items-center justify-center rounded-card text-muted transition-colors hover:bg-surface-2 hover:text-ink"
      >
        <span aria-hidden="true">⋯</span>
      </summary>
      <div ref={panel} className="fixed z-40 w-36 rounded-card border border-line bg-surface py-1 text-left shadow-warm">
        <button type="button" className={`${item} text-ink`} onClick={() => pick({ is: "rotate", token: tk })}>{t("tokens.rotate")}</button>
        <button type="button" className={`${item} text-state-failed`} onClick={() => pick({ is: "revoke", token: tk })}>{t("tokens.revoke")}</button>
      </div>
    </details>
  );
}

/** One token's traffic in the same shape as a stream's or an endpoint's row: the rate now and the last 30 minutes. */
function Spark({ snap, e }: { snap: Snapshot<TokenMetric> | undefined; e: TokenMetric | undefined }) {
  const { t } = useT();
  return (
    <RowRate
      snap={snap}
      entity={e}
      unit={t("metrics.unit.requests_short")}
      rateNow={sumRate(e, TOKEN_KEYS)}
      values={e ? sumSeries(e, TOKEN_KEYS) : []}
      label={(rate, peak) => t("metrics.endpoints.trend", { rate, peak })}
    />
  );
}

export default function TokensRoute() {
  const { t, n } = useT();
  const { operator } = useSession();
  const qc = useQueryClient();
  const on = !!operator;
  const q = useData<TokensList>(["tokens"], "/api/tokens", { topic: TOPIC_TOKENS, enabled: on });
  const metrics = useTokensMetrics(on);
  const w = useTokenWrites();
  const [view, setView] = useState<View | null>(null);
  const list = q.data;
  const waiting = list?.tokens.some((x) => x.pending.length > 0) ?? false;

  // A revoke is done when no replica is still on the old set; they sync every few seconds, the page asks as often.
  useEffect(() => {
    if (!waiting) return;
    const id = setInterval(() => void qc.invalidateQueries({ queryKey: ["tokens"] }), 4000);
    return () => clearInterval(id);
  }, [waiting, qc]);

  // The answer of a create or a rotate holds the secret: it is dropped with the dialog, not left in the mutation.
  // One write at a time: Enter pressed twice submits twice before isPending re-renders, so a ref, not the
  // mutation's state, says a write is in flight. Cleared when it settles and on every close.
  const busy = useRef(false);
  const once = (run: (done: () => void) => void) => {
    if (busy.current) return;
    busy.current = true;
    run(() => (busy.current = false));
  };
  const reset = () => ((busy.current = false), Object.values(w).forEach((m) => m.reset()));
  const [typed, setTyped] = useState("");
  const close = () => (reset(), setView(null));
  const open = (v: View) => (reset(), setTyped(""), setView(v));
  const [kind, setKind] = useState<TokenKind>("gateway");
  const [scopes, setScopes] = useState<Scope[]>([]);
  const issued = (r: { token: TokenView; secret: string } | undefined, name: string) => r && setView({ is: "secret", name, secret: r.secret });

  if (!on) return <Page><PageHead title={t("tokens.title")} /><Empty msg={t("error.tokens_need_login")} /></Page>;

  const stale = list?.syncs.filter((s) => s.stale) ?? [];
  const silent = list?.silent ?? [];
  const ents = metrics.data?.entities ?? [];
  const others = ents.filter((e) => e.token === "env" || e.token === "unknown");
  const failed = w.create.error ?? w.rotate.error ?? w.revoke.error;

  let title = t("tokens.new");
  let body: React.ReactNode = null;
  let foot: React.ReactNode = null;
  const cancel = <button type="button" className={buttonClass()} onClick={close}>{t("tokens.cancel")}</button>;
  if (view?.is === "create" && list) {
    body = <CreateForm list={list} kind={kind} onKind={setKind} scopes={scopes} onScopes={setScopes} onSubmit={(b) => once((done) => w.create.mutate(b, { onSuccess: (r) => issued(r, b.name), onSettled: done }))} />;
    foot = <>{cancel}<button type="submit" form={FORM} className={buttonClass("primary")} disabled={w.create.isPending || (kind === "mcp" ? scopes.length === 0 : list.targets[kind].length === 0)}>{t("tokens.create.submit")}</button></>;
  } else if (view?.is === "rotate") {
    const tk = view.token;
    title = t("tokens.rotate.title", { name: tk.name });
    body = <RotateForm onSubmit={(graceSeconds) => once((done) => w.rotate.mutate({ id: tk.id, graceSeconds }, { onSuccess: (r) => issued(r, tk.name), onSettled: done }))} />;
    foot = <>{cancel}<button type="submit" form={FORM} className={buttonClass("primary")} disabled={w.rotate.isPending}>{t("tokens.rotate.submit")}</button></>;
  } else if (view?.is === "revoke") {
    const tk = view.token;
    title = t("tokens.revoke.title", { name: tk.name });
    body = <RevokeForm name={tk.name} typed={typed} onType={setTyped} onSubmit={() => once((done) => w.revoke.mutate(tk.id, { onSuccess: close, onSettled: done }))} />;
    foot = <>{cancel}<button type="submit" form={FORM} className={buttonClass("danger")} disabled={w.revoke.isPending || typed.trim() !== tk.name}>{t("tokens.revoke.submit")}</button></>;
  } else if (view?.is === "secret") {
    title = t("tokens.secret.title", { name: view.name });
    body = <Secret secret={view.secret} />;
    foot = <button type="button" className={buttonClass("primary")} onClick={close}>{t("tokens.secret.done")}</button>;
  }

  return (
    <Page>
      <PageHead title={t("tokens.title")} actions={<button type="button" className={buttonClass("primary")} onClick={() => (setKind("gateway"), setScopes([]), open({ is: "create" }))}>{t("tokens.new")}</button>} />
      <p className="mb-4 max-w-3xl text-[13.5px] text-muted">{t("tokens.lead")}</p>
      {list && <McpStatus mcp={list.mcp} />}
      {(stale.length > 0 || silent.length > 0) && (
        <div role="status" className="mb-4 space-y-1 rounded-card border border-state-queued/40 bg-state-queued/10 px-3 py-2 text-[0.82rem] text-ink">
          {stale.length > 0 && <>
            <p>{t("tokens.stale")}</p>
            <ul className="font-mono text-[12px] text-muted">
              {stale.map((s) => <li key={`${s.kind}/${s.owner}/${s.instance}`}>{`${s.kind} · ${s.owner} · ${s.instance}`}</li>)}
            </ul>
          </>}
          {silent.map((s) => <p key={`${s.kind}/${s.owner}`}>{n("tokens.silent", s.count, { service: `${s.kind} · ${s.owner}` })}</p>)}
        </div>
      )}
      {q.isError ? (
        <Empty msg={<ErrorText error={q.error} />} />
      ) : list && list.tokens.length === 0 ? (
        <Empty msg={t("tokens.empty")} hint={t("tokens.empty.hint")} />
      ) : (
        <Table
          memo="tokens"
          ghost={!list}
          head={<>
            <Th edge="first">{t("tokens.col.name")}</Th>
            <Th>{t("tokens.col.service")}</Th>
            <Th cls="max-[960px]:hidden">{t("tokens.col.tenant")}</Th>
            <Th cls="max-[1180px]:hidden">{t("tokens.col.token")}</Th>
            <Th cls="max-[960px]:hidden">{t("tokens.col.last_used")}</Th>
            <Th cls="max-[1180px]:hidden">{t("tokens.col.traffic")}</Th>
            <Th>{t("tokens.col.state")}</Th>
            <Th edge="last" />
          </>}
        >
          {(list?.tokens ?? []).map((tk) => (
            <tr key={tk.id} className="align-middle">
              <Td edge="first"><Link to={`/tokens/${encodeURIComponent(tk.id)}`} className="font-medium text-ink hover:underline">{tk.name}</Link></Td>
              <Td cls="font-mono text-[12px]">
                <span className="whitespace-nowrap">{`${tk.kind} · ${tk.owner}`}</span>
                {tk.scopes.length > 0 && <span className="mt-0.5 block max-w-[20rem] text-[11.5px] text-muted">{tk.scopes.join(", ")}</span>}
              </Td>
              <Td cls="font-mono text-[12px] max-[960px]:hidden">{tk.tenant || <span className="text-faint">—</span>}</Td>
              <Td cls="font-mono text-[12px] whitespace-nowrap max-[1180px]:hidden">{tk.prefix}…</Td>
              <Td cls="text-[12.5px] max-[960px]:hidden">{tk.lastUsedAt ? <ShortStamp at={tk.lastUsedAt} /> : <span className="text-faint">{t("tokens.never")}</span>}</Td>
              <Td cls="max-[1180px]:hidden"><Spark snap={metrics.data} e={ents.find((e) => e.token === tk.id)} /></Td>
              <Td cls="text-[12.5px]"><State tk={tk} syncs={list?.syncs ?? []} /></Td>
              <Td edge="last" cls="text-right whitespace-nowrap">{!tk.revokedAt && <RowMenu tk={tk} onPick={open} />}</Td>
            </tr>
          ))}
        </Table>
      )}
      {others.length > 0 && (
        <div className="mt-6">
          <Card title={t("tokens.other.title")}>
            <p className="px-3.5 pt-2 text-[12px] text-muted">{t("tokens.other.lead")}</p>
            <ul className="divide-y divide-line-soft">
              {others.map((e) => (
                <li key={`${e.owner}/${e.token}`} className="flex items-center gap-4 px-3.5 py-2.5 text-[12.5px]">
                  <span className="min-w-0 flex-1 truncate">{t(e.token === "env" ? "tokens.other.env" : "tokens.other.unknown")} <span className="font-mono text-[12px] text-muted">· {e.owner}</span></span>
                  <Spark snap={metrics.data} e={e} />
                </li>
              ))}
            </ul>
          </Card>
        </div>
      )}
      <Modal id="token-dialog" title={title} open={!!view} onClose={close} foot={foot}>
        {body}
        {failed && view?.is !== "secret" && <p role="alert" className="mt-3 text-[0.82rem] text-state-failed"><ErrorText error={failed} /></p>}
      </Modal>
    </Page>
  );
}
