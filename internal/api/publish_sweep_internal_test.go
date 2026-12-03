package api

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"brevis.sh/brevis/internal/infrastructure/postgres"
)

type sweeperFake struct {
	silent   []postgres.SilentService
	watched  int
	watchErr error
	removed  []string
}

func (f *sweeperFake) Watch(context.Context) (time.Time, error) { return time.Time{}, f.watchErr }
func (f *sweeperFake) Silent(context.Context, time.Duration, time.Time) ([]postgres.SilentService, error) {
	return f.silent, nil
}
func (f *sweeperFake) Watched(context.Context) (int, error) { return f.watched, nil }
func (f *sweeperFake) Unpublish(_ context.Context, kind, owner, actor string) error {
	f.removed = append(f.removed, kind+"/"+owner+" by "+actor)
	return nil
}

func silent(owners ...string) []postgres.SilentService {
	var out []postgres.SilentService
	for _, o := range owners {
		out = append(out, postgres.SilentService{Kind: "gateway", Owner: o})
	}
	return out
}

// What Silent finds is unpublished, said as the engine's doing -- unless it
// is most of what is watched: that is an incident, and nothing is removed.
func TestTheSweepRemovesTheSilentWithinItsBlastRadius(t *testing.T) {
	quiet := slog.New(slog.DiscardHandler)
	for name, c := range map[string]struct {
		silent  []postgres.SilentService
		watched int
		removed int
	}{
		"one of ten":                    {silent("edge"), 10, 1},
		"two of four":                   {silent("a", "b"), 4, 2},
		"three of four":                 {silent("a", "b", "c"), 4, 0},
		"one of one (Silent guards it)": {silent("a"), 1, 1},
		"nothing silent":                {nil, 4, 0},
	} {
		f := &sweeperFake{silent: c.silent, watched: c.watched}
		sweepOnce(context.Background(), f, time.Hour, quiet)
		if len(f.removed) != c.removed {
			t.Errorf("%s: removed %v, want %d", name, f.removed, c.removed)
		}
		if c.removed > 0 && f.removed[0] != "gateway/"+c.silent[0].Owner+" by engine:silent" {
			t.Errorf("%s: removed %v", name, f.removed)
		}
	}
	// No watch recorded, no sweep: silence is counted from it.
	f := &sweeperFake{silent: silent("edge"), watched: 10, watchErr: errors.New("down")}
	sweepOnce(context.Background(), f, time.Hour, quiet)
	if len(f.removed) != 0 {
		t.Errorf("swept without a watch: %v", f.removed)
	}
}

// Off is off: no sweep runs at all.
func TestASweepOfZeroIsOff(t *testing.T) {
	f := &sweeperFake{silent: silent("edge"), watched: 10}
	done := make(chan struct{})
	go func() { SweepSilent(context.Background(), f, 0, slog.New(slog.DiscardHandler)); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a zero sweep did not return")
	}
	if len(f.removed) != 0 {
		t.Error("a zero sweep removed something")
	}
}
