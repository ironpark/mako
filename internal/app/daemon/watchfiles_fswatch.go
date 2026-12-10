//go:build !android

package daemon

import (
	"context"
	"time"

	"github.com/ironpark/fswatch"
)

type fswatchFactory struct{}

func defaultFileWatcher() FileWatcher { return fswatchFactory{} }

func (fswatchFactory) NewPathWatcher(logf func(string, ...any)) PathWatcher {
	return &fswatchPathWatcher{w: fswatch.New(fswatch.Options{Logf: logf})}
}

func (fswatchFactory) NewTreeWatcher(settle time.Duration) TreeWatcher {
	// The patterns are fswatch's own, so the only error NewIgnore has, a
	// pattern that does not parse, cannot happen.
	ignore, err := fswatch.NewIgnore(fswatch.IgnoreOptions{Defaults: true, Git: true})
	if err != nil {
		panic(err)
	}
	return &fswatchTreeWatcher{
		t:      fswatch.NewTree(fswatch.TreeOptions{Ignore: ignore, Settle: settle}),
		ignore: ignore,
	}
}

type fswatchPathWatcher struct {
	w *fswatch.Watcher
}

func (p *fswatchPathWatcher) Set(paths []string) {
	p.w.Set(paths)
}

func (p *fswatchPathWatcher) Run(ctx context.Context, out chan<- []string) {
	for b := range p.w.Batches(ctx) {
		paths := b.Paths()
		if len(paths) == 0 {
			continue
		}
		select {
		case out <- paths:
		case <-ctx.Done():
			return
		}
	}
}

type fswatchTreeWatcher struct {
	t      *fswatch.Tree
	ignore *fswatch.Ignore
}

func (t *fswatchTreeWatcher) Set(trees []string) {
	t.t.Set(trees)
}

func (t *fswatchTreeWatcher) Run(ctx context.Context, out chan<- []string) error {
	batches, errFn := t.t.Batches(ctx)
loop:
	for b := range batches {
		select {
		case out <- b.Dirs:
		case <-ctx.Done():
			break loop
		}
	}
	return errFn()
}

func (t *fswatchTreeWatcher) Close() error {
	if t.ignore == nil {
		return nil
	}
	return t.ignore.Close()
}
