package ivy

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrDataProviderPanic reports a recovered provider panic without disclosing its payload.
var ErrDataProviderPanic = errors.New("ivy: data provider panicked")

// DataSource owns one parsed snapshot shared by all directives using its pointer.
// Configure it before use and never copy it after first use.
type DataSource[T any] struct {
	// Provider must respect cancellation, support concurrent calls and return
	// immutable rows. Shared loads receive no request values or parameters.
	Provider func(context.Context) ([]T, error)
	// TTL starts on success. Nonpositive values disable caching and coalescing.
	TTL time.Duration
	// LoadTimeout bounds a shared load. Nonpositive values select ten seconds.
	LoadTimeout time.Duration

	mu      sync.Mutex
	current *dataSnapshot[T]
}

type dataSnapshot[T any] struct {
	ready   chan struct{}
	rows    []T
	err     error
	expires time.Time
}

type bypassDataCache struct{}

// WithDataCacheBypass makes data directives call their provider directly with
// the request context, without reading, joining or replacing a shared snapshot.
// It has no effect on the tree's static cache.
func WithDataCacheBypass(ctx context.Context) context.Context {
	return context.WithValue(ctx, bypassDataCache{}, true)
}

// Invalidate detaches even an in-flight snapshot. Existing waiters keep their
// generation. The next ordinary request starts a fresh load.
func (s *DataSource[T]) Invalidate() {
	s.mu.Lock()
	s.current = nil
	s.mu.Unlock()
}

func (s *DataSource[T]) provide(ctx context.Context) (rows []T, err error) {
	// With GODEBUG=panicnil=1, recover returns nil even for panic(nil).
	returned := false
	defer func() {
		if !returned {
			_ = recover()
			rows, err = nil, ErrDataProviderPanic
		}
	}()
	rows, err = s.Provider(ctx)
	returned = true
	return rows, err
}

func (s *DataSource[T]) load(ctx context.Context) ([]T, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.TTL <= 0 || ctx.Value(bypassDataCache{}) != nil {
		rows, err := s.provide(ctx)
		if err == nil {
			err = ctx.Err()
		}
		return rows, err
	}
	s.mu.Lock()
	entry := s.current
	if entry == nil || (!entry.expires.IsZero() && !time.Now().Before(entry.expires)) {
		entry = &dataSnapshot[T]{ready: make(chan struct{})}
		s.current = entry
		go s.populate(entry)
	}
	s.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-entry.ready:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return entry.rows, entry.err
	}
}

func (s *DataSource[T]) populate(entry *dataSnapshot[T]) {
	timeout := s.LoadTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Release waiters even if a provider ignores cancellation. Exactly one of
	// the deadline callback and the provider owns completion.
	stop := context.AfterFunc(ctx, func() { s.finish(entry, nil, ctx.Err()) })
	rows, err := s.provide(ctx)
	if stop() {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		s.finish(entry, rows, err)
	}
}

func (s *DataSource[T]) finish(entry *dataSnapshot[T], rows []T, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		entry.rows = rows
		entry.expires = time.Now().Add(s.TTL)
	} else {
		entry.err = err
		if s.current == entry {
			s.current = nil
		}
	}
	close(entry.ready)
}
