package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	dom "brevis.sh/brevis/internal/domain/run"
	sch "brevis.sh/brevis/internal/domain/schedule"
	"brevis.sh/brevis/internal/infrastructure/postgres"
	"brevis.sh/brevis/internal/queue"
)

// Scheduler materializes slots into Runs and enqueues them.
//
// It CREATES runs and nothing else. Whoever executes is the Dispatcher, draining
// the queue -- §37 is explicit about not mixing the two responsibilities. In
// practice that means the Scheduler can go down without interrupting a single
// in-flight run, and the Dispatcher can go down without losing a single slot.
type Scheduler struct {
	schedules *postgres.ScheduleRepo
	workflows *postgres.WorkflowRepo
	runs      *postgres.RunRepo
	queue     *queue.Queue
	log       *slog.Logger

	interval    time.Duration
	maxPerCycle int

	// A lower priority than new work: a large backfill must not delay the
	// current operation.
	backfillPriority int
}

// SchedulerOptions parameterises the loop.
type SchedulerOptions struct {
	Interval    time.Duration
	MaxPerCycle int
}

func NewScheduler(a *postgres.ScheduleRepo, w *postgres.WorkflowRepo, r *postgres.RunRepo,
	f *queue.Queue, log *slog.Logger, o SchedulerOptions) *Scheduler {

	if o.Interval <= 0 {
		o.Interval = 10 * time.Second
	}
	if o.MaxPerCycle <= 0 {
		// A ceiling per schedule and per cycle: a workflow idle for months with
		// catchup=true would create thousands of runs at once and drown the
		// queue.
		o.MaxPerCycle = 100
	}
	return &Scheduler{
		schedules: a, workflows: w, runs: r, queue: f, log: log,
		interval: o.Interval, maxPerCycle: o.MaxPerCycle, backfillPriority: -10,
	}
}

// Run evaluates the schedules periodically until the context is canceled.
func (s *Scheduler) Run(ctx context.Context) error {
	tick := time.NewTicker(s.interval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if n, err := s.Cycle(ctx, time.Now()); err != nil {
				s.log.Error("scheduler cycle", "error", err)
			} else if n > 0 {
				s.log.Info("runs created", "count", n)
			}
		}
	}
}

// Ciclo evaluates every schedule once. Exported so it can be tested with a fixed
// instant, without waiting on a clock.
func (s *Scheduler) Cycle(ctx context.Context, now time.Time) (int, error) {
	schedules, err := s.schedules.Active(ctx)
	if err != nil {
		return 0, err
	}

	var created int
	for _, a := range schedules {
		n, err := s.materialize(ctx, a, now)
		if err != nil {
			// One schedule with an invalid cron must not stop the others from running.
			s.log.Error("materializing the schedule", "workflow", a.WorkflowSlug, "error", err)
			continue
		}
		created += n
	}

	// AND THEN THE LANDINGS, in the same cycle and on the same `now`. A
	// second loop with a clock of its own would be a second place for the
	// same race, and a test could no longer hold both still at once.
	//
	// Its failure does not fail the schedules': they are independent reasons
	// for a run to exist, and a subscription query that errors must not stop
	// a cron that works.
	n, err := s.landingCycle(ctx, now)
	if err != nil {
		s.log.Error("landing cycle", "error", err)
	}
	return created + n, nil
}

