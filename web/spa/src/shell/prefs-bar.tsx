import type { MouseEvent } from "react";
import { useT } from "../i18n";
import { Icon } from "../ui/icon";
import { openDialog } from "./dialogs";
import { langs } from "./langs";
import { chooseLang, setTheme, useThemePref, type ThemePref } from "./prefs";

// The top bar's right side: the preferences that used to live in the account menu. The dropdowns are
// <details data-popover>, so the account menu's dismiss handler (Escape, a click elsewhere) closes them too.

const button =
  "flex h-8 cursor-pointer list-none items-center justify-center gap-1 rounded-card px-2 text-muted transition-colors hover:bg-surface-2 hover:text-ink";
const panel = "absolute top-full right-0 z-30 mt-1 rounded-card border border-line bg-surface py-1 shadow-warm";
const item =
  "flex w-full items-center gap-2.5 px-3 py-1.5 text-left text-[0.82rem] text-muted transition-colors hover:bg-surface-2 hover:text-ink";

const themeIcon: Record<ThemePref, string> = { auto: "monitor", light: "sun", dark: "moon" };

function ThemeMenu() {
  const { t } = useT();
  const pref = useThemePref();
  const close = (e: MouseEvent) => e.currentTarget.closest("details")?.removeAttribute("open");
  return (
    <details className="relative" data-popover>
      <summary className={button} aria-label={t("theme.label")} title={t("theme.label")}>
        <Icon name={themeIcon[pref]} className="h-4 w-4" />
      </summary>
      <div className={`${panel} w-36`} role="group" aria-label={t("theme.label")}>
        {(["auto", "light", "dark"] as ThemePref[]).map((p) => (
          <button
            key={p}
            type="button"
            aria-pressed={pref === p}
            onClick={(e) => {
              setTheme(p);
              close(e);
            }}
            className={`${item} aria-pressed:text-ink`}
          >
            <Icon name={themeIcon[p]} className="h-4 w-4" />
            {t(`theme.${p}`)}
          </button>
        ))}
      </div>
    </details>
  );
}

function LangMenu() {
  const { t, lang } = useT();
  const current = langs.find((l) => l.lang === lang);
  return (
    <details className="relative" data-popover>
      <summary className={button} aria-label={t("lang.label")} title={t("lang.label")}>
        <Icon name="globe" className="h-4 w-4" />
        <span className="font-mono text-[0.7rem]">{current?.code ?? lang}</span>
      </summary>
      <div data-lang-form className={`${panel} max-h-72 w-52 overflow-y-auto`}>
        {langs.map((l) => (
          <button
            key={l.lang}
            type="button"
            lang={l.lang}
            aria-current={l.lang === lang ? "true" : undefined}
            onClick={() => void chooseLang(l.lang)}
            className={`${item} justify-between aria-[current=true]:text-ink`}
          >
            <span>{l.name}</span>
            <span className="font-mono text-[0.7rem] text-faint">{l.code}</span>
          </button>
        ))}
      </div>
    </details>
  );
}

export function PrefsBar() {
  const { t } = useT();
  return (
    <div className="ml-auto flex shrink-0 items-center gap-0.5">
      <button type="button" className={button} aria-label={t("shortcuts.title")} title={t("shortcuts.tip")} onClick={() => openDialog("shortcuts")}>
        <Icon name="keyboard" className="h-4 w-4" />
      </button>
      <ThemeMenu />
      <LangMenu />
    </div>
  );
}
