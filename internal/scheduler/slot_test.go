package scheduler_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	dom "brevis.sh/brevis/internal/domain/run"
	wf "brevis.sh/brevis/internal/domain/workflow"
	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/internal/queue"
	"brevis.sh/brevis/internal/scheduler"
)

func at(t time.Time) *time.Time { return &t }

// A PAST SLOT, RUN BY HAND: the run is manual, its logical date is the slot,
// and its automatic params are that slot's -- the same run the schedule made
// that night, without a backfill.
func TestATriggerForAPastSlotRunsThatSlot(t *testing.T) {
	s, runs, _, _ := build(t, "0 4 * * *", false)
	ctx := context.Background()
	slot := inUTC("2026-10-27T04:00:00Z")
	now := inUTC("2026-10-29T15:20:07Z")

	id, err := s.Trigger(ctx, "daily", now, nil, at(slot))
	if err != nil {
		t.Fatal(err)
	}
	r, err := runs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.TriggerType != "manual" {
		t.Errorf("trigger = %q, want manual", r.TriggerType)
	}
	if r.LogicalDate == nil || !r.LogicalDate.Equal(slot) {
		t.Errorf("logical date = %v, want the slot %s", r.LogicalDate, slot)
	}
	if want := "daily:manual:2026-10-27T04:00:00Z:2026-10-29T15:20:07Z"; r.IdempotencyKey != want {
		t.Errorf("key = %q, want %q", r.IdempotencyKey, want)
	}

	if err := runs.Transition(ctx, id, dom.StatusRunning); err != nil {
		t.Fatal(err)
	}
	auto, err := runs.RecordAuto(ctx, id, func(slot time.Time) (time.Time, time.Time) {
		return slot.Add(-24 * time.Hour), slot
	})
	if err != nil {
		t.Fatal(err)
	}
	if !auto.AdjustedAt.Equal(slot) || auto.Date != "2026-10-27" {
		t.Errorf("auto params = %s / %s, want the slot's", auto.AdjustedAt, auto.Date)
	}
}

// THE SAME SLOT CAN BE RUN AGAIN, and two clicks in one second are still one.
func TestTheSameSlotRunsAgainButNotTwiceInASecond(t *testing.T) {
	s, _, _, _ := build(t, "0 4 * * *", false)
	ctx := context.Background()
	slot := inUTC("2026-10-27T04:00:00Z")

	first, err := s.Trigger(ctx, "daily", inUTC("2026-10-29T15:20:07Z"), nil, at(slot))
	if err != nil || first == uuid.Nil {
		t.Fatalf("first = %v, %v", first, err)
	}
	again, err := s.Trigger(ctx, "daily", inUTC("2026-10-29T15:20:07.600Z"), nil, at(slot))
	if err != nil || again != uuid.Nil {
		t.Errorf("a second click in the same second = %v, %v, want nothing", again, err)
	}
	later, err := s.Trigger(ctx, "daily", inUTC("2026-10-29T15:31:00Z"), nil, at(slot))
	if err != nil || later == uuid.Nil || later == first {
		t.Errorf("the same slot later = %v, %v, want a new run", later, err)
	}
}

// A SLOT THE SCHEDULE NEVER FIRES IS REFUSED, and the refusal says the slot
// that would be right: the nearest one before it.
func TestASlotOffTheCronIsRefusedWithTheNearest(t *testing.T) {
	s, _, _, _ := build(t, "0 4 * * *", false)
	_, err := s.Trigger(context.Background(), "daily", inUTC("2026-10-29T15:00:00Z"), nil,
		at(inUTC("2026-10-28T05:30:00Z")))
	if err == nil {
		t.Fatal("a slot off the cron was accepted")
	}
	for _, want := range []string{"0 4 * * *", "2026-10-28 04:00 UTC"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal %q does not say %q", err, want)
		}
	}
}

func TestASlotInTheFutureIsRefused(t *testing.T) {
	s, _, _, _ := build(t, "0 4 * * *", false)
	_, err := s.Trigger(context.Background(), "daily", inUTC("2026-10-29T15:00:00Z"), nil,
		at(inUTC("2026-10-30T04:00:00Z")))
	if err == nil || !strings.Contains(err.Error(), "future") {
		t.Errorf("a future slot: %v", err)
	}
}

func TestASlotOfAWorkflowWithNoScheduleIsRefused(t *testing.T) {
	s, _, _, _ := build(t, "", false)
	_, err := s.Trigger(context.Background(), "daily", inUTC("2026-10-29T15:00:00Z"), nil,
		at(inUTC("2026-10-28T04:00:00Z")))
	if err == nil || !strings.Contains(err.Error(), "no schedule") {
		t.Errorf("a slot with no schedule: %v", err)
	}
}