func (s *Scheduler) materialize(ctx context.Context, a sch.Schedule, now time.Time) (int, error) {
	// A schedule that has never been materialized needs a marker before
	// anything else.
	//
	// Without one, `Slots` starts from `agora` itself, and cron's next time is
	// always strictly in the future: the loop breaks on the first turn, nothing
	// is materialized, and because nothing is materialized the marker never
	// leaves NULL. The schedule stays stuck in that cycle forever -- which is
	// what left 18 workflows registered in dev without ONE automatic run,
	// including a `*/30`, with every run on the screen coming from a manual
	// trigger.
	//
	// Planting `agora` says what is meant: a schedule starts counting from when
	// it went live, and fires at the first time after that. Without running
	// anything this cycle -- the slot before registration is not ours.
	if a.LastSlot == nil {
		if err := s.schedules.AdvanceSlot(ctx, a.WorkflowSlug, now); err != nil {
			return 0, err
		}
		s.log.Info("schedule started", "workflow", a.WorkflowSlug,
			"cron", a.Cron, "first_slot_after", now.Format(time.RFC3339))
		return 0, nil
	}

	slots, truncated, err := a.Slots(now, s.maxPerCycle)
	if err != nil {
		return 0, err
	}
	if truncated {
		// Visible, not silent: truncating without warning makes it look as
		// though the gap was covered.
		s.log.Warn("slots truncated in this cycle", "workflow", a.WorkflowSlug,
			"limit", s.maxPerCycle, "note", "the rest is picked up in the next cycles")
	}
	if len(slots) == 0 {
		return 0, nil
	}

	def, err := s.workflows.Definition(ctx, a.WorkflowSlug)
	if err != nil {
		return 0, err
	}
	raw, err := json.Marshal(def)
	if err != nil {
		return 0, err
	}

	var created int
	for _, slot := range slots {
		// Scheduling uses the DEFAULTS: there is nobody to supply values at four
		// in the morning, and a cron that required params would never fire.
		defaults, err := def.Resolver(nil)
		if err != nil {
			return created, fmt.Errorf("default params of %q: %w", a.WorkflowSlug, err)
		}
		made, err := s.createAndEnqueue(ctx, a.WorkflowSlug, raw, slot,
			sch.TriggerSchedule, 0, defaults, def.MaxActive, def.Group)
		if err != nil {
			return created, err
		}
		if made {
			created++
		}

		// The marker advances at EVERY slot, and not at the end of the loop: if
		// the process dies midway, the slots already materialized are not
		// recreated.
		if err := s.schedules.AdvanceSlot(ctx, a.WorkflowSlug, slot); err != nil {
			return created, err
		}
	}
	return created, nil
}

// createAndEnqueue creates the Run and puts it in the queue.
//
// The idempotency key is `slug:trigger:slot`. It is what makes the scheduler
// safe across a restart: if it dies after creating the Run and before advancing
// the marker, the next attempt collides on the unique instead of duplicating --
// exactly §29's case.
//
// IT REPORTS WHETHER IT CREATED ONE. A collision is not an error and is not a
// creation either, and counting it as one made `runs created` over-report
// every time the scheduler restarted mid-slot. It matters more for a landing
// trigger, where a collision is the NORMAL outcome -- that is how ten
// landings in a window become one run -- so a count that could not tell them
// apart would report ten.
func (s *Scheduler) createAndEnqueue(ctx context.Context, slug string, def []byte,
	slot time.Time, trigger sch.TriggerType, priority int, params map[string]string,
	maxActive int, group string, targets ...string) (bool, error) {

	key := fmt.Sprintf("%s:%s:%s", slug, trigger, slot.UTC().Format(time.RFC3339))

	r, err := s.runs.Create(ctx, dom.Run{
		WorkflowSlug:   slug,
		IdempotencyKey: key,
		Definition:     def,
		TriggerType:    string(trigger),
		LogicalDate:    &slot,
		Params:         params,
		MaxActive:      maxActive,
		Group:          group,
		// Variadic and empty for every other trigger: a schedule, a backfill
		// and a click have no landing behind them, and the column stays NULL.
		TriggerTargets: targets,
	})
	if err != nil {
		if errors.Is(err, postgres.ErrAlreadyExists) {
			// Already materialized -- unless a previous attempt died before the
			// enqueue, in which case finishing it is the only thing that will.
			_, err := s.finish(ctx, key, priority)
			return false, err
		}
		return false, err
	}

	if err := s.runs.Transition(ctx, r.ID, dom.StatusQueued); err != nil {
		return false, err
	}
	return true, s.queue.Enqueue(ctx, r.ID, priority, time.Time{})
}

// finish completes a run a previous attempt created but never enqueued.
//
// The three statements of a run's birth are not one transaction, and a crash
// between them used to lose the slot for good: the next cycle collided on the
// idempotency key, called it "already materialized", and nothing enqueued it.
// Enqueue is ON CONFLICT DO NOTHING, so a concurrent scheduler finishing the
// same run is harmless. It returns the run's id, or uuid.Nil if there was
// nothing to finish.
func (s *Scheduler) finish(ctx context.Context, key string, priority int) (uuid.UUID, error) {
	id, status, found, err := s.runs.Stranded(ctx, key)
	if err != nil || !found {
		return uuid.Nil, err
	}
	if status == dom.StatusCreated {
		if err := s.runs.Transition(ctx, id, dom.StatusQueued); err != nil {
			return uuid.Nil, err
		}
	}
	return id, s.queue.Enqueue(ctx, id, priority, time.Time{})
}

