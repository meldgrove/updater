package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// counter records the requests that reach a server. With together set, it
// holds them back until that many wait at the same time.
type counter struct {
	mu       sync.Mutex
	paths    []string
	together int
	waiting  int
	release  chan struct{}
	late     bool
	slow     string // part of a path that takes longer than the rest: delay
	delay    time.Duration
	before   func(path string) // runs before a request is answered
	instead  map[string]string // path: another answer
}

func (c *counter) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.paths = append(c.paths, r.Method+" "+r.URL.Path)
		release := c.release
		if c.slow != "" && strings.Contains(r.URL.Path, c.slow) {
			defer next.ServeHTTP(w, r)
			delay := c.delay
			c.mu.Unlock()
			time.Sleep(delay)
			return
		}
		if c.together > 0 {
			if c.waiting++; c.waiting == c.together {
				close(c.release)
			}
		}
		before := c.before
		c.mu.Unlock()
		if before != nil {
			before(r.Method + " " + r.URL.Path)
		}
		c.mu.Lock()
		instead, ok := c.instead[r.URL.Path]
		c.mu.Unlock()
		if ok {
			_, _ = io.WriteString(w, instead)
			return
		}
		if release != nil {
			select {
			case <-release:
			case <-time.After(5 * time.Second):
				c.mu.Lock()
				c.late = true
				c.mu.Unlock()
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (c *counter) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	paths := c.paths
	c.paths = nil
	slices.Sort(paths)
	return paths
}

// expectTogether: the next n requests must all arrive before any is answered.
func (c *counter) expectTogether(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.together, c.waiting, c.release = n, 0, make(chan struct{})
}

// count puts one counter before the harness's registry and GitHub.
func (h *harness) count() *counter {
	c := &counter{}
	front := func(target string) string {
		server := httptest.NewServer(c.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			request, _ := http.NewRequest(r.Method, target+r.URL.RequestURI(), nil)
			request.Header = r.Header.Clone()
			response, err := http.DefaultTransport.RoundTrip(request)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer drain(response)
			for name, values := range response.Header {
				w.Header()[name] = values
			}
			w.WriteHeader(response.StatusCode)
			_, _ = io.Copy(w, response.Body)
		})))
		h.t.Cleanup(server.Close)
		return server.URL
	}
	registry := h.engine.registry
	url := front(registry.scheme + "://" + registry.host)
	registry.base = url + "/v2/" + registry.repository
	registry.host = strings.TrimPrefix(url, "http://")
	h.engine.github.api = front(h.engine.github.api)
	return c
}

// expected is what the last check asked, apart from what it keeps. The
// servers could not tell: requests that it stopped may reach them late.
func (h *harness) expected() (keys []string) {
	for _, q := range h.engine.expected {
		keys = append(keys, q.key)
	}
	slices.Sort(keys)
	return keys
}

func toGitHub(paths []string) (found []string) {
	for _, path := range paths {
		if strings.Contains(path, " /repos/") { // of a server's log or a question
			found = append(found, path)
		}
	}
	return found
}

// A repeated check asks all it needs at once: one round trip instead of one
// for each of its nine questions.
func TestARepeatedCheckAsksEverythingAtOnce(t *testing.T) {
	h := sourceHarness(t, nil)
	h.ancestry("0.2.0", builtMain)
	h.signedMain("none")
	c := h.count()
	if err := h.engine.setChannel("main"); err != nil {
		t.Fatal(err)
	}
	h.engine.check(context.Background())
	first := h.status()
	h.engine.check(context.Background()) // settles what a repeated check needs
	usual := h.expected()
	if len(usual) != 9 || len(toGitHub(usual)) != 5 {
		t.Fatalf("a repeated check asks %d questions: %q", len(usual), usual)
	}
	c.expectTogether(len(usual))
	h.engine.check(context.Background())
	if again := h.expected(); c.late || !slices.Equal(again, usual) {
		t.Fatalf("late %v, asked %q, want %q together", c.late, again, usual)
	}
	s := h.status()
	if s.Error != nil || s.Main == nil || s.Unstable == nil || first.Main == nil || s.Main.Digest != first.Main.Digest || s.Main.InstallsAt == nil {
		t.Fatalf("status = %+v", s)
	}
}

