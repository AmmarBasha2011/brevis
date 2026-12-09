package config

import (
	"brevis.sh/brevis/internal/metrics"
	"os"

	"brevis.sh/brevis/internal/auth"
	"strings"
	"testing"
	"time"
)

func TestLoadRequiresDatabaseURL(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "")

	if _, err := Load(); err == nil {
		t.Fatal("expected an error when BREVIS_DATABASE_URL is missing; the process must not start with no database")
	}
}

func TestLoadAppliesTheDefaults(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "postgres://u:p@localhost:5432/db")
	t.Setenv("BREVIS_ENV", "")

	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Env != "production" {
		t.Errorf("Env = %q, wanted production", c.Env)
	}
	if c.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, wanted :8080", c.HTTPAddr)
	}
	if c.ShutdownTimeout != 15*time.Second {
		t.Errorf("ShutdownTimeout = %v, wanted 15s", c.ShutdownTimeout)
	}
}

func TestLoadRejectsAnInvalidTimeout(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "postgres://u:p@localhost:5432/db")
	t.Setenv("BREVIS_SHUTDOWN_TIMEOUT_SECONDS", "quinze")

	if _, err := Load(); err == nil {
		t.Fatal("expected an error on a non-numeric timeout, rather than falling back to the default in silence")
	}
}

// The bug the user saw: the compose had GOOGLE_PROJECT_ID in the scheduler's
// environment, but dbt inside the task got "Env var required but not provided".
// The task does not inherit the environment -- what it needs is declared.
func TestTheTasksEnvironmentPassesOnWhatWasDeclared(t *testing.T) {
	t.Setenv("GOOGLE_PROJECT_ID", "acme-dev")
	t.Setenv("STAGE", "local")
	t.Setenv("BREVIS_DATABASE_URL", "postgres://brevis:password@db/brevis")

	env := TasksEnvironment([]string{"GOOGLE_PROJECT_ID", "STAGE"})

	if env["GOOGLE_PROJECT_ID"] != "acme-dev" || env["STAGE"] != "local" {
		t.Errorf("it did not pass on what was declared: %v", env)
	}
	if _, leaked := env["BREVIS_DATABASE_URL"]; leaked {
		t.Error("the database credential reached the task")
	}
	if env["PATH"] == "" {
		t.Error("with no PATH no command resolves")
	}
}

// Inheriting by default would hand the database credential to every step of
// every pipeline -- a workflow is an arbitrary command written by somebody
// else.
func TestWithNoDeclarationOnlyPathAndHome(t *testing.T) {
	t.Setenv("ANY_SECRET", "must-not-leak")
	env := TasksEnvironment(nil)
	if len(env) != 2 {
		t.Errorf("environment = %v, want only PATH and HOME", env)
	}
}

func TestALiteralValueAndAMissingVariable(t *testing.T) {
	_ = os.Unsetenv("DOES_NOT_EXIST")
	env := TasksEnvironment([]string{"STAGE=prod", "DOES_NOT_EXIST"})

	if env["STAGE"] != "prod" {
		t.Errorf("the literal was not applied: %v", env)
	}
	// Absent does not become an empty string: `GOOGLE_PROJECT_ID=""` would make
	// dbt fail later, with a worse message than the missing-variable one.
	if _, exists := env["DOES_NOT_EXIST"]; exists {
		t.Error("a missing variable became an empty string")
	}
}

// The wildcard exists for whoever needs it; the exception exists because the
// orchestrator's configuration is never the task's business.
func TestTheWildcardDoesNotCarryBrevisOwnVariables(t *testing.T) {
	t.Setenv("MY_VAR", "value")
	t.Setenv("BREVIS_DATABASE_URL", "postgres://brevis:password@db/brevis")
	t.Setenv("BREVIS_BRAND_FILE", "/etc/brevis/brand.yaml")

	env := TasksEnvironment([]string{"*"})

	if env["MY_VAR"] != "value" {
		t.Error("the wildcard should pass the common variables through")
	}
	for k := range env {
		if strings.HasPrefix(k, "BREVIS_") {
			t.Errorf("the wildcard carried %s into the task", k)
		}
	}
}

