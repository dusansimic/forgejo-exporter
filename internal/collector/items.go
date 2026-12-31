package collector

// The parts that background collectors use to read one item after the other and
// to keep the results.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// forEach calls f for each item with some workers. One failure does not stop the
// other items. what names the items in the error.
func forEach[T any](
	ctx context.Context, workers int, what string, items []T, f func(context.Context, T) error,
) error {
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed int
		first  error
	)
	queue := make(chan T)
	for range min(workers, len(items)) {
		wg.Go(func() {
			for item := range queue {
				err := guard(func() error { return f(ctx, item) })
				if err == nil {
					continue
				}
				mu.Lock()
				failed++
				if first == nil {
					first = err
				}
				mu.Unlock()
			}
		})
	}
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		queue <- item
	}
	close(queue)
	wg.Wait()

	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("the pass stopped: %w", ctx.Err())
	case failed > 0:
		// One line, also if Forgejo is down and all items fail.
		return fmt.Errorf("%d of %d %s failed, the first: %w", failed, len(items), what, first)
	}
	return nil
}

// aged is a value with the time of its read. The zero value has no value.
type aged[V any] struct {
	value  V
	readAt time.Time
}

func readNow[V any](value V) aged[V] {
	return aged[V]{value: value, readAt: time.Now()}
}

// current reports whether there is a value that is not older than maxAge.
func (a aged[V]) current(maxAge time.Duration) bool {
	return !a.readAt.IsZero() && time.Since(a.readAt) < maxAge
}

// kept holds the last good value of each item. Thus one failed read does not
// remove the series of an item at once. A value that is older than maxAge does
// not show.
type kept[V any] struct {
	maxAge time.Duration

	mu    sync.Mutex
	items map[string]aged[V]
}

func newKept[V any](interval time.Duration) kept[V] {
	return kept[V]{maxAge: staleIntervals * interval, items: map[string]aged[V]{}}
}

func (k *kept[V]) set(name string, value V) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.items[name] = readNow(value)
}

func (k *kept[V]) remove(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.items, name)
}

// retain removes the items whose names are not in names.
func (k *kept[V]) retain(names []string) {
	keep := make(map[string]bool, len(names))
	for _, name := range names {
		keep[name] = true
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for name := range k.items {
		if !keep[name] {
			delete(k.items, name)
		}
	}
}

func (k *kept[V]) clear() {
	k.mu.Lock()
	defer k.mu.Unlock()
	clear(k.items)
}

// each calls f for each value that is not old.
func (k *kept[V]) each(f func(name string, value V)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for name, item := range k.items {
		if item.current(k.maxAge) {
			f(name, item.value)
		}
	}
}

// featureRetry is the time after which a collector asks again for a function
// that was off. A change of the function needs a restart of Forgejo, so this can
// be long.
const featureRetry = time.Hour

// ErrFeatureOff is the error of a pass of a collector whose function is off in
// Forgejo.
var ErrFeatureOff = errors.New("the function is off in Forgejo")

// feature remembers that a function is off, so that the collector does not ask
// and does not write a warning in each pass. Only Pass uses it.
type feature struct {
	logger *slog.Logger
	// warning tells the user once what is off.
	warning   string
	collector string
	// offAt is the time of the last check that found the function off. Zero
	// means that the function is on, or not checked yet.
	offAt time.Time
}

// resting reports whether the function was off a short time ago.
func (f *feature) resting() bool {
	return !f.offAt.IsZero() && time.Since(f.offAt) < featureRetry
}

// off records that the function is off and returns the error of the pass.
func (f *feature) off() error {
	if f.offAt.IsZero() {
		f.logger.Warn(f.warning, "collector", f.collector)
	}
	f.offAt = time.Now()
	return ErrFeatureOff
}

// on records that the function is on.
func (f *feature) on() {
	if !f.offAt.IsZero() {
		f.logger.Info("the function is on again", "collector", f.collector)
	}
	f.offAt = time.Time{}
}
