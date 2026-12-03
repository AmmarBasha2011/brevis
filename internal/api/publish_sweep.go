package api

import (
	"context"
	"log/slog"
	"time"

	"brevis.sh/brevis/internal/infrastructure/postgres"
)

// SilentSweeper finds and removes the services with no sign of life.
type SilentSweeper interface {
	Watch(ctx context.Context) (since time.Time, err error)
	Silent(ctx context.Context, after time.Duration, since time.Time) ([]postgres.SilentService, error)
	Watched(ctx context.Context) (int, error)
	Unpublish(ctx context.Context, kind, owner, actor string) error
}

// sweepEvery is how often the engine looks: removal is a matter of hours,
// and the query is one GROUP BY.
const sweepEvery = 5 * time.Minute

// SweepSilent unpublishes, every few minutes, each service with no sign of
// life for `after`: a gateway or an API that was turned off leaves the
// console and the OpenAPI document by itself, as it entered. Run it in ONE
// engine process at a time (postgres.SweepLockKey).
//
// NEVER ON A SERVICE'S OWN WORD: a replica that stops cannot know it is the
// last, and a shutdown that unpublished would empty the console on every
// rollout. Silence is the signal, and it is guarded three ways (see Silent
// and sweepOnce): the engine's own outage does not count, nothing is removed
// while nobody shows a sign of life, and nothing while more than half of the
// services look gone at once -- that is an incident, not a decommission.
//
// A service removed by mistake comes back on its next sync: the sync asks a
// service the console does not hold to publish, and it does.
func SweepSilent(ctx context.Context, s SilentSweeper, after time.Duration, log *slog.Logger) {
	if after <= 0 {
		return
	}
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		sweepOnce(ctx, s, after, log)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func sweepOnce(ctx context.Context, s SilentSweeper, after time.Duration, log *slog.Logger) {
	since, err := s.Watch(ctx)
	if err != nil {
		log.Error("recording the engine's watch", "error", err)
		return
	}
	silent, err := s.Silent(ctx, after, since)
	if err != nil {
		log.Error("looking for silent services", "error", err)
		return
	}
	if len(silent) == 0 {
		return
	}
	watched, err := s.Watched(ctx)
	if err != nil {
		log.Error("counting the watched services", "error", err)
		return
	}
	// THE BLAST RADIUS. One service turned off is a decommission; most of them
	// at once is a network, a DNS or a credential, and removing them would
	// turn an outage into a second one.
	if len(silent) > 1 && 2*len(silent) > watched {
		log.Warn("more than half of the services show no sign of life; removing none of them",
			"silent", len(silent), "watched", watched)
		return
	}
	for _, svc := range silent {
		if err := s.Unpublish(ctx, svc.Kind, svc.Owner, "engine:silent"); err != nil {
			log.Error("unpublishing a silent service", "kind", svc.Kind, "owner", svc.Owner, "error", err)
			continue
		}
		log.Info("unpublished a service with no sign of life", "kind", svc.Kind, "owner", svc.Owner, "silent_for", after.String())
	}
}