// Trigger creates a manual Run and enqueues it now.
//
// A higher priority than scheduled work: whoever clicked is looking at the
// screen. A manual run has no `logical_date` -- it belongs to no slot (§12) --
// and the idempotency key uses the SECOND of the click, which makes two clicks
// in a row a single run rather than two.
//
// With a slot, the click runs that past slot of the schedule: still manual,
// but with the slot as its logical date, so its automatic params are the
// slot's. The key carries the slot AND the second of the click: the same slot
// can be run again, and two clicks in one second are still one run.
func (s *Scheduler) Trigger(ctx context.Context, slug string, now time.Time,
	params map[string]string, slot *time.Time) (uuid.UUID, error) {
	return s.TriggerBy(ctx, slug, now, params, slot, "")
}

// TriggerBy is Trigger with who asked, kept on the run (`triggered_by`) and
// shown in the events feed. It is not part of the idempotency key: two
// people clicking in the same second are still one run, the first one's.
func (s *Scheduler) TriggerBy(ctx context.Context, slug string, now time.Time,
	params map[string]string, slot *time.Time, actor string) (uuid.UUID, error) {
	def, err := s.workflows.Definition(ctx, slug)
	if err != nil {
		return uuid.Nil, fmt.Errorf("workflow %q: %w", slug, err)
	}
	raw, err := json.Marshal(def)
	if err != nil {
		return uuid.Nil, err
	}

	// Resolved against the DEFINITION: an invalid value or a param that does not
	// exist fails here, at the moment of the click, and not inside the pod half
	// an hour later.
	values, err := def.Resolver(params)
	if err != nil {
		return uuid.Nil, err
	}

	second := now.UTC().Truncate(time.Second).Format(time.RFC3339)
	// The params are part of the key: two clicks in one second with different
	// values are two requests, and only a repeat of the same one is a double click.
	if len(values) > 0 {
		enc, err := json.Marshal(values)
		if err != nil {
			return uuid.Nil, err
		}
		sum := sha256.Sum256(enc)
		second += ":" + hex.EncodeToString(sum[:4])
	}
	key := fmt.Sprintf("%s:%s:%s", slug, sch.TriggerManual, second)
	var logical *time.Time
	if slot != nil {
		if err := s.checkSlot(ctx, slug, *slot, now); err != nil {
			return uuid.Nil, err
		}
		utc := slot.UTC()
		logical = &utc
		key = fmt.Sprintf("%s:%s:%s:%s", slug, sch.TriggerManual, utc.Format(time.RFC3339), second)
	}

	r, err := s.runs.Create(ctx, dom.Run{
		WorkflowSlug:   slug,
		IdempotencyKey: key,
		Definition:     raw,
		TriggerType:    string(sch.TriggerManual),
		TriggeredBy:    actor,
		LogicalDate:    logical,
		Params:         values,
		MaxActive:      def.MaxActive,
		// The manual run joins the group like any other. #32 WAS a manual run:
		// the daily, clicked during a slot of the */15 it shares models with.
		Group: def.Group,
	})
	if err != nil {
		if errors.Is(err, postgres.ErrAlreadyExists) {
			// A repeated click within the same second -- or a click whose first
			// attempt died before the enqueue, which this one then finishes.
			return s.finish(ctx, key, 10)
		}
		return uuid.Nil, err
	}
	if err := s.runs.Transition(ctx, r.ID, dom.StatusQueued); err != nil {
		return uuid.Nil, err
	}
	return r.ID, s.queue.Enqueue(ctx, r.ID, 10, time.Time{})
}

// checkSlot is whether `slot` is a past slot of the workflow's schedule,
// active or paused. A slot the cron never fires is refused with the nearest
// one before it, in UTC and in the schedule's zone: a time typed in the wrong
// zone is hours off, and the right one is what the operator needs to see.
func (s *Scheduler) checkSlot(ctx context.Context, slug string, slot, now time.Time) error {
	a, ok, err := s.schedules.Of(ctx, slug)
	if err != nil {
		return err
	}
	if !ok {
		return &sch.SlotError{Code: sch.SlotNoSchedule, Workflow: slug}
	}
	cronSched, loc, err := a.Parse()
	if err != nil {
		return err
	}
	if slot.After(now) {
		return &sch.SlotError{Code: sch.SlotInFuture, Slot: slot}
	}
	if cronSched.Next(slot.In(loc).Add(-time.Second)).Equal(slot) {
		return nil
	}
	e := &sch.SlotError{Code: sch.SlotNotOnCron, Slot: slot, Cron: a.Cron, Zone: loc.String()}
	if prev, found := slotBefore(cronSched, loc, slot); found {
		e.Nearest = prev
	}
	return e
}

