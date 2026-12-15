// Package signal connects Mako's synchronous model methods to ggui's UI turns.
// No capability is retained across calls.
package signal

import (
	"context"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/property"
)

// Get follows a source in the caller's reactive or layout scope. Model queries
// can participate in several kinds of computation, including widget builders
// that receive no Read parameter.
func Get[T any](src ggui.Source[T]) T {
	var p property.Value[T]
	p.Bind(src, "signal.Get")
	return p.Get()
}

func Peek[T any](src ggui.Source[T]) (v T) {
	ggui.RunAction(func(u ggui.UI) { v = u.Peek(src) })
	return
}

func Set[T any](dst ggui.Binding[T], v T) { ggui.RunAction(ggui.SetTo(dst, v)) }

func Update[T any](dst *ggui.StateValue[T], fn func(T) T) {
	ggui.RunAction(func(u ggui.UI) { u.Update(dst, fn) })
}

func Getter[T any](src ggui.Source[T]) func() T { return func() T { return Get(src) } }

func Setter[T any](dst ggui.Binding[T]) func(T) { return func(v T) { Set(dst, v) } }

func Toggle(dst ggui.Binding[bool]) { ggui.RunAction(ggui.ToggleOn(dst)) }

func Add[N ggui.Number](dst *ggui.StateValue[N], delta N) { ggui.RunAction(ggui.AddBy(dst, delta)) }

func Derived[T any](fn func() T) *ggui.DerivedValue[T] {
	return ggui.Derived(func(ggui.Read) T { return fn() })
}

func Bind[T any](get func() T, set func(T)) ggui.Binding[T] {
	return ggui.Bind(func(ggui.Read) T { return get() }, func(_ ggui.UI, v T) { set(v) })
}

func Untrack[T any](fn func() T) T { return Peek(Bind(fn, func(T) {})) }

func UntrackDo(fn func()) { Untrack(func() struct{} { fn(); return struct{}{} }) }

// Mount a model subscription under the active widget so it is disposed on
// unmount and can also be stopped early by the model.
func mount(fn func(ggui.Build)) ggui.Cleanup {
	_, stop := ggui.CurrentScope().MountBuildAs(nil, "", nil, func(b ggui.Build) ggui.Widget { fn(b); return ggui.Empty() })
	return stop
}

func Watch[T any](src ggui.Source[T], fn func(T)) ggui.Cleanup {
	return mount(func(b ggui.Build) { b.Watch(src, func(_ ggui.UI, v T) ggui.Cleanup { fn(v); return nil }) })
}

func Effect(fn func(ggui.Read) ggui.Cleanup) ggui.Cleanup {
	return mount(func(b ggui.Build) { b.Effect(fn) })
}

func OnCleanup(fn func()) { mount(func(b ggui.Build) { b.OnCleanup(fn) }) }

func Async[T any](work func() (T, error), done func(T, error)) {
	ggui.RunAction(func(u ggui.UI) {
		u.Async(struct{}{}, func(context.Context, struct{}) (T, error) { return work() }, func(_ ggui.UI, v T, e error) { done(v, e) })
	})
}

func Action(fn func()) ggui.Action {
	if fn == nil {
		return nil
	}
	return func(ggui.UI) { fn() }
}
