package mover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"transplant/internal/tcp"
	"transplant/internal/wire"
)

// Watch stays, and keeps in order what this host does for containers that have moved. It ends moves that were cut off, leads
// their addresses to the machines again after a restart of this host or its firewall, puts to sleep those that are to rest,
// and wakes them when somebody needs them. Unless it is to stay, it ends when there is nothing left to wait for.
func Watch(ctx context.Context, stay bool, say func(string, ...any)) error {
	held, err := watching(5 * time.Second)
	if err != nil {
		return err
	}
	defer func() { held.Close() }()
	ctx, stop := context.WithCancel(ctx)
	var mu sync.Mutex
	watched, looking, all := map[string]bool{}, map[string]bool{}, sync.WaitGroup{}
	said := map[string]time.Time{}
	once := func(format string, args ...any) { // it looks every few seconds, and finds the same each time
		text := fmt.Sprintf(format, args...)
		mu.Lock()
		defer mu.Unlock()
		if time.Since(said[text]) > time.Hour {
			said[text] = time.Now()
			say("%s", text)
		}
	}
	defer all.Wait()
	defer stop()
	look := func(dir string) {
		j, err := readJournal(dir)
		if err != nil {
			once("%s: %v", dir, err)
			return
		}
		if err := Recover(ctx, dir, once); err != nil {
			once("%s: %v", j.Container.Name, err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if !watched[dir] {
			watched[dir] = true
			all.Go(func() {
				w := watcher{dir: dir, say: say}
				w.run(ctx)
				mu.Lock()
				delete(watched, dir)
				mu.Unlock()
			})
		}
	}
	// Each is looked after by itself, so that one for which virtax takes long keeps nobody else waiting.
	begin := func(what string, do func()) (ended chan struct{}) {
		mu.Lock()
		defer mu.Unlock()
		if looking[what] {
			return nil
		}
		looking[what], ended = true, make(chan struct{})
		all.Go(func() {
			do()
			mu.Lock()
			delete(looking, what)
			mu.Unlock()
			close(ended)
		})
		return ended
	}
	poke := make(chan struct{}, 1)
	all.Go(func() { starts(ctx, poke) })
	for idle := 0; ctx.Err() == nil; {
		reasons := 0
		var looks []chan struct{}
		for _, dir := range Journals() {
			looks = append(looks, begin(dir, func() { look(dir) }))
		}
		looks = append(looks, begin("", func() {
			if err := Tidy(ctx, once); err != nil {
				once("%v", err)
			}
		}))
		enough := time.After(10 * time.Second)
		for _, ended := range looks {
			if ended == nil { // it is still at it from before
				reasons++
				continue
			}
			select {
			case <-ended:
			case <-enough:
				reasons++
				enough = time.After(0)
			}
		}
		if slices.ContainsFunc(Journals(), needsWatch) || time.Now().UnixNano() < runsUntil.Load() {
			reasons++
		}
		if idle++; reasons > 0 {
			idle = 0
		}
		if idle > 2 && !stay {
			// Whoever puts one to sleep now finds that nobody watches, or it is found here.
			held.Close()
			if !slices.ContainsFunc(Journals(), needsWatch) {
				return nil
			}
			if held, err = watching(0); err != nil {
				return nil // another one watches by now
			}
			idle = 0
		}
		select {
		case <-ctx.Done():
		case <-poke:
		case <-time.After(5 * time.Second):
		}
	}
	return nil
}

// starts pokes the watcher whenever Docker has started a container or made a network. If that is a container on the old files of one
// that moved, somebody may write to them until it is stopped.
func starts(ctx context.Context, poke chan<- struct{}) {
	const which = `{"type":["container","network"],"event":["start","unpause","create"]}`
	for ctx.Err() == nil {
		q, err := http.NewRequestWithContext(ctx, "GET", "http://docker/events?filters="+url.QueryEscape(which), nil)
		if err != nil {
			return
		}
		if r, err := docker.Do(q); err == nil {
			for events := json.NewDecoder(r.Body); err == nil && r.StatusCode == http.StatusOK; {
				select {
				case poke <- struct{}{}: // the first time because something may have happened before this
				default: // it knows already
				}
				var event struct{}
				err = events.Decode(&event)
			}
			r.Body.Close()
		}
		select { // Docker does not run now
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func needsWatch(dir string) bool {
	j, err := readJournal(dir)
	return err == nil && (j.Asleep != nil || j.Rest > 0)
}

// watching makes sure that there is one Watch only.
func watching(wait time.Duration) (*holding, error) {
	held, err := claim(filepath.Join(journals, "watch"), wait)
	if err != nil {
		return nil, errors.New("another transplant watch runs already")
	}
	return held, nil
}

// Watched says whether some Watch runs.
func Watched() bool {
	held, err := watching(0)
	if err != nil {
		return true
	}
	held.Close()
	return false
}

// watcher looks after one container, for as long as its journal is there.
type watcher struct {
	dir string
	say func(string, ...any)
	restless
	full bool // it said already that the pool has too little room for it to sleep
}

func (w *watcher) run(ctx context.Context) {
	for ctx.Err() == nil {
		j, err := readJournal(w.dir)
		if err != nil {
			return
		}
		switch {
		case j.Step != "done" || j.Back != nil || j.Leaving != "": // a move, a way back or a leave is under way
			w.wait(ctx, time.Second)
		case j.Asleep != nil:
			w.restless = restless{}
			if err := w.night(ctx, j); err != nil {
				w.say("%s: %v", j.Container.Name, err)
				w.wait(ctx, time.Second)
			}
		case j.Rest > 0:
			var now wire.Idle
			err := j.Machine.client().Call(ctx, "idle", struct{}{}, &now)
			if err != nil {
				w.restless = restless{}
			} else if w.rested(now, time.Now(), j.Rest) && w.sleep(ctx, j.Rest) {
				continue
			}
			w.wait(ctx, min(max(j.Rest/5, time.Second), 10*time.Second))
		default:
			w.wait(ctx, 250*time.Millisecond) // transplant sleep may put it to sleep any time, and then somebody has to listen
		}
	}
}

func (w *watcher) wait(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func (w *watcher) locked(do func(j *journal) error) error {
	held, err := lock(w.dir, 10*time.Second)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer held.Close()
	j, err := readJournal(w.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return do(j)
}

func (w *watcher) sleep(ctx context.Context, rest time.Duration) bool {
	w.restless = restless{}
	err := w.locked(func(j *journal) error {
		if j.Asleep != nil || j.Rest == 0 || j.Back != nil || j.Leaving != "" || j.Step != "done" {
			return nil
		}
		began := time.Now()
		if err := j.fallAsleep(context.WithoutCancel(ctx), false); err != nil {
			return err
		}
		w.say("%s: nothing to do for %s, so it sleeps now, after %.1f s, with %s open", j.Container.Name, rest, time.Since(began).Seconds(), connections(len(j.Asleep.Connections)))
		return nil
	})
	full := errors.Is(err, errFull)
	if err != nil && !errors.Is(err, errBusy) && !errors.Is(err, errUnsaid) && !errors.Is(err, errDirect) && !errors.Is(err, errWriting) && !(full && w.full) {
		w.say("it does not fall asleep: %v", err)
	}
	w.full = full
	return err == nil
}

// night waits next to a container that sleeps, until somebody needs it or wakes it.
func (w *watcher) night(ctx context.Context, j *journal) error {
	packets, err := listen(j.Container.group())
	if err != nil {
		return err
	}
	defer packets.Close()
	listening, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		if err := j.Container.answerWho(listening); err != nil {
			w.say("%s: a neighbour that is new does not find it while it sleeps: %v", j.Container.Name, err)
		}
	}()
	since := j.Asleep.Since
	wake := func(why string) error {
		return w.locked(func(j *journal) error {
			if j.Asleep == nil || !j.Asleep.Since.Equal(since) {
				return nil // somebody else did
			}
			began := time.Now()
			if err := j.wake(context.WithoutCancel(ctx)); err != nil {
				return err
			}
			w.say("%s: awake after %s of sleep, %.0f ms after %s", j.Container.Name, began.Sub(since).Round(time.Second), ms(time.Since(began)), why)
			return j.rename(ctx, w.say) // they may have changed while it slept
		})
	}
	if j.Container.waitedFor(ctx) { // it came before anybody listened
		return wake("somebody was found waiting")
	}
	for {
		all, err := packets.packets(time.Now().Add(time.Second))
		if err != nil {
			return err
		}
		for _, p := range all {
			why, yes, answer := j.Asleep.needed(p)
			if yes {
				return wake(why)
			}
			if err := tcp.Send(answer...); err != nil {
				return err
			}
		}
		if ctx.Err() != nil {
			return nil // it sleeps on. The next Watch goes on here
		}
		if len(all) == 0 {
			if now, err := readJournal(w.dir); err != nil || now.Asleep == nil || !now.Asleep.Since.Equal(since) {
				return nil
			}
		}
	}
}