// A check sees what changed since the last one, although it expects the same
// questions, and asks GitHub step by step again after a failure.
func TestARepeatedCheckSeesChanges(t *testing.T) {
	h := sourceHarness(t, nil)
	h.engine.check(context.Background())
	if s := h.status(); s.Main == nil || s.Unstable == nil {
		t.Fatalf("status = %+v", s)
	}
	h.sourceAPI(map[string]string{"commits/main": `{"sha":"moved"}`})
	h.registry.record(builtRC, indexOf("0.2.0"))
	h.engine.check(context.Background())
	if s := h.status(); s.Main != nil || s.Unstable != nil {
		t.Fatalf("old answers: %+v", s)
	}
	h.registry.fail("/tags/list", http.StatusInternalServerError)
	h.engine.check(context.Background())
	if h.status().Error == nil {
		t.Fatal("the failure does not show")
	}
	c := h.count()
	h.engine.check(context.Background())
	if asked := toGitHub(c.take()); len(asked) != 0 {
		t.Fatalf("asked GitHub while the registry fails: %q", asked)
	}
}

// The installation of a signed release that a check has seen asks one
// question: where its tag points now.
func TestAnInstallationAsksOnlyForTheTag(t *testing.T) {
	h := signedHarness(t, map[string]string{"COOLDOWN": "3d"}, "0.2.0", "0.2.1")
	h.watch(2)
	h.engine.start()
	h.cycle()
	c := h.count()
	if err := h.engine.manualInstall(context.Background(), selection{Version: "0.2.1"}); err != nil {
		t.Fatal(err)
	}
	if asked := c.take(); len(asked) != 1 || asked[0] != "HEAD /v2/meldgrove/app/manifests/0.2.1" {
		t.Errorf("asked %q", asked)
	}
	if request := h.request(); request["digest"] != handbookDigest(t, "0.2.1") {
		t.Errorf("request = %v", request)
	}
}

// What a check learns about a release stays known, also when the image's
// description comes long after its signature: the next checks ask for the
// list of tags alone.
func TestAKnownReleaseIsNotReadAgain(t *testing.T) {
	h := signedHarness(t, map[string]string{"COOLDOWN": "3d"}, "0.2.0", "0.2.1")
	h.watch(2)
	h.engine.start()
	c := h.count()
	c.slow, c.delay = "/manifests/"+handbookDigest(t, "0.2.1"), 200*time.Millisecond
	h.engine.check(context.Background())
	if info, ok := h.engine.infos[handbookDigest(t, "0.2.1")]; !ok || info.Version != "0.2.1" || !h.engine.knowsSignature(handbookDigest(t, "0.2.1")) {
		t.Errorf("not kept: %+v", info)
	}
	h.engine.check(context.Background())
	if asked := h.expected(); len(asked) != 1 || !strings.Contains(asked[0], "/v2/meldgrove/app/tags/list") {
		t.Errorf("asked %q", asked)
	}
}

// Requests refused together sign in once, and share a failure as well.
func TestParallelRequestsSignInOnce(t *testing.T) {
	for status, works := range map[int]bool{http.StatusOK: true, http.StatusServiceUnavailable: false} {
		var signIns atomic.Int32
		var refused atomic.Int32
		allRefused := make(chan struct{})
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/token":
				signIns.Add(1)
				select { // answers once all three are refused
				case <-allRefused:
				case <-time.After(5 * time.Second):
				}
				time.Sleep(200 * time.Millisecond)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"token":"pull"}`)
			case r.Header.Get("Authorization") == "Bearer pull":
				w.Header().Set("Docker-Content-Digest", "sha256:1")
			default:
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+server.URL+`/token"`)
				w.WriteHeader(http.StatusUnauthorized)
				if refused.Add(1) == 3 {
					close(allRefused)
				}
			}
		}))
		registry := NewRegistry(Config{Scheme: "http", Registry: strings.TrimPrefix(server.URL, "http://"), Repository: "app"})
		var work sync.WaitGroup
		for _, tag := range []string{"1", "2", "3"} {
			work.Go(func() {
				if _, err := registry.Digest(context.Background(), tag); (err == nil) != works {
					t.Errorf("HTTP %d: %v", status, err)
				}
			})
		}
		work.Wait()
		server.Close()
		if n := signIns.Load(); n != 1 {
			t.Errorf("HTTP %d: signed in %d times", status, n)
		}
	}
}

