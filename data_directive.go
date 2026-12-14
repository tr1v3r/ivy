package ivy

import (
	"context"
	"errors"
	"slices"

	"github.com/tr1v3r/ivy/driver"
)

// DataDirective replaces the target's content on each GetWithContext.
// It is programmatic only. Callbacks must be safe for concurrent use.
type DataDirective[T any] struct {
	Target string
	Source *DataSource[T]
	// Keys declares the only request parameters passed to Filter.
	Keys []string
	// Filter optionally prepares a predicate before loading. A nil predicate selects all rows.
	Filter func(map[string]string) (func(T) bool, error)
	// Renderer receives a private slice, including on an empty match. References
	// inside T still belong to the snapshot and must be treated as read-only.
	Renderer func([]T) ([]byte, error)
}

// Path returns the target path.
func (d DataDirective[T]) Path() string { return d.Target }

// ParamKeys returns a copy of the declared request keys.
func (d DataDirective[T]) ParamKeys() []string { return slices.Clone(d.Keys) }

type dataProcessor struct {
	*driver.RawProcessor
	driver.ParamAware
}

// Processors returns a dynamic processor even when no keys are declared.
func (d DataDirective[T]) Processors() []driver.Processor {
	d.Keys = d.ParamKeys()
	return []driver.Processor{dataProcessor{&driver.RawProcessor{Proc: d.process}, d}}
}

func (d DataDirective[T]) process(rc *driver.RealizeContext, _ []byte) ([]byte, error) {
	if d.Source == nil || d.Source.Provider == nil || d.Renderer == nil {
		return nil, errors.New("ivy: data directive requires a source, provider and renderer")
	}
	ctx := context.Background()
	if rc != nil && rc.Context != nil {
		ctx = rc.Context
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var match func(T) bool
	if d.Filter != nil {
		params := make(map[string]string, len(d.Keys))
		if rc != nil {
			for _, key := range d.Keys {
				if v, ok := rc.Params[key]; ok {
					params[key] = v
				}
			}
		}
		var err error
		match, err = d.Filter(params)
		if err != nil {
			return nil, err
		}
	}
	rows, err := d.Source.load(ctx)
	if err != nil {
		return nil, err
	}
	selected := make([]T, 0, len(rows))
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if match == nil || match(row) {
			selected = append(selected, row)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return d.Renderer(selected)
}