// A field declared in the struct but never filled compiles and goes unnoticed --
// which is what happened with the webhook: the variable was in the container, the
// binary was the new one, and the alert simply did not go out. This test ties the
// environment to the field.
func TestLoadReadsTheEnvironmentForEveryField(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "postgres://x/y")
	t.Setenv("BREVIS_ENV", "local")
	t.Setenv("BREVIS_SLACK_WEBHOOK", "https://hooks.slack.com/services/abc")
	t.Setenv("BREVIS_UI_URL", "https://brevis.example.com")
	t.Setenv("BREVIS_TASK_ENV", "GOOGLE_PROJECT_ID,STAGE")
	t.Setenv("BREVIS_POD_SERVICE_ACCOUNT", "brevis-task")
	t.Setenv("BREVIS_POD_TOLERATIONS", "kubernetes.io/arch=arm64:NoSchedule")
	t.Setenv("BREVIS_MCP_FILE", "/etc/brevis/mcp.yml")

	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.MCPFile != "/etc/brevis/mcp.yml" {
		t.Errorf("MCPFile = %q", c.MCPFile)
	}
	if c.SlackWebhook != "https://hooks.slack.com/services/abc" {
		t.Errorf("SlackWebhook = %q", c.SlackWebhook)
	}
	if c.UIURL != "https://brevis.example.com" {
		t.Errorf("UIURL = %q", c.UIURL)
	}
	if len(c.TaskEnv) != 2 {
		t.Errorf("TaskEnv = %v", c.TaskEnv)
	}
	if c.Pods.ServiceAccount != "brevis-task" {
		t.Errorf("ServiceAccount = %q", c.Pods.ServiceAccount)
	}
	if len(c.Pods.Tolerations) != 1 || c.Pods.Tolerations[0].Effect != "NoSchedule" {
		t.Errorf("Toleracoes = %+v", c.Pods.Tolerations)
	}
}

// Outside local, starting with no credential is refused. The interface fires
// pipelines that write into the data warehouse; open on the internet it is a
// remote control for the warehouse. A warning in the log would not do -- nobody
// reads the log of a process that
// works.
func TestOutsideLocalACredentialIsRequired(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "postgres://x/y")
	t.Setenv("BREVIS_ENV", "prod")

	c0, err := Load()
	if err != nil {
		t.Fatalf("Load must not need a credential (migrate, publish... use it): %v", err)
	}
	if c0.RequireConsoleCredential() == nil {
		t.Fatal("BREVIS_ENV=prod started with no credential")
	}

	h, err := auth.GenerateHash("long-test-password")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BREVIS_AUTH_USER", "operator")
	t.Setenv("BREVIS_AUTH_PASSWORD_HASH", h)
	t.Setenv("BREVIS_AUTH_SECRET", "a-test-secret-with-more-than-32-bytes")

	c, err := Load()
	if err != nil {
		t.Fatalf("with a complete credential it should start: %v", err)
	}
	if !c.Auth.Enabled() {
		t.Error("the credential did not reach the Config")
	}
}

// Forgetting BREVIS_ENV must fail closed: unset is production, so a deploy
// that also forgot the credential does not come up as an open console on every
// interface. The message says how to get out for development.
func TestUnsetEnvIsProductionAndRefusesWithoutCredential(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "postgres://x/y")
	t.Setenv("BREVIS_ENV", "")
	c, err := Load()
	if err != nil {
		t.Fatalf("Load must not need a credential: %v", err)
	}
	err = c.RequireConsoleCredential()
	if err == nil {
		t.Fatal("an unset BREVIS_ENV started with no credential")
	}
	for _, want := range []string{"BREVIS_ENV=production", "BREVIS_AUTH_USER", "BREVIS_ENV=local"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// In local the interface may stay open: there the server listens on the
// developer's own machine, and asking for a password on every `make up` would
// push the team into switching
// authentication off for good.
func TestLocalStartsWithNoCredential(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "postgres://x/y")
	t.Setenv("BREVIS_ENV", "local")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RequireConsoleCredential(); err != nil {
		t.Fatalf("local should start with no credential: %v", err)
	}
}