// What changes while an installation is confirmed counts: no answer may be
// older than the step before it.
func TestAChangeDuringTheConfirmationStopsIt(t *testing.T) {
	for _, tc := range []struct {
		name, version, when string
		change              func(*harness, *counter)
	}{
		{"the installed image becomes signed", "0.2.1", "HEAD /v2/meldgrove/app/manifests/0.2.0", func(h *harness, _ *counter) {
			h.registry.attach(handbookDigest(t, "0.2.0"), fixture(t, "handbook-0.2.0.bundle.json"))
		}},
		{"the release tag moves", "0.2.1", "HEAD /v2/meldgrove/app/manifests/0.2.0", func(h *harness, _ *counter) {
			h.registry.record("0.2.1", indexOf("0.2.0"))
		}},
		{"main moves", builtMain, "HEAD /v2/meldgrove/app/manifests/" + builtMain, func(_ *harness, c *counter) {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.instead = map[string]string{"/repos/meldgrove/app/commits/main": `{"sha":"moved"}`}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := sourceHarness(t, map[string]string{"COOLDOWN": "3d"})
			h.engine.signatures.load = recordedRoot(t)
			h.registry.record("0.2.0", fixture(t, "handbook-0.2.0.index.json"))
			h.registry.set("0.2.1")
			c := h.count()
			h.cycle()
			selected := selection{Version: tc.version}
			if tc.version == builtMain {
				selected.Source, selected.Digest = "main", digestOf(builtMain)
				if h.status().Main == nil {
					t.Fatalf("no main build: %+v", h.status())
				}
			}
			c.mu.Lock()
			c.before = func(path string) {
				if path == tc.when {
					time.Sleep(100 * time.Millisecond) // an answer asked too early would be here
					tc.change(h, c)
				}
			}
			c.mu.Unlock()
			if err := h.engine.manualInstall(context.Background(), selected); err == nil || h.request() != nil {
				t.Errorf("installs %v: %v", h.request(), err)
			}
		})
	}
}

// A description that is incomplete because the registry failed is not kept.
func TestAnIncompleteDescriptionIsReadAgain(t *testing.T) {
	h := newHarness(t, nil, time.Time{})
	config := []byte(`{"config":{"Labels":{"org.opencontainers.image.version":"0.2.1"}}}`)
	h.registry.content[sha256Digest(config)] = config
	digest := h.registry.record("0.2.1", []byte(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"`+sha256Digest(config)+`"}}`))
	h.registry.fail("/blobs/", http.StatusInternalServerError)
	if info, err := h.engine.info(context.Background(), digest); err == nil {
		t.Fatalf("info = %+v", info)
	}
	h.registry.fail("/blobs/", 0)
	if info, err := h.engine.info(context.Background(), digest); err != nil || info.Version != "0.2.1" {
		t.Fatalf("info = %+v, %v", info, err)
	}
}

// Slow notes are left out; they do not undo what the check found out.
func TestSlowNotesKeepTheBuild(t *testing.T) {
	h := sourceHarness(t, nil)
	h.ancestry("0.2.0", builtMain)
	h.signedMain("none")
	if err := h.engine.setChannel("main"); err != nil {
		t.Fatal(err)
	}
	h.engine.check(context.Background())
	h.engine.github.cache = map[string]cached{}
	c := h.count()
	c.slow, c.delay = "/compare/v0.2.0", 3*time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	ctx, round := newRound(ctx)
	main, _ := h.engine.findBuilds(ctx)
	round.end(false)
	if main == nil || main.compatibleDigest == "" || len(main.Notes) != 0 {
		t.Errorf("main = %+v", main)
	}
	// Nor does the next check wait for them again.
	c.take()
	h.engine.check(context.Background())
	for _, path := range c.take() {
		if strings.Contains(path, c.slow) {
			t.Errorf("asked again: %s", path)
		}
	}
}

// An answer that the updater did not wait for is not kept as a failure.
func TestAnAbandonedQuestionIsAskedAgain(t *testing.T) {
	h := newHarness(t, nil, time.Time{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.engine.github.Release(ctx, "meldgrove/app", "0.2.1"); err == nil {
		t.Fatal("no error")
	}
	if release, err := h.engine.github.Release(context.Background(), "meldgrove/app", "0.2.1"); err != nil || len(release.Notes) != 1 {
		t.Fatalf("release %+v, %v", release, err)
	}
}
