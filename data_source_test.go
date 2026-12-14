package ivy

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestDataSourceLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		source := &DataSource[int]{TTL: time.Minute, Provider: func(context.Context) ([]int, error) {
			calls++
			time.Sleep(time.Second)
			return []int{calls}, nil
		}}
		check := func(ctx context.Context, want int) {
			t.Helper()
			rows, err := source.load(ctx)
			if err != nil || !slices.Equal(rows, []int{want}) {
				t.Fatalf("load = %v, %v, want [%d]", rows, err, want)
			}
		}
		ctx := t.Context()
		check(ctx, 1)
		time.Sleep(59 * time.Second)
		check(ctx, 1)
		check(WithDataCacheBypass(ctx), 2)
		check(ctx, 3)
		check(WithDataCacheBypass(ctx), 4)
		check(ctx, 3)
		source.Invalidate()
		check(ctx, 5)
		source = &DataSource[int]{Provider: source.Provider}
		check(ctx, 6)
		check(ctx, 7)
	})
}

func TestDataSourceIndependentCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type key struct{}
		started := make(chan context.Context, 1)
		resume := make(chan struct{})
		source := &DataSource[int]{TTL: time.Minute, Provider: func(ctx context.Context) ([]int, error) {
			started <- ctx
			<-resume
			return []int{42}, nil
		}}
		leader, cancel := context.WithTimeout(context.WithValue(t.Context(), key{}, true), time.Second)
		defer cancel()
		result := make(chan error, 1)
		go func() { _, err := source.load(leader); result <- err }()
		load := <-started
		deadline, ok := load.Deadline()
		if !ok || time.Until(deadline) != 10*time.Second || load.Value(key{}) != nil {
			t.Fatal("shared load inherited request context or lacks default timeout")
		}
		follower := make(chan []int, 1)
		go func() { rows, _ := source.load(t.Context()); follower <- rows }()
		synctest.Wait()
		cancel()
		if !errors.Is(<-result, context.Canceled) || load.Err() != nil {
			t.Fatal("cancellation was not isolated")
		}
		close(resume)
		if !slices.Equal(<-follower, []int{42}) {
			t.Fatal("follower lost result")
		}
		synctest.Wait()
		if load.Err() == nil || len(started) != 0 {
			t.Fatal("timer leaked or load repeated")
		}
	})
}

func TestDataSourceGeneration(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		invalidate, panicLoad bool
	}{
		{"panic retry", false, true}, {"detached panic", true, true}, {"detached success", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				resume := make(chan struct{})
				source := &DataSource[int32]{TTL: time.Minute, Provider: func(context.Context) ([]int32, error) {
					n := calls.Add(1)
					if n == 1 {
						<-resume
						if tc.panicLoad {
							panic("private detail")
						}
					}
					return []int32{n}, nil
				}}
				type result struct {
					rows []int32
					err  error
				}
				done := make(chan result, 2)
				for range 2 {
					go func() { rows, err := source.load(t.Context()); done <- result{rows, err} }()
				}
				synctest.Wait()
				fresh := func() {
					t.Helper()
					rows, err := source.load(t.Context())
					if err != nil || !slices.Equal(rows, []int32{2}) {
						t.Fatalf("fresh = %v, %v", rows, err)
					}
				}
				if tc.invalidate {
					source.Invalidate()
					fresh()
				}
				close(resume)
				for range 2 {
					got := <-done
					if tc.panicLoad {
						if !errors.Is(got.err, ErrDataProviderPanic) || got.err.Error() != ErrDataProviderPanic.Error() {
							t.Fatalf("panic error = %v", got.err)
						}
					} else if got.err != nil || !slices.Equal(got.rows, []int32{1}) {
						t.Fatalf("old generation = %v", got)
					}
				}
				fresh()
				fresh()
			})
		})
	}
}

func TestDataSourceTimeoutAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		failure := errors.New("unavailable")
		source := &DataSource[int]{TTL: time.Minute, LoadTimeout: time.Second, Provider: func(context.Context) ([]int, error) {
			switch calls.Add(1) {
			case 1:
				<-release
				return []int{1}, nil
			case 2:
				return nil, failure
			}
			return []int{3}, nil
		}}
		start := time.Now()
		if _, err := source.load(t.Context()); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Fatalf("timeout = %v", err)
		}
		if _, err := source.load(t.Context()); !errors.Is(err, failure) {
			t.Fatalf("retry = %v", err)
		}
		check := func() {
			t.Helper()
			rows, err := source.load(t.Context())
			if err != nil || !slices.Equal(rows, []int{3}) || calls.Load() != 3 {
				t.Fatalf("snapshot = %v, %v", rows, err)
			}
		}
		check()
		close(release)
		synctest.Wait()
		check()
	})
}

func TestDataSourceLegacyNilPanic(t *testing.T) {
	t.Setenv("GODEBUG", "panicnil=1")
	calls := 0
	source := &DataSource[int]{TTL: time.Hour, Provider: func(context.Context) ([]int, error) {
		calls++
		if calls == 1 {
			panic(nil)
		}
		return []int{42}, nil
	}}
	if rows, err := source.load(t.Context()); !errors.Is(err, ErrDataProviderPanic) || rows != nil {
		t.Errorf("panic = %v, %v", rows, err)
	}
	for range 2 {
		if rows, err := source.load(t.Context()); err != nil || !slices.Equal(rows, []int{42}) || calls != 2 {
			t.Fatalf("retry = %v, %v, calls %d", rows, err, calls)
		}
	}
}

func TestDataSourceDetachedTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		source := &DataSource[int32]{TTL: time.Hour, LoadTimeout: time.Second, Provider: func(context.Context) ([]int32, error) {
			n := calls.Add(1)
			if n == 1 {
				<-release
			}
			return []int32{n}, nil
		}}
		old := make(chan error, 1)
		go func() { _, err := source.load(t.Context()); old <- err }()
		synctest.Wait()
		source.Invalidate()
		fresh := func() {
			t.Helper()
			rows, err := source.load(t.Context())
			if err != nil || !slices.Equal(rows, []int32{2}) {
				t.Errorf("new generation = %v, %v", rows, err)
			}
		}
		fresh()
		if err := <-old; !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("detached load = %v", err)
		}
		fresh()
		close(release)
		synctest.Wait()
		fresh()
	})
}