// The four variables renamed on 2026-09-10 accept both names.
//
// This is the test that has to exist for the rename to be safe. Outside `local`
// the engine refuses to boot without a credential, so an installation that had
// BREVIS_AUTH_USUARIO set and got only the new name read would CrashLoopBackOff
// on a rollout that changed nothing else -- and the manifest that was correct
// yesterday is what the error would blame.
func TestTheRenamedVariablesAcceptTheOldNameToo(t *testing.T) {
	h, err := auth.GenerateHash("a-long-enough-test-password")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("the old names alone still boot", func(t *testing.T) {
		t.Setenv("BREVIS_DATABASE_URL", "postgres://x/y")
		t.Setenv("BREVIS_ENV", "prod")
		t.Setenv("BREVIS_AUTH_USUARIO", "operator")
		t.Setenv("BREVIS_AUTH_SENHA_HASH", h)
		t.Setenv("BREVIS_AUTH_SEGREDO", "a-test-secret-with-more-than-32-bytes")
		t.Setenv("BREVIS_POD_MANTER_EM_FALHA", "true")

		c, err := Load()
		if err != nil {
			t.Fatalf("an installation on the old names stopped booting: %v", err)
		}
		if !c.Auth.Enabled() {
			t.Error("the credential did not reach the Config through the old names")
		}
		if !c.Pods.KeepOnFailure {
			t.Error("BREVIS_POD_MANTER_EM_FALHA no longer reaches KeepOnFailure")
		}
	})

	t.Run("the new name wins when both are set", func(t *testing.T) {
		t.Setenv("BREVIS_DATABASE_URL", "postgres://x/y")
		t.Setenv("BREVIS_ENV", "prod")
		t.Setenv("BREVIS_AUTH_USUARIO", "old")
		t.Setenv("BREVIS_AUTH_USER", "new")
		t.Setenv("BREVIS_AUTH_SENHA_HASH", h)
		t.Setenv("BREVIS_AUTH_SEGREDO", "a-test-secret-with-more-than-32-bytes")

		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		// Which one wins decides what a migration looks like: an operator adds
		// the new name, deploys, and removes the old one later. If the old name
		// won, that middle step would silently keep the old value.
		if c.Auth.User != "new" {
			t.Errorf("Auth.User = %q, want the new name to win", c.Auth.User)
		}
	})

	t.Run("neither set leaves it empty", func(t *testing.T) {
		t.Setenv("BREVIS_DATABASE_URL", "postgres://x/y")
		t.Setenv("BREVIS_ENV", "local")

		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.Auth.User != "" || c.Pods.KeepOnFailure {
			t.Error("a variable nobody set came back with a value")
		}
	})
}

// #125: a host: step is handed over on a shutdown unless the installation
// says otherwise -- on by default, `off` for #122's cancel. Anything else
// refuses to start: a typo must not quietly pick one for you.
func TestHostHandoverIsOnUnlessTurnedOff(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "postgres://u:p@localhost:5432/db")
	t.Setenv("BREVIS_ENV", "local")
	for value, want := range map[string]bool{"": true, "on": true, "off": false} {
		t.Setenv("BREVIS_HOST_HANDOVER", value)
		c, err := Load()
		if err != nil {
			t.Fatalf("BREVIS_HOST_HANDOVER=%q: %v", value, err)
		}
		if c.HostHandover != want {
			t.Errorf("BREVIS_HOST_HANDOVER=%q gives %v, wanted %v", value, c.HostHandover, want)
		}
	}

	t.Setenv("BREVIS_HOST_HANDOVER", "false")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "BREVIS_HOST_HANDOVER") {
		t.Errorf("BREVIS_HOST_HANDOVER=false loaded (%v); wanted a refusal naming the variable", err)
	}
}

func TestLoadPoolAndRetentionSettings(t *testing.T) {
	t.Setenv("BREVIS_ENV", "local") // an unset one is production, which wants a credential
	t.Setenv("BREVIS_DATABASE_URL", "postgres://u:p@localhost:5432/db")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DBMaxConns != 0 || c.ConsoleStatementTimeout != 0 ||
		c.RetentionTrimAfter != 0 || c.RetentionPurgeAfter != 0 || c.RetentionInterval != 24*time.Hour {
		t.Errorf("defaults changed: %+v", c)
	}

	t.Setenv("BREVIS_DB_MAX_CONNS", "20")
	t.Setenv("BREVIS_CONSOLE_STATEMENT_TIMEOUT_SECONDS", "30")
	t.Setenv("BREVIS_RETENTION_TRIM_DAYS", "30")
	t.Setenv("BREVIS_RETENTION_PURGE_DAYS", "365")
	t.Setenv("BREVIS_RETENTION_INTERVAL_HOURS", "6")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DBMaxConns != 20 || c.ConsoleStatementTimeout != 30*time.Second ||
		c.RetentionTrimAfter != 30*24*time.Hour || c.RetentionPurgeAfter != 365*24*time.Hour ||
		c.RetentionInterval != 6*time.Hour {
		t.Errorf("parsed wrong: %+v", c)
	}
}

func TestLoadRejectsBadPoolAndRetentionSettings(t *testing.T) {
	// The variable each case's error must name.
	want := map[string]string{
		"max conns not a number": "DB_MAX_CONNS",
		"negative timeout":       "CONSOLE_STATEMENT_TIMEOUT_SECONDS",
		"purge before trim":      "RETENTION_PURGE_DAYS",
		"purge without trim":     "RETENTION_PURGE_DAYS",
		"zero interval":          "RETENTION_INTERVAL_HOURS",
	}
	for name, env := range map[string]map[string]string{
		"max conns not a number": {"BREVIS_DB_MAX_CONNS": "many"},
		"negative timeout":       {"BREVIS_CONSOLE_STATEMENT_TIMEOUT_SECONDS": "-1"},
		"purge before trim":      {"BREVIS_RETENTION_TRIM_DAYS": "30", "BREVIS_RETENTION_PURGE_DAYS": "7"},
		"purge without trim":     {"BREVIS_RETENTION_PURGE_DAYS": "7"},
		"zero interval":          {"BREVIS_RETENTION_TRIM_DAYS": "30", "BREVIS_RETENTION_INTERVAL_HOURS": "0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("BREVIS_DATABASE_URL", "postgres://u:p@localhost:5432/db")
			t.Setenv("BREVIS_ENV", "local") // else the missing-credential error passes every case
			for k, v := range env {
				t.Setenv(k, v)
			}
			_, err := Load()
			if err == nil {
				t.Fatal("loaded; wanted a boot error")
			}
			if !strings.Contains(err.Error(), "BREVIS_"+want[name]) {
				t.Errorf("error %q does not name BREVIS_%s", err, want[name])
			}
		})
	}
}

