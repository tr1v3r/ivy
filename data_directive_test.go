package ivy_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tr1v3r/ivy"
	"github.com/tr1v3r/ivy/driver"
)

func ExampleDataDirective() {
	source := &ivy.DataSource[string]{
		TTL: time.Minute,
		Provider: func(context.Context) ([]string, error) {
			return []string{"apple", "pear", "plum"}, nil
		},
	}
	fruit := ivy.DataDirective[string]{
		Target: "fruit", Source: source, Keys: []string{"prefix"},
		Filter: func(params map[string]string) (func(string) bool, error) {
			return func(name string) bool { return strings.HasPrefix(name, params["prefix"]) }, nil
		},
		Renderer: func(names []string) ([]byte, error) { return []byte(strings.Join(names, ", ")), nil },
	}
	tree, err := ivy.NewTileTree("menu", "", fruit)
	if err != nil {
		panic(err)
	}
	rc := &driver.RealizeContext{Context: context.Background(), Params: map[string]string{"prefix": "p"}}
	out, err := tree.GetWithContext(rc, "fruit")
	if err != nil {
		panic(err)
	}
	fmt.Println(string(out))
	// Output: pear, plum
}

func TestDataDirectiveSharedAcrossTrees(t *testing.T) {
	var loads, renders atomic.Int32
	source := &ivy.DataSource[string]{TTL: time.Minute, Provider: func(context.Context) ([]string, error) {
		loads.Add(1)
		return []string{"z", "a"}, nil
	}}
	join := func(rows []string) ([]byte, error) {
		renders.Add(1)
		return []byte(strings.Join(rows, ",")), nil
	}
	invalid := errors.New("bad letter")
	d := ivy.DataDirective[string]{
		Target: "letters", Source: source, Keys: []string{"letter"},
		Filter: func(p map[string]string) (func(string) bool, error) {
			if _, ok := p["other"]; ok {
				return nil, errors.New("undeclared key")
			}
			letter := p["letter"]
			delete(p, "letter")
			if letter == "!" {
				return nil, invalid
			}
			if letter == "" {
				return nil, nil
			}
			return func(s string) bool { return s == letter }, nil
		},
		Renderer: func(rows []string) ([]byte, error) { slices.Sort(rows); return join(rows) },
	}
	proc := d.Processors()[0].(driver.ParamAware)
	proc.ParamKeys()[0] = "other"
	if d.ParamKeys()[0] != "letter" || proc.ParamKeys()[0] != "letter" {
		t.Fatal("keys aliased")
	}
	sorted, err := ivy.NewTileTree[ivy.Directive]("sorted", "base", d, ivy.NewDirective("letters/child"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := ivy.NewLazyCacheTileTree("raw", "", time.Hour, ivy.DataDirective[string]{Target: "letters", Source: source, Renderer: join})
	if err != nil {
		t.Fatal(err)
	}
	d.Keys[0] = "other"
	if b, err := sorted.Get("letters"); err != nil || string(b) != "base" {
		t.Fatalf("static = %q, %v", b, err)
	}
	if b, err := sorted.GetWithContext(nil, "letters/child"); err != nil || string(b) != "base" {
		t.Fatalf("child = %q, %v", b, err)
	}
	if _, err := sorted.GetWithContext(&driver.RealizeContext{Params: map[string]string{"letter": "!"}}, "letters"); !errors.Is(err, invalid) || loads.Load() != 0 {
		t.Fatalf("validation = %v, loads = %d", err, loads.Load())
	}
	var wg sync.WaitGroup
	for range 32 {
		for _, tc := range []struct {
			tree         ivy.Tree
			letter, want string
		}{
			{sorted, "z", "z"}, {sorted, "", "a,z"}, {sorted, "x", ""}, {raw, "a", "z,a"},
		} {
			wg.Go(func() {
				rc := &driver.RealizeContext{Context: t.Context(), Params: map[string]string{"letter": tc.letter, "other": "hidden"}}
				got, err := tc.tree.GetWithContext(rc, "letters")
				if err != nil || string(got) != tc.want || rc.Params["letter"] != tc.letter {
					t.Errorf("query %q = %q, %v, want %q", tc.letter, got, err, tc.want)
				}
			})
		}
	}
	wg.Wait()
	if loads.Load() != 1 || renders.Load() != 128 {
		t.Fatalf("loads = %d, renders = %d", loads.Load(), renders.Load())
	}
}

func TestDataDirectiveErrors(t *testing.T) {
	failure := errors.New("render failed")
	source := &ivy.DataSource[int]{Provider: func(context.Context) ([]int, error) { return nil, nil }}
	render := func([]int) ([]byte, error) { return nil, failure }
	for _, d := range []ivy.DataDirective[int]{
		{Renderer: render}, {Source: &ivy.DataSource[int]{}, Renderer: render}, {Source: source},
	} {
		if _, err := d.Processors()[0].Process(nil, nil); err == nil {
			t.Fatal("invalid configuration accepted")
		}
	}
	d := ivy.DataDirective[int]{Source: source, Renderer: render}
	if _, err := d.Processors()[0].Process(nil, nil); !errors.Is(err, failure) {
		t.Fatalf("renderer = %v", err)
	}
	d.Source = &ivy.DataSource[int]{Provider: func(context.Context) ([]int, error) { panic("private") }}
	if _, err := d.Processors()[0].Process(nil, nil); !errors.Is(err, ivy.ErrDataProviderPanic) {
		t.Fatalf("provider = %v", err)
	}
}

func TestDataDirectiveCancellation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancelAt int
	}{
		{"before filter", -1}, {"in filter", 0}, {"first row", 1}, {"last row", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var loads atomic.Int32
			prepared, rendered := false, false
			scanned := 0
			d := ivy.DataDirective[int]{
				Target: "items",
				Source: &ivy.DataSource[int]{TTL: time.Minute, Provider: func(context.Context) ([]int, error) {
					loads.Add(1)
					return []int{1, 2, 3}, nil
				}},
				Filter: func(map[string]string) (func(int) bool, error) {
					prepared = true
					if tc.cancelAt == 0 {
						cancel()
					}
					return func(row int) bool {
						scanned++
						if row == tc.cancelAt {
							cancel()
						}
						return true
					}, nil
				},
				Renderer: func([]int) ([]byte, error) { rendered = true; return []byte("unexpected"), nil },
			}
			tree, err := ivy.NewTileTree("catalog", "", d)
			if err != nil {
				t.Fatal(err)
			}
			if tc.cancelAt < 0 {
				cancel()
			}
			got, err := tree.GetWithContext(&driver.RealizeContext{Context: ctx}, "items")
			var wantLoads int32
			if tc.cancelAt > 0 {
				wantLoads = 1
			}
			if !errors.Is(err, context.Canceled) || got != nil || rendered ||
				prepared != (tc.cancelAt >= 0) || scanned != max(tc.cancelAt, 0) || loads.Load() != wantLoads {
				t.Fatalf("got %q, err %v, prepared %v, loads %d, scanned %d, rendered %v", got, err, prepared, loads.Load(), scanned, rendered)
			}
		})
	}
}

