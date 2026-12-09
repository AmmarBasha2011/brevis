import type { TokenKind } from "../../api/tokens";
import { useFormat, useT } from "../../i18n";
import { Lines, MinuteBars } from "./charts";
import { Panel } from "./volume";
import { entityOf, sumHour, sumRate, TOKEN_KEYS, useCounts, useTokenMetrics } from "./hooks";

const COLOR = {
  ok: "var(--color-state-success)",
  refused: "var(--color-state-queued)",
  error: "var(--color-state-failed)",
  p50: "var(--color-state-success)",
  p95: "var(--color-state-queued)",
};

/** A token's page: the last 60 minutes of the requests made with it, what they got, and how long they took. */
export function TokenPanel({ id, kind }: { id: string; kind: TokenKind }) {
  const { t } = useT();
  const f = useFormat();
  const { rate, count } = useCounts();
  const q = useTokenMetrics(id);
  const snap = q.data;
  const e = entityOf(snap);
  const lat = e?.latency;
  const sec = (v: number | null | undefined) => (v == null ? "—" : f.duration(v * 1000));
  const r = sumRate(e, TOKEN_KEYS);
  const requests = sumHour(e, TOKEN_KEYS);
  const refused = e?.lastHour.refused ?? 0;
  const errors = e?.lastHour.error ?? 0;
  const latency =
    e?.latencyP50Sec && lat && lat.samples > 0 ? (
      <Lines
        layers={[
          { key: "p50", label: t("metrics.m.p50"), color: COLOR.p50, values: e.latencyP50Sec },
          { key: "p95", label: t("metrics.m.p95"), color: COLOR.p95, values: e.latencyP95Sec ?? [] },
        ]}
        start={snap!.window.start}
        label={t("metrics.latency.chart", { p50: sec(lat.p50Sec), p95: sec(lat.p95Sec) })}
        caption={t("metrics.latency.caption")}
      />
    ) : (
      <p className="mx-quiet">{t("metrics.latency.none")}</p>
    );
  return (
    <Panel
      family={kind === "gateway" ? "streams" : "endpoints"}
      title={t("metrics.endpoint.title")}
      snap={snap}
      failed={q.isError}
      entity={e}
      absent={t("metrics.not_in_source.tokens")}
      quiet={!!e && e.observedSec > 0 && requests === 0}
      figs={[
        { label: t("metrics.m.rate_now"), value: <>{r === null ? "—" : rate(r)} <small>{t("metrics.unit.requests")}</small></> },
        { label: t("metrics.m.requests_hour"), value: count(requests) },
        { label: t("metrics.m.refused_hour"), value: count(refused), hot: refused > 0 },
        { label: t("metrics.m.errors_hour"), value: count(errors), hot: errors > 0 },
        { label: t("metrics.m.latency"), value: lat && lat.p50Sec !== null ? `${sec(lat.p50Sec)} · ${sec(lat.p95Sec)}` : "—" },
      ]}
      chart={
        e && snap ? (
          <MinuteBars
            layers={[
              { key: "ok", label: t("metrics.m.ok"), color: COLOR.ok, values: e.values.ok ?? [] },
              { key: "refused", label: t("metrics.m.refused"), color: COLOR.refused, values: e.values.refused ?? [] },
              { key: "error", label: t("metrics.m.errors"), color: COLOR.error, values: e.values.error ?? [] },
            ]}
            start={snap.window.start}
            label={t("metrics.endpoint.chart", { rate: r === null ? "—" : rate(r), hour: count(requests) })}
            caption={t("metrics.endpoint.caption")}
          />
        ) : null
      }
      latency={latency}
    />
  );
}