func TestTheMetricsScrapeIntervalIsBounded(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "postgres://u:p@localhost:5432/db")
	t.Setenv("BREVIS_METRICS_SCRAPE_INTERVAL", "")
	c, err := Load()
	if err != nil || c.MetricsScrapeInterval != 0 {
		t.Fatalf("nothing set must mean the default: %+v %v", c, err)
	}
	t.Setenv("BREVIS_METRICS_SCRAPE_INTERVAL", "10s")
	if c, err = Load(); err != nil || c.MetricsScrapeInterval != 10*time.Second {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []string{"fast", "0s", "500ms", "2h", "-5s"} {
		t.Setenv("BREVIS_METRICS_SCRAPE_INTERVAL", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "BREVIS_METRICS_SCRAPE_INTERVAL") {
			t.Errorf("%q accepted: %v", bad, err)
		}
	}
}

func TestTheMetricsRetentionDefaultsAndIsBounded(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "postgres://u:p@localhost:5432/db")
	t.Setenv("BREVIS_RETENTION_METRICS_HOURS", "")
	c, err := Load()
	if err != nil || c.RetentionMetrics != 3*time.Hour {
		t.Fatalf("unset must mean the default, three hours: %v %v", c.RetentionMetrics, err)
	}
	// The floor is what the console reads; if that window grows, so must this.
	if time.Duration(metrics.Retention)*time.Minute > time.Duration(MetricsRetentionMinHours)*time.Hour {
		t.Fatalf("the retention floor (%dh) is shorter than the window the console reads (%d min)", MetricsRetentionMinHours, metrics.Retention)
	}
	for in, want := range map[string]time.Duration{"0": 3 * time.Hour, "3": 3 * time.Hour, "24": 24 * time.Hour, "720": 720 * time.Hour} {
		t.Setenv("BREVIS_RETENTION_METRICS_HOURS", in)
		if c, err := Load(); err != nil || c.RetentionMetrics != want {
			t.Errorf("%s: %v %v", in, c.RetentionMetrics, err)
		}
	}
	for _, bad := range []string{"1", "2", "721", "-5", "soon"} {
		t.Setenv("BREVIS_RETENTION_METRICS_HOURS", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "BREVIS_RETENTION_METRICS_HOURS") {
			t.Errorf("%q accepted: %v", bad, err)
		}
	}
}

func TestLoadRefusesAShortInternalTokenWithoutQuotingIt(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "postgres://u:p@localhost:5432/db")
	t.Setenv("BREVIS_INTERNAL_TOKEN", "too-short-secret")
	_, err := Load()
	if err == nil || strings.Contains(err.Error(), "too-short-secret") || !strings.Contains(err.Error(), "BREVIS_INTERNAL_TOKEN") {
		t.Fatalf("a 16-char internal token: err = %v", err)
	}
	t.Setenv("BREVIS_INTERNAL_TOKEN", strings.Repeat("k", 32))
	if c, err := Load(); err != nil || c.InternalToken != strings.Repeat("k", 32) {
		t.Fatalf("a 32-char internal token: %v", err)
	}
	t.Setenv("BREVIS_INTERNAL_TOKEN", "")
	if c, err := Load(); err != nil || c.InternalToken != "" {
		t.Fatalf("unset must stay off: %v", err)
	}
}

func TestLoadRefusesAnInternalTokenWithSurroundingWhitespace(t *testing.T) {
	t.Setenv("BREVIS_DATABASE_URL", "postgres://u:p@localhost:5432/db")
	for _, v := range []string{strings.Repeat("k", 40) + "\n", " " + strings.Repeat("k", 40), "\t" + strings.Repeat("k", 40) + " "} {
		t.Setenv("BREVIS_INTERNAL_TOKEN", v)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "whitespace") || strings.Contains(err.Error(), "kkkk") {
			t.Errorf("token %q: err = %v", "<redacted>", err)
		}
	}
}
