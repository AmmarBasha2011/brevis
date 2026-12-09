import { Link, useParams } from "react-router";
import { ErrorText } from "../api/errors";
import { useData } from "../api/live";
import { useSession } from "../api/session";
import type { TokensList } from "../api/tokens";
import { useT } from "../i18n";
import { useCrumb } from "../shell/nav";
import { Empty, Page, PageHead, linkUnderline } from "../ui/kit";
import { TOPIC_TOKENS } from "../ui/metrics/hooks";
import { TokenPanel } from "../ui/metrics/tokens";

/** One token: who it is for and the last hour of its requests. Its writes stay on the list's menu. */
export default function TokenRoute() {
  const { t } = useT();
  const { operator } = useSession();
  const { id = "" } = useParams();
  const q = useData<TokensList>(["tokens"], "/api/tokens", { topic: TOPIC_TOKENS, enabled: !!operator });
  const tk = q.data?.tokens.find((x) => x.id === id);
  useCrumb(tk?.name ?? "");
  const back = (
    <Link to="/tokens" className={`mt-2 inline-block text-xs ${linkUnderline}`}>
      &larr; {t("tokens.title")}
    </Link>
  );
  if (!operator) return <Page><PageHead title={t("tokens.title")} /><Empty msg={t("error.tokens_need_login")} /></Page>;
  if (q.isError || (q.data && !tk))
    return <Page><div className="pt-3"><Empty msg={q.isError ? <ErrorText error={q.error} /> : t("error.not_found")}>{back}</Empty></div></Page>;
  const facts = tk ? [`${tk.kind} · ${tk.owner}`, tk.tenant, tk.scopes.join(", "), `${tk.prefix}…`].filter(Boolean) : [];
  return (
    <Page>
      <PageHead
        eyebrow={<>
          <Link to="/tokens" className="text-[0.75rem] text-muted hover:text-ink">&larr; {t("tokens.title")}</Link>
          {facts.map((x) => <span key={x} className="font-mono text-[0.75rem] text-ink-2">{x}</span>)}
          {tk?.revokedAt && <span className="text-[0.72rem] text-state-failed">{t("tokens.state.revoked")}</span>}
        </>}
        title={tk?.name ?? ""}
      />
      <div className="flex flex-col gap-3">{tk && <TokenPanel id={tk.id} kind={tk.kind} />}</div>
    </Page>
  );
}