func TestDataDirectiveCombinedParams(t *testing.T) {
	d := ivy.DataDirective[string]{
		Keys:   []string{"empty", "absent"},
		Source: &ivy.DataSource[string]{Provider: func(context.Context) ([]string, error) { return []string{"ok"}, nil }},
		Filter: func(params map[string]string) (func(string) bool, error) {
			if v, ok := params["empty"]; !ok || v != "" || len(params) != 1 {
				t.Fatalf("unexpected params %v", params)
			}
			params["other"] = "changed"
			return nil, nil
		},
		Renderer: func(rows []string) ([]byte, error) { return []byte(rows[0]), nil },
	}
	chain := driver.CombineProcessor(d.Processors()...)
	tree, err := ivy.NewLazyTileTree("catalog", "base", ivy.NewDirective("items", chain))
	if err != nil {
		t.Fatal(err)
	}
	rc := &driver.RealizeContext{Params: map[string]string{"empty": "", "other": "private"}}
	if got, err := tree.GetWithContext(rc, "items"); err != nil || string(got) != "ok" || rc.Params["other"] != "private" {
		t.Fatalf("got %q, err %v, params %v", got, err, rc.Params)
	}
	if got, err := tree.Get("items"); err != nil || string(got) != "base" {
		t.Fatalf("static = %q, %v", got, err)
	}
}

func TestDataDirectiveBypassAndFollowerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		source := &ivy.DataSource[string]{TTL: time.Hour, Provider: func(ctx context.Context) ([]string, error) {
			if calls.Add(1) == 1 {
				select {
				case <-release:
					return []string{"shared"}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return []string{"direct"}, nil
		}}
		d := ivy.DataDirective[string]{Target: "items", Source: source, Renderer: func(rows []string) ([]byte, error) { return []byte(rows[0]), nil }}
		first, err := ivy.NewLazyInstantTileTree("first", "", d)
		if err != nil {
			t.Fatal(err)
		}
		second, err := ivy.NewLazyCacheTileTree("second", "", time.Hour, d)
		if err != nil {
			t.Fatal(err)
		}
		query := func(ctx context.Context, tree ivy.Tree, want string) {
			got, err := tree.GetWithContext(&driver.RealizeContext{Context: ctx}, "items")
			if err != nil || string(got) != want {
				t.Errorf("got %q, %v, want %q", got, err, want)
			}
		}
		go query(t.Context(), first, "shared")
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := second.GetWithContext(&driver.RealizeContext{Context: ctx}, "items"); done <- err }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("follower = %v", err)
		}
		query(ivy.WithDataCacheBypass(t.Context()), second, "direct")
		close(release)
		synctest.Wait()
		query(t.Context(), second, "shared")
		if calls.Load() != 2 {
			t.Errorf("provider ran %d times", calls.Load())
		}
	})
}