// slotBefore is the cron's last fire before `t`. A cron only says what comes
// next, so it walks forward from a window behind `t`, widening the window
// until a fire falls in it: an hourly finds one in the first, a yearly in the
// last.
func slotBefore(c interface{ Next(time.Time) time.Time }, loc *time.Location, t time.Time) (time.Time, bool) {
	for _, back := range []time.Duration{time.Hour, 25 * time.Hour, 32 * 24 * time.Hour, 367 * 24 * time.Hour, 5 * 367 * 24 * time.Hour} {
		var last time.Time
		for f := c.Next(t.Add(-back).In(loc)); !f.IsZero() && f.Before(t); f = c.Next(f) {
			last = f
		}
		if !last.IsZero() {
			return last, true
		}
	}
	return time.Time{}, false
}

// Backfill materializes the slots of a past interval.
//
// It enters the queue like any other run, honoring concurrency and priority --
// §12 is explicit about that. The negative priority makes a backfill give way to
// current work instead of competing with it.
// Backfilled is what a backfill did, and it carries two numbers because one
// cannot be read.
//
// `N run(s) queued` is correct and ambiguous: zero is what an interval that
// is already done reports, and also what wrong dates report, and also what a
// cron that never fires in the range reports. Only one of those means "this
// is finished", and the operator cannot tell which they got. The slot count
// is the context that separates them, and the scheduler is the only thing
// that knows it.
type Backfilled struct {
	// Slots is how many times the cron fires inside the interval.
	Slots int

	// Created is how many of those became runs. It is smaller than Slots
	// whenever a slot already had one, which is the deduplication working.
	Created int
}

// Existing is how many slots already had a run.
func (b Backfilled) Existing() int { return b.Slots - b.Created }

// maxBackfillSlots stops `--from 2020-01-01` on a minute cron from queueing a million runs by accident.
// Slots are idempotent, so splitting a larger range into several calls loses nothing.
var maxBackfillSlots = 50_000

func (s *Scheduler) Backfill(ctx context.Context, slug string, from, until time.Time,
	params map[string]string) (Backfilled, error) {
	schedules, err := s.schedules.Active(ctx)
	if err != nil {
		return Backfilled{}, err
	}

	var target *sch.Schedule
	for i := range schedules {
		if schedules[i].WorkflowSlug == slug {
			target = &schedules[i]
			break
		}
	}
	if target == nil {
		return Backfilled{}, fmt.Errorf("workflow %q has no active schedule", slug)
	}

	cronSched, loc, err := target.Parse()
	if err != nil {
		return Backfilled{}, err
	}

	def, err := s.workflows.Definition(ctx, slug)
	if err != nil {
		return Backfilled{}, err
	}
	raw, err := json.Marshal(def)
	if err != nil {
		return Backfilled{}, err
	}

	// The params apply to EVERY slot in the interval. That is backfill's use
	// case: "reprocess the whole of January with load_full=true".
	values, err := def.Resolver(params)
	if err != nil {
		return Backfilled{}, err
	}

	// An instant BEFORE `de`, so a slot exactly at `de` is included: `Next(t)`
	// returns the next one strictly after `t`, so starting at `de` would exclude
	// the 00:00 slot in a full-day backfill.
	var out Backfilled
	for cursor := from.In(loc).Add(-time.Nanosecond); ; {
		next := cronSched.Next(cursor)
		if next.After(until) {
			break
		}
		// COUNTED BEFORE IT IS CREATED. A slot the cron fired is a slot
		// whether or not it became a run, which is the whole point of
		// carrying both numbers.
		if out.Slots >= maxBackfillSlots {
			return out, fmt.Errorf("a backfill is capped at %d slots; narrow the range and run it again (the slots already made are kept)", maxBackfillSlots)
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
		out.Slots++
		made, err := s.createAndEnqueue(ctx, slug, raw, next,
			sch.TriggerBackfill, s.backfillPriority, values, def.MaxActive, def.Group)
		if err != nil {
			return out, err
		}
		if made {
			out.Created++
		}
		cursor = next
	}

	// A backfill does NOT touch last_slot: it fills the past, and advancing
	// the marker would make the scheduler skip future slots that have not
	// happened yet.
	return out, nil
}