// A PAUSED SCHEDULE STILL HAS ITS SLOTS: pausing stops the next ones, and
// rerunning a past one is exactly what somebody does while it is paused.
func TestAPausedScheduleStillTakesAPastSlot(t *testing.T) {
	s, _, _, pool := build(t, "0 4 * * *", false)
	if _, err := pool.Exec(context.Background(),
		`UPDATE schedules SET active = false WHERE workflow_slug = 'daily'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Trigger(context.Background(), "daily", inUTC("2026-10-29T15:00:00Z"), nil,
		at(inUTC("2026-10-28T04:00:00Z"))); err != nil {
		t.Errorf("a past slot of a paused schedule: %v", err)
	}
}

// THE CRON IS READ IN THE SCHEDULE'S ZONE: 04:00 in São Paulo is 07:00 UTC,
// and the refusal says the nearest slot both ways.
func TestASlotIsReadInTheSchedulesZone(t *testing.T) {
	s, _, _, pool := build(t, "0 4 * * *", false)
	if _, err := pool.Exec(context.Background(),
		`UPDATE schedules SET timezone = 'America/Sao_Paulo' WHERE workflow_slug = 'daily'`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := inUTC("2026-10-29T15:00:00Z")
	if _, err := s.Trigger(ctx, "daily", now, nil, at(inUTC("2026-10-28T07:00:00Z"))); err != nil {
		t.Errorf("04:00 in São Paulo: %v", err)
	}
	_, err := s.Trigger(ctx, "daily", now, nil, at(inUTC("2026-10-28T04:00:00Z")))
	if err == nil {
		t.Fatal("04:00 UTC was accepted for a São Paulo schedule")
	}
	for _, want := range []string{"2026-10-27 07:00 UTC", "2026-10-27 04:00 America/Sao_Paulo"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal %q does not say %q", err, want)
		}
	}
}

// WITH NO SLOT NOTHING CHANGES: a click is a run of no slot.
func TestATriggerWithNoSlotHasNoLogicalDate(t *testing.T) {
	s, runs, _, _ := build(t, "0 4 * * *", false)
	ctx := context.Background()
	id, err := s.Trigger(ctx, "daily", inUTC("2026-10-29T15:20:07Z"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := runs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.LogicalDate != nil || r.IdempotencyKey != "daily:manual:2026-10-29T15:20:07Z" {
		t.Errorf("logical date = %v, key = %q", r.LogicalDate, r.IdempotencyKey)
	}
}

// Two clicks in the same second with different params are two requests: the
// second must not come back as the first one's run.
func TestTwoTriggersInOneSecondWithDifferentParamsAreTwoRuns(t *testing.T) {
	_, _, _, pool := build(t, "0 4 * * *", false)
	ctx := context.Background()
	var project uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM projects WHERE slug = 'p'`).Scan(&project); err != nil {
		t.Fatal(err)
	}
	wRepo := postgres.NewWorkflowRepo(pool)
	if err := wRepo.Publish(ctx, wf.Workflow{
		Slug: "tuned", Name: "tuned", Kind: wf.KindChain,
		Params: []wf.Param{{Name: "mode", Type: wf.ParamString, Default: "a"}},
		Nodes:  []wf.Node{{ID: "a", Run: "echo ok"}},
	}, project, "test"); err != nil {
		t.Fatal(err)
	}
	s := scheduler.NewScheduler(postgres.NewScheduleRepo(pool), wRepo, postgres.NewRunRepo(pool),
		queue.New(pool.Pool), noLog(), scheduler.SchedulerOptions{})
	now := inUTC("2026-10-29T15:20:07Z")
	first, err := s.Trigger(ctx, "tuned", now, map[string]string{"mode": "b"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Trigger(ctx, "tuned", now, map[string]string{"mode": "c"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Trigger(ctx, "tuned", now, map[string]string{"mode": "b"}, nil); err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Error("different params in the same second returned the same run")
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE workflow_slug = 'tuned'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("%d runs, want 2: the repeated click with the same params is a double click", n)
	}
}

// A RUN KEEPS WHO ASKED FOR IT: the console's user or an mcp token. Who asked
// is not part of the key: two callers in the same second are one run, the
// first one's, and the second is told it folded.
func TestATriggerKeepsWhoAsked(t *testing.T) {
	s, runs, _, _ := build(t, "0 4 * * *", false)
	ctx := context.Background()
	now := inUTC("2026-10-29T15:20:07Z")
	id, err := s.TriggerBy(ctx, "daily", now, nil, nil, "mcp:analyst")
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.TriggerBy(ctx, "daily", now, nil, nil, "ana")
	if err != nil {
		t.Fatal(err)
	}
	r, err := runs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// uuid.Nil is the scheduler's "this folded into a run already made".
	if r.TriggeredBy != "mcp:analyst" || again != uuid.Nil {
		t.Errorf("triggered by %q, the second caller got %s; want the token's run, and no run of its own", r.TriggeredBy, again)
	}
	plain, err := s.Trigger(ctx, "daily", now.Add(time.Minute), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := runs.Get(ctx, plain); r.TriggeredBy != "" {
		t.Errorf("a trigger with nobody named = %q", r.TriggeredBy)
	}
}
