package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync"
)

// A check waits for many small answers of the registry and GitHub, one after
// another. A round makes those waits overlap and leaves the decisions as they
// are: the code that decides still asks one question at a time, in its order,
// while the round has the answers on the way already.
//
//   - Within a round, equal requests share one answer.
//   - expect starts requests early, such as those that the last check made.
//   - ahead runs code early whose requests will be needed.
//
// Only checks have rounds. An installation asks step by step, without one: an
// answer that came early could be older than the step before it, such as a tag
// that moved while the signature was checked. It is fast because the checks
// have verified the image by its digest already.
type round struct {
	ctx    context.Context
	cancel context.CancelFunc
	work   sync.WaitGroup // all that runs
	needed sync.WaitGroup // what the round waits for, beyond the decisions

	mu      sync.Mutex
	answers map[string]*answer
	asked   []question // what the next round can expect to ask again
}

// question is a request that can be sent again.
type question struct {
	key  string
	send func(context.Context) (*http.Response, error)
}

// answer is a response with its body, once done is closed.
type answer struct {
	done     chan struct{}
	asked    bool
	response *http.Response
	body     []byte
	broken   error // reading the body failed after these bytes
	err      error
}

// longestAnswer is above every limit that a reader of an answer sets itself.
const longestAnswer = 16<<20 + 1

type roundKey struct{}
type lastingKey struct{}

func newRound(ctx context.Context) (context.Context, *round) {
	r := &round{answers: map[string]*answer{}}
	r.ctx, r.cancel = context.WithCancel(ctx)
	r.ctx = context.WithValue(r.ctx, roundKey{}, r)
	return r.ctx, r
}

func roundOf(ctx context.Context) *round {
	r, _ := ctx.Value(roundKey{}).(*round)
	return r
}

// lasting marks requests whose answer the caller keeps, such as content named
// by its digest: the next round does not expect them.
func lasting(ctx context.Context) context.Context {
	return context.WithValue(ctx, lastingKey{}, true)
}

// ahead runs f at the same time, for the requests it makes. f must not change
// anything but caches. Without a round, it does nothing.
func ahead(ctx context.Context, f func(context.Context)) {
	if r := roundOf(ctx); r != nil {
		r.work.Go(func() { f(ctx) })
	}
}

// expect starts requests now that the round will probably need.
func (r *round) expect(questions []question) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range questions {
		r.start(q)
	}
}

// start sends a request, unless the round has done so. Called locked.
func (r *round) start(q question) *answer {
	if a := r.answers[q.key]; a != nil {
		return a
	}
	a := &answer{done: make(chan struct{})}
	r.answers[q.key] = a
	r.work.Go(func() {
		defer close(a.done)
		if a.response, a.err = q.send(r.ctx); a.err == nil {
			a.body, a.broken = io.ReadAll(io.LimitReader(a.response.Body, longestAnswer))
			_ = a.response.Body.Close()
		}
	})
	return a
}

// share sends a request through the round of ctx, or directly without one.
func share(ctx context.Context, q question) (*http.Response, error) {
	r := roundOf(ctx)
	if r == nil {
		return q.send(ctx)
	}
	r.mu.Lock()
	a := r.start(q)
	if !a.asked && ctx.Value(lastingKey{}) == nil {
		a.asked = true
		r.asked = append(r.asked, q)
	}
	r.mu.Unlock()
	if err := waitFor(ctx, a.done); err != nil {
		return nil, err
	}
	if a.err != nil {
		return nil, a.err
	}
	response := *a.response
	body := io.Reader(bytes.NewReader(a.body))
	if a.broken != nil {
		body = io.MultiReader(body, brokenReader{a.broken})
	}
	response.Body = io.NopCloser(body)
	return &response, nil
}

// waitFor waits until done is closed. When ctx ends as well, done counts.
func waitFor(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
	}
	select {
	case <-done:
		return nil
	default:
		return ctx.Err()
	}
}

type brokenReader struct{ err error }

func (b brokenReader) Read([]byte) (int, error) { return 0, b.err }

// end stops what still runs and waits until it has, so that nothing touches
// the engine after the round. Unless the check failed, what is needed
// finishes first. It answers what the next round can expect.
func (r *round) end(failed bool) []question {
	if failed {
		r.cancel()
	}
	r.needed.Wait() // first: it may start more work
	r.cancel()
	r.work.Wait()
	return r.asked
}
